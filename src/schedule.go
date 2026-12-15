package main

// 定时压测：任务定义、落盘与到点触发。
//
// 与手动压测共用同一条启动链路（App.startTask）—— 端点校验、并发/时长覆盖、
// 单任务互斥、引擎启动都只有一份实现。定时任务不是「另一套跑法」，它的参数
// 只是作为 startReq 的覆盖字段传进去，全局设置仍然照常生效。
//
// 落盘位置 etc/schedules.json。排期 nextRun 一并落盘：进程重启后不会因为
// 「忘了刚才跑过」而在下次启动瞬间重复触发。

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	scheduleFormat = "FNSPEED_SCHEDULE"
	// scheduleStateFormat 是 var/schedule-state.json 的 format。
	scheduleStateFormat = "FNSPEED_SCHEDULE_STATE"
	scheduleVersion     = 1

	maxSchedules    = 32
	maxScheduleRuns = 20
	maxScheduleName = 40

	// scheduleCatchUp 是补跑宽限：NAS 休眠、进程重启会让「到点时刻」早于当前时钟。
	// 晚到超过这个窗口就不补跑，只记一次 missed —— 否则一次停电会在开机瞬间
	// 把攒了三天的任务连着跑满。
	scheduleCatchUp = 10 * time.Minute
	// scheduleTick 是调度器的心跳。任务精度到分钟，5 秒足够，也不会白烧 CPU。
	scheduleTick = 5 * time.Second
)

// 执行状态。running 只在运行中的进程里出现，重启时会被改写成 interrupted。
const (
	runRunning     = "running"
	runDone        = "done"
	runFailed      = "failed"
	runSkipped     = "skipped"
	runMissed      = "missed"
	runStopped     = "stopped"
	runInterrupted = "interrupted"
)

// ScheduleRun 是一次执行的记录。用完即定格：平均值与总量取自引擎 Finalize
// 之后的快照，不受「跑完还有零星字节进来」影响。
type ScheduleRun struct {
	At          time.Time `json:"at"`
	Status      string    `json:"status"`
	Reason      string    `json:"reason,omitempty"`
	DurationSec float64   `json:"durationSec"`
	AvgDown     int64     `json:"avgDown"`
	AvgUp       int64     `json:"avgUp"`
	RecvTotal   int64     `json:"recvTotal"`
	SentTotal   int64     `json:"sentTotal"`
	FinishedAt  time.Time `json:"finishedAt"`
}

// Schedule 是一个定时任务。空 ProfileID 表示「跟随当前选中的配置集」。
// 时长/并发/流量上限为 0 表示跟随全局设置（设置页里的值）。
type Schedule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ProfileID   string `json:"profileId,omitempty"`
	Mode        string `json:"mode"`
	Concurrency int    `json:"concurrency,omitempty"`
	DurationSec int    `json:"durationSec,omitempty"`
	BytesLimit  int64  `json:"bytesLimit,omitempty"`

	// Repeat 取 once / daily / weekly；weekly 用 Weekdays（1=周一 … 7=周日）。
	// 只填 daily/weekly 时，开始时间只贡献「几点几分」，日期由下一次出现决定。
	Repeat   string `json:"repeat"`
	Weekdays []int  `json:"weekdays,omitempty"`

	StartAt time.Time `json:"startAt"`
	Enabled bool      `json:"enabled"`
	// NextRun 由服务端算，客户端传了也会被覆盖。
	NextRun   time.Time     `json:"nextRun"`
	CreatedAt time.Time     `json:"createdAt"`
	UpdatedAt time.Time     `json:"updatedAt"`
	Runs      []ScheduleRun `json:"runs"`
}

type scheduleDoc struct {
	Format  string     `json:"format"`
	Version int        `json:"version"`
	Items   []Schedule `json:"items"`
}

// scheduleDef 是 etc/schedules.json 里的单条定义：不含 nextRun 与执行记录
// （那两样在 var/schedule-state.json）。不用 json 的 omitzero：go.mod 锁在 1.21，
// 标准库还不支持该选项，会把零值时间照常写出来。
type scheduleDef struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	ProfileID   string    `json:"profileId,omitempty"`
	Mode        string    `json:"mode"`
	Concurrency int       `json:"concurrency,omitempty"`
	DurationSec int       `json:"durationSec,omitempty"`
	BytesLimit  int64     `json:"bytesLimit,omitempty"`
	Repeat      string    `json:"repeat"`
	Weekdays    []int     `json:"weekdays,omitempty"`
	StartAt     time.Time `json:"startAt"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type scheduleDefDoc struct {
	Format  string        `json:"format"`
	Version int           `json:"version"`
	Items   []scheduleDef `json:"items"`
}

func defOf(it Schedule) scheduleDef {
	return scheduleDef{
		ID: it.ID, Name: it.Name, ProfileID: it.ProfileID, Mode: it.Mode,
		Concurrency: it.Concurrency, DurationSec: it.DurationSec, BytesLimit: it.BytesLimit,
		Repeat: it.Repeat, Weekdays: it.Weekdays, StartAt: it.StartAt, Enabled: it.Enabled,
		CreatedAt: it.CreatedAt, UpdatedAt: it.UpdatedAt,
	}
}

// ScheduleStore 是定时任务的唯一读写入口。
//
// 按 fnOS 文档的分工拆成两处落盘（etc = 应用配置，var = 重启后保留的运行数据）：
//
//	etc/schedules.json       用户定义：名称、配置集、参数、重复规则、开始时间、启停
//	var/schedule-state.json  运行状态：排期 nextRun 与每次执行记录
//
// 两边按任务 id 关联，读回时状态覆盖定义。定义文件里的 runs 恒为空数组 ——
// 它是「配置」，不该随着每次执行被改写。
type ScheduleStore struct {
	etcDir    string
	etcPath   string
	varDir    string
	statePath string

	mu    sync.Mutex
	items []Schedule

	// nowFn 让测试能注入固定时钟：排期计算完全依赖「现在」，用真实时钟
	// 写出来的断言会在跨零点时随机失败。生产路径永远是 time.Now。
	nowFn func() time.Time
}

// scheduleState 是一个任务的运行状态（不含任何用户定义）。
type scheduleState struct {
	NextRun time.Time     `json:"nextRun"`
	Runs    []ScheduleRun `json:"runs"`
}

type scheduleStateDoc struct {
	Format  string                   `json:"format"`
	Version int                      `json:"version"`
	Items   map[string]scheduleState `json:"items"`
}

// now 是「现在」的唯一来源。
func (s *ScheduleStore) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// NewScheduleStore 的 varDir 为空时退回 etcDir：只在上游没给数据目录时发生。
func NewScheduleStore(etcDir, varDir string) *ScheduleStore {
	if varDir == "" {
		varDir = etcDir
	}
	s := &ScheduleStore{
		etcDir:    etcDir,
		etcPath:   filepath.Join(etcDir, "schedules.json"),
		varDir:    varDir,
		statePath: filepath.Join(varDir, "schedule-state.json"),
	}
	s.mu.Lock()
	s.items = s.loadLocked()
	s.mu.Unlock()
	return s
}

// Path 是定义文件路径（日志与「配置存在哪」的提示都用它）。
func (s *ScheduleStore) Path() string { return s.etcPath }

// StatePath 是运行状态文件路径。
func (s *ScheduleStore) StatePath() string { return s.statePath }

func (s *ScheduleStore) loadLocked() []Schedule {
	b, err := os.ReadFile(s.etcPath)
	if err != nil {
		return []Schedule{}
	}
	var doc scheduleDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		log.Printf("定时任务清单解析失败（按空任务列表处理）: %v", err)
		return []Schedule{}
	}

	// 状态文件缺失或损坏不影响定义：排期会按规则重算，记录为空。
	state := map[string]scheduleState{}
	if b, err := os.ReadFile(s.statePath); err == nil {
		var sd scheduleStateDoc
		if err := json.Unmarshal(b, &sd); err == nil && sd.Items != nil {
			state = sd.Items
		} else if err != nil {
			log.Printf("定时任务状态解析失败（排期与记录按空处理）: %v", err)
		}
	}

	now := time.Now()
	out := make([]Schedule, 0, len(doc.Items))
	for _, it := range doc.Items {
		if st, ok := state[it.ID]; ok {
			it.NextRun = st.NextRun
			it.Runs = st.Runs
		}
		// 上一次进程在执行中途退出：那条 running 永远等不到收尾，改写掉，
		// 否则界面上会一直显示「执行中」。
		for i := range it.Runs {
			if it.Runs[i].Status == runRunning {
				it.Runs[i].Status = runInterrupted
				it.Runs[i].Reason = "进程重启，本次执行未收尾"
				if it.Runs[i].FinishedAt.IsZero() {
					it.Runs[i].FinishedAt = now
				}
			}
		}
		if err := normalizeSchedule(&it, now, false); err != nil {
			log.Printf("跳过一条无法解析的定时任务 %q: %v", it.ID, err)
			continue
		}
		if len(out) >= maxSchedules {
			break
		}
		out = append(out, it)
	}
	return out
}

// saveLocked 先写定义、再写状态。两次写都是原子替换；中间崩溃只会让状态
// 落后于定义（下次启动按规则重算排期），不会出现「定义丢了但状态还在」。
func (s *ScheduleStore) saveLocked() error {
	defs := make([]scheduleDef, 0, len(s.items))
	state := make(map[string]scheduleState, len(s.items))
	for _, it := range s.items {
		defs = append(defs, defOf(it))

		runs := it.Runs
		if runs == nil {
			runs = []ScheduleRun{}
		}
		state[it.ID] = scheduleState{NextRun: it.NextRun, Runs: runs}
	}
	if err := atomicWriteJSON(s.etcDir, s.etcPath, scheduleDefDoc{
		Format: scheduleFormat, Version: scheduleVersion, Items: defs,
	}); err != nil {
		return fmt.Errorf("写入定时任务失败: %w", err)
	}
	if err := atomicWriteJSON(s.varDir, s.statePath, scheduleStateDoc{
		Format: scheduleStateFormat, Version: scheduleVersion, Items: state,
	}); err != nil {
		return fmt.Errorf("写入定时任务状态失败: %w", err)
	}
	return nil
}

// List 返回全部任务（按创建时间正序）。副本，外部改不动内存状态。
func (s *ScheduleStore) List() []Schedule {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Schedule, 0, len(s.items))
	for _, it := range s.items {
		out = append(out, cloneSchedule(it))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Upsert 新建或按 id 更新。hasEnabled 用来区分「客户端没传 enabled」与「显式传 false」：
// 前者新建时默认启用、更新时保持原值。
func (s *ScheduleStore) Upsert(in Schedule, hasEnabled bool) (Schedule, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.indexLocked(in.ID)
	fresh := idx < 0
	if fresh {
		if len(s.items) >= maxSchedules {
			return Schedule{}, fmt.Errorf("定时任务最多 %d 个，先删掉不用的", maxSchedules)
		}
		in.ID = newScheduleID()
		in.CreatedAt = now
		in.Runs = nil
		if !hasEnabled {
			in.Enabled = true
		}
	} else {
		prev := s.items[idx]
		in.CreatedAt = prev.CreatedAt
		in.Runs = prev.Runs
		if !hasEnabled {
			in.Enabled = prev.Enabled
		}
	}
	if err := normalizeSchedule(&in, now, true); err != nil {
		return Schedule{}, err
	}
	in.UpdatedAt = now
	if fresh {
		s.items = append(s.items, in)
	} else {
		s.items[idx] = in
	}
	if err := s.saveLocked(); err != nil {
		return Schedule{}, err
	}
	return cloneSchedule(in), nil
}

func (s *ScheduleStore) Delete(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return false, nil
	}
	s.items = append(s.items[:idx], s.items[idx+1:]...)
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// SetEnabled 启停。启用时重新排期：单次任务若开始时间已过就拒绝，
// 避免出现「点了启用但永远不跑」。
func (s *ScheduleStore) SetEnabled(id string, on bool) (Schedule, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return Schedule{}, fmt.Errorf("任务不存在")
	}
	sch := &s.items[idx]
	if on {
		if sch.StartAt.IsZero() {
			return Schedule{}, fmt.Errorf("任务缺少开始时间，请先编辑")
		}
		if sch.Repeat == "once" {
			if !sch.StartAt.After(now) {
				return Schedule{}, fmt.Errorf("开始时间已过，请编辑后重新启用")
			}
			sch.NextRun = sch.StartAt
		} else {
			next := nextOccurrence(sch, now)
			if next.IsZero() {
				return Schedule{}, fmt.Errorf("算不出下一次执行时间，请检查重复规则")
			}
			sch.NextRun = next
		}
		sch.Enabled = true
	} else {
		sch.Enabled = false
		sch.NextRun = time.Time{}
	}
	sch.UpdatedAt = now
	if err := s.saveLocked(); err != nil {
		return Schedule{}, err
	}
	return cloneSchedule(*sch), nil
}

// Due 返回「排期已到」的任务副本。只读：推进排期由 BeginRun / MarkSkipped 负责，
// 这样「看见了但没跑起来」（已有任务在运行）也能被记录。
func (s *ScheduleStore) Due(now time.Time) []Schedule {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Schedule
	for _, it := range s.items {
		if !it.Enabled || it.NextRun.IsZero() || it.NextRun.After(now) {
			continue
		}
		out = append(out, cloneSchedule(it))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].NextRun.Before(out[j].NextRun) })
	return out
}

// BeginRun 记一条 running 并立刻推进排期（单次任务顺带停用）。
// 先推进再执行：万一执行中崩溃，重启后不会把同一时刻再跑一遍。
func (s *ScheduleStore) BeginRun(id string, slot time.Time) (Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return Schedule{}, fmt.Errorf("任务不存在")
	}
	sch := &s.items[idx]
	sch.Runs = appendRun(sch.Runs, ScheduleRun{At: slot, Status: runRunning})
	s.advanceLocked(sch, slot)
	if err := s.saveLocked(); err != nil {
		return Schedule{}, err
	}
	return cloneSchedule(*sch), nil
}

// FinishRun 把 slot 对应的那条记录改成最终状态。
func (s *ScheduleStore) FinishRun(id string, slot time.Time, run ScheduleRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return fmt.Errorf("任务不存在")
	}
	sch := &s.items[idx]
	run.At = slot
	replaced := false
	for i := len(sch.Runs) - 1; i >= 0; i-- {
		if sch.Runs[i].At.Equal(slot) {
			sch.Runs[i] = run
			replaced = true
			break
		}
	}
	if !replaced {
		sch.Runs = appendRun(sch.Runs, run)
	}
	return s.saveLocked()
}

// MarkSkipped 记录一次「没跑成」：status 取 skipped（已有任务在运行）
// 或 missed（错过补跑窗口）。
func (s *ScheduleStore) MarkSkipped(id string, slot time.Time, status, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.indexLocked(id)
	if idx < 0 {
		return fmt.Errorf("任务不存在")
	}
	sch := &s.items[idx]
	sch.Runs = appendRun(sch.Runs, ScheduleRun{
		At: slot, Status: status, Reason: reason, FinishedAt: s.now(),
	})
	s.advanceLocked(sch, slot)
	return s.saveLocked()
}

// advanceLocked 把排期推到「slot 或现在」之后的下一次；单次任务到此为止。
//
// 基准取 max(slot, now)：NAS 休眠三天后开机，若从 slot 起逐次推进，每 5 秒
// 心跳都会再算出一个过去时刻、再记一条 missed —— 20 条历史会被垃圾记录刷满。
// 直接跳到下一个未来时刻，只留一条 missed。
func (s *ScheduleStore) advanceLocked(sch *Schedule, slot time.Time) {
	if sch.Repeat == "once" {
		sch.Enabled = false
		sch.NextRun = time.Time{}
		return
	}
	from := slot
	if now := s.now(); now.After(from) {
		from = now
	}
	sch.NextRun = nextOccurrence(sch, from)
}

func (s *ScheduleStore) indexLocked(id string) int {
	if id == "" {
		return -1
	}
	for i := range s.items {
		if s.items[i].ID == id {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// 校验与排期计算
// ---------------------------------------------------------------------------

// normalizeSchedule 归一化并校验。strict=true 是用户输入（越界直接报错），
// strict=false 是从磁盘读回（越界就修正，别因为一条坏数据让整个列表消失）。
func normalizeSchedule(sch *Schedule, now time.Time, strict bool) error {
	sch.Name = strings.TrimSpace(sch.Name)
	if sch.Name == "" {
		sch.Name = "定时任务"
	}
	if utf8.RuneCountInString(sch.Name) > maxScheduleName {
		if strict {
			return fmt.Errorf("名称最多 %d 个字符", maxScheduleName)
		}
		sch.Name = truncRunes(sch.Name, maxScheduleName)
	}

	switch sch.Mode {
	case "":
		sch.Mode = "both"
	case "both", "down", "up":
	default:
		if strict {
			return fmt.Errorf("测速方向只能是 both / down / up")
		}
		sch.Mode = "both"
	}

	if sch.DurationSec < 0 || sch.DurationSec > maxDurationSec {
		if strict {
			return fmt.Errorf("时长需在 1–%d 秒之间（留空跟随全局设置）", maxDurationSec)
		}
		sch.DurationSec = 0
	}
	if sch.Concurrency < 0 || sch.Concurrency > maxConcurrency {
		if strict {
			return fmt.Errorf("并发需在 1–%d 之间（留空跟随全局设置）", maxConcurrency)
		}
		sch.Concurrency = 0
	}
	if sch.BytesLimit < 0 {
		if strict {
			return fmt.Errorf("流量上限不能是负数")
		}
		sch.BytesLimit = 0
	}
	// 0 是「跟随全局设置」，不是错误；但 1..maxEndpoints 之外的值没有意义。

	sch.Repeat = strings.ToLower(strings.TrimSpace(sch.Repeat))
	switch sch.Repeat {
	case "":
		sch.Repeat = "once"
	case "once", "daily", "weekly":
	default:
		if strict {
			return fmt.Errorf("重复方式只能是 once / daily / weekly")
		}
		sch.Repeat = "once"
	}
	if sch.Repeat == "weekly" {
		days, err := normalizeWeekdays(sch.Weekdays, sch.StartAt)
		if err != nil {
			if strict {
				return err
			}
			days = nil
		}
		sch.Weekdays = days
	} else {
		sch.Weekdays = nil
	}

	// 拒绝零值：没有开始时间的任务既排不了期也说不清语义。
	if sch.StartAt.IsZero() {
		if strict {
			return fmt.Errorf("缺少开始时间")
		}
		sch.Enabled = false
		return nil
	}
	// 统一到本机时区：几点几分是「NAS 上的几点几分」，不是 UTC 的。
	sch.StartAt = sch.StartAt.In(time.Local)

	if sch.Runs == nil {
		sch.Runs = []ScheduleRun{}
	}
	if len(sch.Runs) > maxScheduleRuns {
		sch.Runs = sch.Runs[len(sch.Runs)-maxScheduleRuns:]
	}

	if !sch.Enabled {
		sch.NextRun = time.Time{}
		return nil
	}
	if sch.Repeat == "once" {
		if !sch.StartAt.After(now) {
			if strict {
				return fmt.Errorf("开始时间已过，请重新选择")
			}
			// 读盘时遇到「早已过期的单次任务」：留成停用，别在开机时补跑一次。
			sch.Enabled = false
			sch.NextRun = time.Time{}
			return nil
		}
		sch.NextRun = sch.StartAt
		return nil
	}
	next := nextOccurrence(sch, now)
	if next.IsZero() {
		if strict {
			return fmt.Errorf("算不出下一次执行时间，请检查每周的星期选择")
		}
		sch.Enabled = false
		sch.NextRun = time.Time{}
		return nil
	}
	sch.NextRun = next
	return nil
}

// normalizeWeekdays 把 1..7 去重排序；空列表时退回开始时间所在的星期。
func normalizeWeekdays(in []int, start time.Time) ([]int, error) {
	seen := make(map[int]struct{}, 7)
	out := make([]int, 0, 7)
	for _, d := range in {
		if d < 1 || d > 7 {
			return nil, fmt.Errorf("星期取值为 1（周一）到 7（周日）")
		}
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	if len(out) == 0 {
		if start.IsZero() {
			return nil, fmt.Errorf("每周任务至少要选一天")
		}
		out = append(out, isoWeekday(start))
	}
	sort.Ints(out)
	return out, nil
}

// isoWeekday 把 Go 的周日=0 换成 ISO 的周一=1…周日=7。
func isoWeekday(t time.Time) int {
	return int(t.Weekday()+6)%7 + 1
}

// nextOccurrence 返回 from 之后（严格大于）的第一个执行时刻。
// 单次任务没有「下一次」，返回零值。
func nextOccurrence(sch *Schedule, from time.Time) time.Time {
	if sch.StartAt.IsZero() || sch.Repeat == "once" {
		return time.Time{}
	}
	loc := sch.StartAt.Location()
	base := sch.StartAt.In(loc)
	from = from.In(loc)
	// 只取「几点几分」，秒与纳秒丢弃：定时任务精度到分钟。
	hour, minute := base.Hour(), base.Minute()

	switch sch.Repeat {
	case "daily":
		t := time.Date(from.Year(), from.Month(), from.Day(), hour, minute, 0, 0, loc)
		for i := 0; i < 3 && !t.After(from); i++ {
			t = t.AddDate(0, 0, 1)
		}
		if t.After(from) {
			return t
		}
		return time.Time{}

	case "weekly":
		days := sch.Weekdays
		if len(days) == 0 {
			days = []int{isoWeekday(base)}
		}
		for i := 0; i < 8; i++ {
			d := from.AddDate(0, 0, i)
			t := time.Date(d.Year(), d.Month(), d.Day(), hour, minute, 0, 0, loc)
			if !t.After(from) {
				continue
			}
			for _, want := range days {
				if isoWeekday(t) == want {
					return t
				}
			}
		}
		return time.Time{}
	}
	return time.Time{}
}

// ---------------------------------------------------------------------------
// 副本与 ID
// ---------------------------------------------------------------------------

func cloneSchedule(in Schedule) Schedule {
	out := in
	if in.Weekdays != nil {
		out.Weekdays = append([]int{}, in.Weekdays...)
	}
	// 用非 nil 的空切片作起点：append(nil) 在「零条记录」时返回 nil，
	// 序列化成 null 会让前端要多判一次空值。契约上 runs 永远是数组。
	if in.Runs != nil {
		out.Runs = append([]ScheduleRun{}, in.Runs...)
	}
	return out
}

// appendRun 追加一次记录并裁到上限（保留最近的）。
func appendRun(runs []ScheduleRun, r ScheduleRun) []ScheduleRun {
	runs = append(runs, r)
	if len(runs) > maxScheduleRuns {
		runs = runs[len(runs)-maxScheduleRuns:]
	}
	return runs
}

func newScheduleID() string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("sch_%d", time.Now().UnixNano())
	}
	return "sch_" + hex.EncodeToString(b[:])
}

// ---------------------------------------------------------------------------
// 调度器
// ---------------------------------------------------------------------------

// Scheduler 每 5 秒看一次排期，到点就调 App.startTask 起一局。
type Scheduler struct {
	app   *App
	store *ScheduleStore

	mu     sync.Mutex
	active string // 当前由定时任务发起的任务 id（空 = 无）

	stopOnce sync.Once
	stop     chan struct{}
}

func NewScheduler(app *App, store *ScheduleStore) *Scheduler {
	return &Scheduler{app: app, store: store, stop: make(chan struct{})}
}

func (s *Scheduler) Start() {
	go func() {
		defer guard("scheduler")
		s.tick(time.Now())
		t := time.NewTicker(scheduleTick)
		defer t.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-t.C:
				s.tick(time.Now())
			}
		}
	}()
}

func (s *Scheduler) Close() {
	s.stopOnce.Do(func() { close(s.stop) })
}

// Active 返回当前正在执行的定时任务 id（供状态接口展示）。
func (s *Scheduler) Active() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *Scheduler) setActive(id string) {
	s.mu.Lock()
	s.active = id
	s.mu.Unlock()
}

// clearActive 只在 active 仍是本任务时才清空：上一局收尾与新一局启动之间
// 有个极窄的窗口（引擎已置空、回调尚未跑），无条件清空会把新任务的标记抹掉。
func (s *Scheduler) clearActive(id string) {
	s.mu.Lock()
	if s.active == id {
		s.active = ""
	}
	s.mu.Unlock()
}

func (s *Scheduler) tick(now time.Time) {
	for _, sch := range s.store.Due(now) {
		slot := sch.NextRun
		if now.Sub(slot) > scheduleCatchUp {
			if err := s.store.MarkSkipped(sch.ID, slot, runMissed, "错过执行窗口（超过 10 分钟），不补跑"); err != nil {
				log.Printf("记录定时任务错过事件失败: %v", err)
			}
			continue
		}
		if s.app.EngineRunning() {
			// 手动任务或上一个定时任务还在跑：不排队、不打断，记一次跳过并推进排期。
			if err := s.store.MarkSkipped(sch.ID, slot, runSkipped, "已有任务在运行，本次跳过"); err != nil {
				log.Printf("记录定时任务跳过事件失败: %v", err)
			}
			continue
		}
		// 配置集可能已被删除：先给出可读原因，否则引擎只会报「没有可用的端点」。
		if sch.ProfileID != "" && !s.app.HasProfile(sch.ProfileID) {
			if err := s.store.MarkSkipped(sch.ID, slot, runFailed, "配置集已不存在，请重新选择"); err != nil {
				log.Printf("记录定时任务失败原因失败: %v", err)
			}
			continue
		}
		job, err := s.store.BeginRun(sch.ID, slot)
		if err != nil {
			log.Printf("定时任务 %s 无法启动: %v", sch.ID, err)
			continue
		}
		s.setActive(job.ID)
		// 同步启动：startTask 只做校验与置位，引擎在它自己的协程里跑。
		// 放同步执行，下一个 Due 项才能立刻看到「引擎已被占用」而记 skipped，
		// 而不是两个任务同时通过判空、第二个撞 409。
		s.start(job, slot)
	}
}

// start 调共用启动链路，并把结果写回任务记录。
// active 在整个执行期间保持，直到引擎收尾回调里才清掉。
func (s *Scheduler) start(sch Schedule, slot time.Time) {
	req := startReq{
		ProfileID:   sch.ProfileID,
		Mode:        sch.Mode,
		Concurrency: sch.Concurrency,
		DurationSec: sch.DurationSec,
		BytesLimit:  sch.BytesLimit,
	}
	_, apiErr := s.app.startTask(req, func(snap Snapshot, err error) {
		defer s.clearActive(sch.ID)
		run := ScheduleRun{At: slot, FinishedAt: time.Now()}
		if err != nil {
			run.Status, run.Reason = runFailed, err.Error()
		} else {
			run.Status, run.Reason = scheduleStatus(snap)
			run.DurationSec = snap.ElapsedSec
			run.AvgDown = snap.AvgRecv
			run.AvgUp = snap.AvgSent
			run.RecvTotal = snap.RecvTotal
			run.SentTotal = snap.SentTotal
		}
		if err := s.store.FinishRun(sch.ID, slot, run); err != nil {
			log.Printf("记录定时任务结果失败: %v", err)
		}
	})
	if apiErr != nil {
		s.clearActive(sch.ID)
		status := runFailed
		if apiErr.code == http.StatusConflict {
			status = runSkipped
		}
		log.Printf("定时任务「%s」未能启动: %s", sch.Name, apiErr.msg)
		if err := s.store.FinishRun(sch.ID, slot, ScheduleRun{
			At: slot, Status: status, Reason: apiErr.msg, FinishedAt: time.Now(),
		}); err != nil {
			log.Printf("记录定时任务失败原因失败: %v", err)
		}
	}
}

// scheduleStatus 把引擎的收尾原因翻译成执行状态：
// 用户中途按了停止 → stopped；一个字节都没跑成 → failed；其余都算 done。
func scheduleStatus(snap Snapshot) (string, string) {
	reason := snap.StopReason
	switch reason {
	case "手动停止", "服务退出":
		return runStopped, reason
	}
	if snap.RecvTotal == 0 && snap.SentTotal == 0 {
		if reason == "" {
			reason = "没有产生任何流量"
		}
		return runFailed, reason
	}
	return runDone, reason
}
