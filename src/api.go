package main

// HTTP API + SSE。前端每 500ms 收一帧 /api/stream。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxConfigBody 是配置导入口的体积上限。一份全量配置实测 30KB 上下，
	// 4MB 已经宽松到能容纳上千个配置集。
	maxConfigBody = 4 << 20
	// maxSmallBody 用于只带几个字段的接口（settings / selftest / probe）。
	maxSmallBody = 1 << 20
	// maxEndpoints 限制单次任务能挂多少条端点。
	// 并发上限是 64，端点再多也只是排队，却会把预检与调度拖到分钟级。
	maxEndpoints = 64
)

type App struct {
	mu sync.Mutex
	// startMu 只保护「一个任务从判空到置位」这一段。
	// 原先的判空在 a.mu 里、置位在另一个临界区，中间隔着 buildProfile，
	// 两个设备同时点「开始」时都能通过判空，于是同时跑起两个引擎：
	// 共享同一份 stats（字节数翻倍、平均值虚高），而 a.engine 只记得后一个，
	// 前一个再也停不掉。
	startMu  sync.Mutex
	engine   *Engine
	stats    *Stats
	cfg      *Config
	store    *Store
	settings *SettingsStore
	cloud    *CloudManager
	// schedules / scheduler 是 1.7.2 的定时压测。由 main 注入；
	// 换进测试时允许不注入，相关接口会回 503 而不是 panic。
	schedules *ScheduleStore
	scheduler *Scheduler
	// natBusy 保证同一时刻只跑一次 NAT 探测。
	natBusy    atomic.Bool
	note       string
	lastReason string
	lastURLs   []URLOut
	lastPing   PingSnapshot
	lastRes    ResStat
}

func NewApp(store *Store, settings *SettingsStore, cloud *CloudManager) *App {
	return &App{stats: NewStats(), store: store, settings: settings, cloud: cloud}
}

// onCloudChange 是云配置层「默认区变了」的回调。
// 云端清单接管时把 store 的默认层换掉，再重建内存视图 —— 之后前端下一次
// /api/profiles 就能看到新源，不需要重启进程。
func (a *App) onCloudChange(ps []Profile, source, rev string) {
	if source == "cloud" {
		a.store.SetBase(ps, rev)
	}
	cfg, note := a.store.Load()
	a.mu.Lock()
	a.cfg, a.note = cfg, note
	a.mu.Unlock()
	log.Printf("云配置生效：来源 %s，rev=%s，%d 个配置集", source, rev, len(cfg.Profiles))
}

// handleSettings 读写全局测速参数（并发/时长/流量上限）。
// 与配置集无关：换源不影响这两个值。
func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"settings": a.settings.Get()})
	case http.MethodPost:
		raw, err := readAllLimited(r, maxSmallBody)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		var g GlobalSettings
		if err := json.Unmarshal(raw, &g); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
			return
		}
		saved, err := a.settings.Set(g)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		// 端点地址可能被这次保存改掉：同步给云配置层，变化时它会立刻重拉。
		if a.cloud != nil {
			a.cloud.SetEndpoint(cloudEndpointOf(saved))
		}
		writeJSON(w, http.StatusOK, map[string]any{"settings": saved})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "只支持 GET/POST")
	}
}

// handleRegions 返回可选的测速位置（省 + 运营商），供设置区下拉使用。
// 全量一次吐出，前端自己分组 —— 数据量只有几十条，没必要分页。
func (a *App) handleRegions(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"current": a.settings.Get().Region,
		"groups":  RegionOptions(),
		"total":   len(regionNodes),
	})
}

func (a *App) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/status", a.handleStatus)
	mux.HandleFunc("/api/stream", a.handleStream)
	mux.HandleFunc("/api/start", a.handleStart)
	mux.HandleFunc("/api/stop", a.handleStop)
	mux.HandleFunc("/api/probe", a.handleProbe)
	mux.HandleFunc("/api/profiles", a.handleProfiles)
	mux.HandleFunc("/api/settings", a.handleSettings)
	mux.HandleFunc("/api/regions", a.handleRegions)
	mux.HandleFunc("/api/config", a.handleProfiles) // 兼容旧路径
	mux.HandleFunc("/api/config/export", a.handleExport)
	mux.HandleFunc("/api/presets/restore", a.handleRestorePresets)
	mux.HandleFunc("/api/selftest", a.handleSelfTest)
	mux.HandleFunc("/api/ipinfo", a.handleIPInfo)
	mux.HandleFunc("/api/hits", a.handleHits)
	mux.HandleFunc("/api/cloud", a.handleCloud)
	mux.HandleFunc("/api/cloud/refresh", a.handleCloudRefresh)
	mux.HandleFunc("/api/schedules", a.handleSchedules)
	mux.HandleFunc("/api/schedules/toggle", a.handleScheduleToggle)
	mux.HandleFunc("/api/nat", a.handleNAT)
	mux.HandleFunc("/api/local/ping", a.handleLocalPing)
	mux.HandleFunc("/api/local/down", a.handleLocalDown)
	mux.HandleFunc("/api/local/up", a.handleLocalUp)
}

// handleCloud 返回云配置现状。GET /api/cloud
func (a *App) handleCloud(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 GET")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cloud":     a.cloud.Snapshot(),
		"cachePath": a.cloud.Path(),
	})
}

// handleCloudRefresh 立即拉一次云端清单。POST /api/cloud/refresh
//
// 拉取失败也返回 200：界面要拿状态把「失败原因 + 仍在用哪一级」显示出来，
// 用 5xx 会让前端只能弹一句网络错误。
func (a *App) handleCloudRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), cloudFetchTimeout+5*time.Second)
	defer cancel()

	changed, err := a.cloud.RefreshNow(ctx)

	cfg, note := a.store.Load()
	a.mu.Lock()
	a.cfg, a.note = cfg, note
	a.mu.Unlock()

	out := map[string]any{
		"cloud":     a.cloud.Snapshot(),
		"config":    cfg,
		"changed":   changed,
		"path":      a.store.Path(),
		"cachePath": a.cloud.Path(),
	}
	if err != nil {
		out["error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 定时压测
// ---------------------------------------------------------------------------

// handleSchedules 是定时任务的唯一读写入口。
//
//	GET    /api/schedules              → { items, now, path, schedulerActive }
//	POST   /api/schedules              → 按 id 建/改；返回 saved + 全量列表
//	DELETE /api/schedules?id=sch_xxx   → 删除
//
// 与 /api/profiles 一样「先落盘再回读」：前端不做本地乐观更新，
// 排期（nextRun）以服务端算出的那份为准。
func (a *App) handleSchedules(w http.ResponseWriter, r *http.Request) {
	if a.schedules == nil {
		writeErr(w, http.StatusServiceUnavailable, "定时任务不可用：数据目录未就绪")
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, a.schedulesPayload())

	case http.MethodPost:
		raw, err := readAllLimited(r, maxSmallBody)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		var in Schedule
		if err := json.Unmarshal(raw, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON，或 startAt 不是 RFC3339 时间")
			return
		}
		// enabled 缺省 = 新建时启用 / 更新时保持原状；显式 false 才真的停用。
		var probe map[string]json.RawMessage
		hasEnabled := false
		if json.Unmarshal(raw, &probe) == nil {
			_, hasEnabled = probe["enabled"]
		}
		if msg := a.scheduleProfileError(in.ProfileID); msg != "" {
			writeErr(w, http.StatusBadRequest, msg)
			return
		}
		saved, err := a.schedules.Upsert(in, hasEnabled)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		out := a.schedulesPayload()
		out["saved"] = saved
		writeJSON(w, http.StatusOK, out)

	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" {
			writeErr(w, http.StatusBadRequest, "缺少 id")
			return
		}
		removed, err := a.schedules.Delete(id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !removed {
			writeErr(w, http.StatusNotFound, "任务不存在")
			return
		}
		out := a.schedulesPayload()
		out["removed"] = true
		writeJSON(w, http.StatusOK, out)

	default:
		writeErr(w, http.StatusMethodNotAllowed, "只接受 GET/POST/DELETE")
	}
}

// handleScheduleToggle 启停单个任务：POST /api/schedules/toggle {"id":"...","enabled":true}
// 与「编辑时改 enabled」分开，是为了让列表上的开关只做一件事，
// 不会因为表单里其它字段没填全而失败。
func (a *App) handleScheduleToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	if a.schedules == nil {
		writeErr(w, http.StatusServiceUnavailable, "定时任务不可用：数据目录未就绪")
		return
	}
	raw, err := readAllLimited(r, maxSmallBody)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if req.ID == "" {
		writeErr(w, http.StatusBadRequest, "缺少 id")
		return
	}
	saved, err := a.schedules.SetEnabled(req.ID, req.Enabled)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out := a.schedulesPayload()
	out["saved"] = saved
	writeJSON(w, http.StatusOK, out)
}

func (a *App) schedulesPayload() map[string]any {
	// 时区偏移一起下发：前端按浏览器本地时间显示，NAS 与浏览器时区不一致时
	// 「下次执行」会看起来对不上，界面据此提示一句。
	_, offsetSec := time.Now().Zone()
	out := map[string]any{
		"items":        a.schedules.List(),
		"now":          time.Now(),
		"nowOffsetMin": offsetSec / 60,
		"path":         a.schedules.Path(),
	}
	if a.scheduler != nil {
		out["schedulerActive"] = a.scheduler.Active()
	}
	return out
}

// scheduleProfileError 只校验「引用的配置集还在不在」。
// 端点是否可用留到触发时判：配置集可以被改、被删，任务定义不该跟着失效。
func (a *App) scheduleProfileError(id string) string {
	if id == "" {
		return ""
	}
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	if cfg == nil {
		return ""
	}
	for _, p := range cfg.Profiles {
		if p.ID == id {
			return ""
		}
	}
	return fmt.Sprintf("配置集 %s 不存在，请重新选择", id)
}

// handleRestorePresets 把内置测速源合并回配置（用户自建配置保留）。
func (a *App) handleRestorePresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	_, err := a.store.RestorePresets()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "写入失败: "+err.Error())
		return
	}
	saved, note := a.store.Load()
	a.mu.Lock()
	a.cfg, a.note = saved, note
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"config": saved, "note": note, "path": a.store.Path(), "count": len(saved.Profiles),
	})
}

// mergeConfigs 按 id 合并：incoming 覆盖同 id 的旧项，其余旧项保留。
func mergeConfigs(base, incoming *Config) *Config {
	if base == nil || len(base.Profiles) == 0 {
		return incoming
	}
	out := &Config{
		Format:            ConfigFormat,
		Version:           ConfigVersion,
		SelectedProfileID: base.SelectedProfileID,
		Profiles:          append([]Profile(nil), base.Profiles...),
	}
	for _, p := range incoming.Profiles {
		replaced := false
		for i := range out.Profiles {
			if out.Profiles[i].ID == p.ID {
				out.Profiles[i] = p
				replaced = true
				break
			}
		}
		if !replaced {
			out.Profiles = append(out.Profiles, p)
		}
	}
	if incoming.SelectedProfileID != "" {
		out.SelectedProfileID = incoming.SelectedProfileID
	}
	return out
}

func (a *App) snapshot(limit int) Snapshot {
	a.mu.Lock()
	eng := a.engine
	lastReason := a.lastReason
	lastURLs := a.lastURLs
	lastPing := a.lastPing
	lastRes := a.lastRes
	a.mu.Unlock()

	var snap Snapshot
	if eng != nil {
		snap = a.stats.Snapshot(limit, eng.StopReason(), eng.URLStates())
		snap.Ping = eng.PingSnapshot()
		snap.Res = eng.ResSnapshot()
		if n := eng.StreamCount(); n > 0 {
			snap.Concurrency = n
		}
	} else {
		snap = a.stats.Snapshot(limit, lastReason, lastURLs)
		snap.Ping = lastPing
		snap.Res = lastRes
	}
	// 延迟派生指标必须在 Ping 填好之后算：它要用 RTT 把吞吐换算成 BDP。
	// 放在这里而不是 Stats 里，是为了让 Stats 保持纯粹的字节计数，
	// 派生量可以随口径调整而重算。
	snap.Latency = deriveLatency(&snap)
	snap.Verdict = Judge(snap)
	return snap
}

// EngineRunning 报告是否有任务在跑。调度器据此决定「跳过本次」而不是打断用户。
func (a *App) EngineRunning() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.engine != nil
}

// HasProfile 报告配置集是否还在。定时任务到点时用它给出「配置集已不存在」
// 这种能看懂的原因，而不是让引擎报「没有可用的端点」。
func (a *App) HasProfile(id string) bool {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	if cfg == nil {
		return false
	}
	for _, p := range cfg.Profiles {
		if p.ID == id {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (a *App) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.snapshot(600))
}

// handleStream 是 SSE 端点，每 500ms 推一个快照。
// 必须带 X-Accel-Buffering: no，否则 fnOS 的 Nginx 会缓冲整段响应，曲线变成一次性刷出。
func (a *App) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "不支持流式响应")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()

	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	defer guard("sse")
	for {
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
			b, err := json.Marshal(a.snapshot(300))
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

type startReq struct {
	ProfileID string `json:"profileId"`
	// Authorized 是 1.7.x 及更早前端「目标为自有或已获授权资源」的勾选结果。
	// 1.7.2 起它不再是启动前置条件：字段保留只为兼容旧前端，服务端直接忽略。
	// 「仅测自有或已获授权的链路」这条用途边界改由界面常驻提示声明（不做拦截）。
	Authorized   bool     `json:"authorized"`
	Concurrency  int      `json:"concurrency"`
	DurationSec  int      `json:"durationSec"`
	BytesLimit   int64    `json:"bytesLimit"`
	Mode         string   `json:"mode"`
	DownloadURLs []string `json:"downloadUrls"`
	UploadURLs   []string `json:"uploadUrls"`
}

// apiErr 是启动链路的业务错误，带 HTTP 状态码。
// 手动请求要回状态码，定时任务要记一条执行结果 —— 两种处置都依赖这个码，
// 所以在 startTask 里只返回错误，不直接写响应。
type apiErr struct {
	code int
	msg  string
}

func (e *apiErr) Error() string { return e.msg }

func (a *App) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req startReq
	body, err := readAllLimited(r, maxConfigBody)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	maxStreams, aerr := a.startTask(req, nil)
	if aerr != nil {
		writeErr(w, aerr.code, aerr.msg)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"started": true, "streams": initialStreams, "maxStreams": maxStreams})
}

// startTask 是「开始一次压测」的唯一实现：手动（POST /api/start）与定时任务共用。
//
// 参数优先级与 1.7.x 一致：全局设置打底，req 里非零的并发/时长/流量上限覆盖它。
// 成功后返回生效的并发上限；onDone 在引擎收尾后调用（可为 nil），
// 定时任务用它把这次执行的结果落盘。
func (a *App) startTask(req startReq, onDone func(Snapshot, error)) (int, *apiErr) {
	// 串行化「判空 → 建引擎 → 置位」，避免两个并发请求各自起一个引擎。
	a.startMu.Lock()
	defer a.startMu.Unlock()

	if len(req.DownloadURLs) > maxEndpoints || len(req.UploadURLs) > maxEndpoints {
		return 0, &apiErr{http.StatusBadRequest,
			fmt.Sprintf("单次任务的端点上限是 %d 条（当前下载 %d / 上传 %d）",
				maxEndpoints, len(req.DownloadURLs), len(req.UploadURLs))}
	}

	a.mu.Lock()
	busy := a.engine != nil
	a.mu.Unlock()
	if busy {
		return 0, &apiErr{http.StatusConflict, "已有任务在运行，请先停止"}
	}

	p := a.buildProfile(req)
	// 前端在端点已落盘时会省略 downloadUrls/uploadUrls（只传 profileId），
	// 所以上面那条只校验显式传入 URL 的检查挡不住配置集里的超限端点。这里按
	// 最终生效的端点总数再兜一次。
	if n := len(p.DownloadEndpoints) + len(p.UploadEndpoints); n > maxEndpoints {
		return 0, &apiErr{http.StatusBadRequest,
			fmt.Sprintf("单次任务的端点上限是 %d 条（当前 %d 条）", maxEndpoints, n)}
	}
	if len(p.DownloadEndpoints) == 0 && len(p.UploadEndpoints) == 0 {
		return 0, &apiErr{http.StatusBadRequest, "没有可用的端点，请先填入目标 URL"}
	}
	// scheme / 主机名不合法就别进引擎：file:// 与 gopher:// 会让 http.Client 报
	// 「unsupported protocol scheme」，上传那条路更糟 —— 它自己拼 socket，会当成 :80 去连。
	if bad, why := firstBadEndpoint(p); bad != "" {
		return 0, &apiErr{http.StatusBadRequest, fmt.Sprintf("端点地址不合法：%s（%s）", bad, why)}
	}

	a.stats.Reset()
	// 预检要花几秒，先把状态置成运行中，UI 立刻进入爬坡态，不让用户盯空白
	a.stats.Running.Store(true)
	a.stats.SetPhase("ramp")
	a.stats.SetStartAt(time.Now())
	gs := a.settings.Get()
	eng := NewEngine(p, a.stats, gs.Region)
	// 定向位置与线路偏好一起下发：两者都影响「解析成哪个节点」。
	// 明确指定了城市就不再叠加"海外优先"，否则会互相覆盖。
	if gs.Region == "" {
		eng.SetPinMode("", gs.Prefer)
	}

	a.mu.Lock()
	a.engine = eng
	a.lastReason = ""
	a.lastURLs = nil
	a.mu.Unlock()

	go func() {
		defer guard("engine")

		eng.Prepare()
		n := eng.Start()
		if n == 0 {
			eng.Stop("没有可运行的流")
		}
		tick := time.NewTicker(500 * time.Millisecond)
		// 采样协程跟着引擎的 ctx 走，而不是「等下一次 Tick 时发现 Running 变了」。
		// 老写法用 `for range tick.C`：Wait 里 tick.Stop() 不会关闭通道，
		// 协程会永久阻塞在 receive 上 —— 每跑一局泄漏一个 goroutine。
		go func() {
			defer tick.Stop()
			for {
				select {
				case <-eng.ctx.Done():
					return
				case <-tick.C:
					if !a.stats.Running.Load() {
						return
					}
					a.stats.Tick()
				}
			}
		}()
		eng.Wait()

		a.mu.Lock()
		if a.engine == eng {
			a.engine = nil
			a.lastReason = eng.StopReason()
			a.lastURLs = eng.URLStates()
			a.lastPing = eng.PingSnapshot()
			a.lastRes = eng.ResSnapshot()
		}
		a.mu.Unlock()

		if onDone != nil {
			// Wait 之后 Stats 已 Finalize：这里的平均值与总量就是本次定格的数。
			onDone(a.stats.Snapshot(1, eng.StopReason(), nil), nil)
		}
	}()

	return p.Concurrency, nil
}

func (a *App) buildProfile(req startReq) *Profile {
	a.mu.Lock()
	var base Profile
	if a.cfg != nil {
		for _, p := range a.cfg.Profiles {
			if p.ID == req.ProfileID || (req.ProfileID == "" && p.ID == a.cfg.SelectedProfileID) {
				base = p
				break
			}
		}
	}
	a.mu.Unlock()

	if base.ID == "" {
		base.ID = "adhoc"
		base.Name = "临时任务"
	}
	if len(req.DownloadURLs) > 0 {
		var eps []Endpoint
		for _, u := range req.DownloadURLs {
			if u = strings.TrimSpace(u); u != "" {
				eps = append(eps, Endpoint{URL: u, Method: "GET"})
			}
		}
		base.DownloadEndpoints = eps
		base.DownloadURLs = nil
	}
	if len(req.UploadURLs) > 0 {
		var eps []Endpoint
		for _, u := range req.UploadURLs {
			if u = strings.TrimSpace(u); u != "" {
				eps = append(eps, Endpoint{URL: u, Method: "PUT"})
			}
		}
		base.UploadEndpoints = eps
		base.UploadURLs = nil
	}
	// 并发/时长按全局设置来，配置集里带的值一律忽略。
	// req 里显式传了仍可覆盖（保留给脚本/调试用），前端不再传。
	gs := a.settings.Get()
	base.Concurrency = gs.Concurrency
	base.DurationSec = gs.DurationSec
	if gs.BytesLimit > 0 {
		base.BytesLimit = gs.BytesLimit
	}
	if req.Concurrency > 0 {
		base.Concurrency = req.Concurrency
	}
	if req.DurationSec > 0 {
		base.DurationSec = req.DurationSec
	}
	if req.BytesLimit > 0 {
		base.BytesLimit = req.BytesLimit
	}
	if req.Mode != "" {
		base.Mode = req.Mode
	} else if base.Mode == "" {
		base.Mode = "both"
	}
	normalizeProfile(&base)
	return &base
}

func (a *App) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	a.mu.Lock()
	eng := a.engine
	a.mu.Unlock()
	if eng == nil {
		writeJSON(w, http.StatusOK, map[string]any{"stopped": false, "reason": "没有运行中的任务"})
		return
	}
	eng.Stop("手动停止")
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
}

type probeReq struct {
	URLs []string `json:"urls"`
	Kind string   `json:"kind"`
}

func (a *App) handleProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req probeReq
	body, err := readAllLimited(r, maxSmallBody)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if len(req.URLs) > maxEndpoints {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("一次最多探测 %d 条 URL", maxEndpoints))
		return
	}
	type item struct {
		URL    string `json:"url"`
		Status string `json:"status"`
		Mode   string `json:"mode"`
		Size   int64  `json:"size"`
		Err    string `json:"error,omitempty"`
	}
	out := make([]item, 0, len(req.URLs))
	var wg sync.WaitGroup
	var mu sync.Mutex
	sem := make(chan struct{}, 6)
	for _, u := range req.URLs {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if req.Kind == "upload" {
			it := item{URL: u, Status: string(StatusOK), Mode: string(ModeRaw)}
			if isHomepageURL(u) {
				it.Status, it.Err = string(StatusInvalid), "非直传端点（指向站点首页）"
			} else if err := checkEndpointURL(u); err != nil {
				it.Status, it.Err = string(StatusInvalid), err.Error()
			}
			out = append(out, it)
			continue
		}
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res := ProbeURL(r.Context(), Endpoint{URL: u, Method: "GET"})
			mu.Lock()
			out = append(out, item{URL: u, Status: string(res.Status), Mode: string(res.Mode), Size: res.Size, Err: res.Err})
			mu.Unlock()
		}(u)
	}
	wg.Wait()
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
}

// handleProfiles 是配置集唯一的读写入口。
// POST 一律落盘后回读，返回磁盘上的真实内容，前端据此重绘（不做本地乐观更新）。
func (a *App) handleProfiles(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.mu.Lock()
		cfg, note := a.cfg, a.note
		a.mu.Unlock()
		if cfg == nil {
			cfg = emptyConfig()
		}
		writeJSON(w, http.StatusOK, map[string]any{"config": cfg, "note": note, "path": a.store.Path(), "settings": a.settings.Get(), "cloud": a.cloud.Snapshot()})

	case http.MethodPost:
		raw, err := readAllLimited(r, 4<<20)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cfg, err := ParseConfig(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// 默认「按 id 合并」：前端只提交当前这一条，不能把其余配置集冲掉。
		// 只有在导入备份时才显式传 replace=true 做全量替换。
		var opts struct {
			Replace bool `json:"replace"`
		}
		_ = json.Unmarshal(raw, &opts)

		if !opts.Replace {
			a.mu.Lock()
			cur := a.cfg
			a.mu.Unlock()
			cfg = mergeConfigs(cur, cfg)
		}

		if err := a.store.Save(cfg); err != nil {
			writeErr(w, http.StatusInternalServerError, "写入失败: "+err.Error())
			return
		}
		saved, note := a.store.Load()
		a.mu.Lock()
		a.cfg, a.note = saved, note
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"config": saved, "note": note, "path": a.store.Path(),
			"savedAt": time.Now().Unix(),
		})

	case http.MethodDelete:
		// 删除配置集：DELETE /api/profiles?id=xxx[&id=yyy]
		// 也支持 DELETE /api/profiles/xxx
		ids := r.URL.Query()["id"]
		// 也支持 DELETE /api/profiles/xxx；但这个路径同时也是 /api/config 的
		// 兼容入口，没匹配上前缀时不能把整条 path 当成 id（那会删掉一个不存在的东西）。
		if p := strings.TrimPrefix(r.URL.Path, "/api/profiles"); p != r.URL.Path {
			if id := strings.Trim(p, "/"); id != "" {
				ids = append(ids, id)
			}
		}
		// 再兜一层：body 里传 {"ids":[...]} 也能删
		if len(ids) == 0 {
			if raw, err := readAllLimited(r, 1<<20); err == nil && len(raw) > 0 {
				var body struct {
					IDs []string `json:"ids"`
					ID  string   `json:"id"`
				}
				if json.Unmarshal(raw, &body) == nil {
					ids = append(ids, body.IDs...)
					if body.ID != "" {
						ids = append(ids, body.ID)
					}
				}
			}
		}
		if len(ids) == 0 {
			writeErr(w, http.StatusBadRequest, "缺少 id")
			return
		}
		saved, removed, err := a.store.Delete(ids...)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "删除失败: "+err.Error())
			return
		}
		a.mu.Lock()
		a.cfg, a.note = saved, ""
		a.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"config": saved, "removed": removed, "path": a.store.Path(),
			"note": fmt.Sprintf("已删除 %d 个配置集", removed),
		})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "只接受 GET/POST/DELETE")
	}
}

func (a *App) handleExport(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	if cfg == nil {
		writeErr(w, http.StatusNotFound, "还没有导入配置")
		return
	}
	mode := r.URL.Query().Get("mode")
	var (
		b    []byte
		err  error
		name = "standard"
	)
	if mode == "full" {
		name = "full"
		b, err = cfg.ExportFull()
	} else {
		b, err = cfg.ExportStandard()
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// 文件名只认白名单值：mode 来自查询参数，直接拼进去等于让调用方改写头部
	w.Header().Set("Content-Disposition", `attachment; filename="fnspeed-config-`+name+`.json"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// readAllLimited 读请求体并限制体积。
// 只能吞 io.EOF：连接中途断掉时若把它当成「读完了」，调用方会把半截 JSON
// 当完整配置去解析 —— 轻则报「不是合法 JSON」，重则在 Append 语义下静默丢数据。
func readAllLimited(r *http.Request, max int64) ([]byte, error) {
	defer r.Body.Close()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32<<10)
	var total int64
	for {
		n, err := r.Body.Read(tmp)
		if n > 0 {
			total += int64(n)
			if total > max {
				return nil, fmt.Errorf("请求体超过 %d 字节", max)
			}
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("读取请求体失败: %w", err)
		}
	}
	return buf, nil
}

// ---------------- 网络自检 ----------------

func (a *App) handleSelfTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "只接受 POST")
		return
	}
	var req struct {
		URLs []string `json:"urls"`
	}
	if raw, err := readAllLimited(r, 1<<20); err == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &req)
	}

	urls := cleanURLList(req.URLs)
	if len(urls) == 0 {
		// 不传就测当前配置里的全部端点。
		// cfg 可能为 nil：启动阶段 EnsureSeeded 写盘失败时 a.cfg 就是空指针，
		// 这里不判空会直接把 handler 打成 panic。
		a.mu.Lock()
		cfg := a.cfg
		a.mu.Unlock()
		if cfg != nil {
			for _, p := range cfg.Profiles {
				urls = append(urls, p.DownloadURLs...)
				urls = append(urls, p.UploadURLs...)
				for _, ep := range p.DownloadEndpoints {
					urls = append(urls, ep.URL)
				}
				for _, ep := range p.UploadEndpoints {
					urls = append(urls, ep.URL)
				}
			}
			urls = cleanURLList(urls)
		}
	}
	if len(urls) == 0 {
		writeErr(w, http.StatusBadRequest, "没有可检测的 URL")
		return
	}

	env := EnvProbe()
	results := SelfTestMany(r.Context(), urls)
	okCount := 0
	for _, x := range results {
		if x.OK {
			okCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"env":     env,
		"results": results,
		"total":   len(results),
		"ok":      okCount,
	})
}
