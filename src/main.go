package main

import (
	"context"
	"embed"
	"flag"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web/*
var webFS embed.FS

func main() {
	var (
		port     = flag.Int("port", 8976, "HTTP 监听端口（UI + API，仅绑定回环地址）")
		sock     = flag.String("sock", "", "Unix Socket 路径（fnOS 统一网关入口，留空则只开 TCP）")
		dataDir  = flag.String("data-dir", "", "可写数据目录 var/（crash.log 与 etc/ 的上级目录）")
		etcDir   = flag.String("etc-dir", "", "配置目录 etc/（builtin.json / user.json 落盘位置）")
		basePath = flag.String("base-path", "/app/fnspeed", "fnOS 网关挂载前缀")
		prof     = flag.Bool("pprof", false, "开放 /debug/pprof/ 性能剖析入口（排障用，仅本机回环可访问）")

		cloudSecret    = flag.String("cloud-secret", "", "云端清单 HMAC 校验密钥（优先级：本参数 > 环境变量 FNSPEED_CLOUD_SECRET > etc/cloud-secret 文件）")
		cloudAllowHTTP = flag.Bool("cloud-allow-http", false, "允许用 http 拉取云端清单（仅内网调试；默认强制 https）")
	)
	flag.Parse()

	if *dataDir == "" {
		*dataDir = "var"
	}
	if *etcDir == "" {
		*etcDir = filepath.Join(*dataDir, "etc")
	}
	if err := os.MkdirAll(*dataDir, 0755); err != nil {
		log.Printf("创建数据目录失败（继续运行，历史不落盘）: %v", err)
	}
	if err := os.MkdirAll(*etcDir, 0755); err != nil {
		log.Printf("创建配置目录失败（继续运行，保存会失败）: %v", err)
	}

	setCrashLog(*dataDir)

	ApplyKernelTuning()

	store := NewStore(*etcDir)
	settings := NewSettingsStore(*etcDir)
	// 定时任务按 fnOS 分工拆两处：定义进 etc/schedules.json（应用配置），
	// 排期与执行记录进 var/schedule-state.json（运行数据）。都不进配置集导出。
	schedules := NewScheduleStore(*etcDir, *dataDir)

	// 云配置要在 EnsureSeeded 之前读一次缓存：这样首次启动时默认区
	// 直接就是「云端清单」，界面第一帧看到的就是最新源。
	cloud := NewCloudManager(*etcDir)
	secret := *cloudSecret
	if secret == "" {
		secret = os.Getenv("FNSPEED_CLOUD_SECRET")
	}
	if secret != "" {
		cloud.SetSecret(secret)
	}
	cloud.SetAllowHTTP(*cloudAllowHTTP)
	cloud.SetEndpoint(cloudEndpointOf(settings.Get()))

	if cloud.LoadCache() {
		if ps, src := cloud.Base(); src == "cloud" {
			rev := cloud.Snapshot().Rev
			store.SetBase(ps, rev)
			log.Printf("云端清单已从缓存恢复：rev=%s，%d 个配置集（%s）", rev, len(ps), cloud.Path())
		}
	}

	app := NewApp(store, settings, cloud)
	cloud.SetOnChange(app.onCloudChange)
	app.schedules = schedules
	sched := NewScheduler(app, schedules)
	app.scheduler = sched

	log.Printf("全局参数：并发 %d / 时长 %ds（etc/settings.json）", settings.Get().Concurrency, settings.Get().DurationSec)
	cfg, seeded, note, err := store.EnsureSeeded()
	if err != nil {
		log.Printf("写入内置预设失败（继续用内存配置）: %v", err)
	}
	app.cfg, app.note = cfg, note
	if note != "" {
		log.Printf("配置恢复：%s", note)
	}
	if seeded {
		log.Printf("默认配置已同步（%d 个配置集），自建配置目录 %s", len(cfg.Profiles), store.Path())
	}
	log.Printf("配置集 %d 个，用户区 %s", len(cfg.Profiles), store.Path())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cloud.Start(ctx)
	if n := len(schedules.List()); n > 0 {
		log.Printf("定时任务 %d 个（定义 %s，状态 %s）", n, schedules.Path(), schedules.StatePath())
	}
	sched.Start()

	mux := http.NewServeMux()
	app.Register(mux)
	if *prof {
		registerPprof(mux)
		log.Printf("pprof 已开启（仅本机回环）：go tool pprof -top 'http://127.0.0.1:%d/debug/pprof/profile?seconds=30'", *port)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		b, err := webFS.ReadFile("web/index.html")
		if err != nil {
			http.Error(w, "前端资源缺失", http.StatusInternalServerError)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		// 明确禁止 MIME 嗅探：万一以后有人往这个目录塞了用户可控的内容，
		// 浏览器不会把它当 HTML/JS 执行。
		h.Set("X-Content-Type-Options", "nosniff")
		// 刻意不设置 X-Frame-Options / CSP frame-ancestors：
		// 应用要在飞牛 App 的 webview 与 FN Connect 的 iframe 中打开。
		_, _ = w.Write(b)
	})

	handler := withBasePath(mux, *basePath)

	// 只绑回环地址：对外入口一律走 fnOS 统一网关（Unix Socket）。
	// 应用中心要求「不监听公网端口」，绑 0.0.0.0 会被审核判为不合规；
	// 回环 + 网关也顺带挡住了局域网内未鉴权访问 API 的路径。
	srv := &http.Server{
		Addr:              "127.0.0.1:" + itoa(*port),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("fnspeed 启动，TCP 127.0.0.1:%d，网关前缀 %s", *port, *basePath)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("TCP 监听失败（可能端口被占用）: %v", err)
		}
	}()

	// fnOS 统一网关：网关拿到登录态后，把 /app/fnspeed/* 从 Unix Socket 转发进来。
	// 这条通道是「手机 App 内点开」和「FN Connect 远程打开」唯一可靠的方式——
	// 它复用 fnOS 的域名与 HTTPS，不受端口映射和 mixed-content 限制。
	if *sock != "" {
		_ = os.Remove(*sock)
		ln, err := net.Listen("unix", *sock)
		if err != nil {
			log.Printf("网关 socket 监听失败（应用仍可用 TCP 直连）: %v", err)
		} else {
			_ = os.Chmod(*sock, 0770)
			log.Printf("网关 socket 就绪 %s", *sock)
			go func() {
				if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
					log.Printf("网关 socket 退出: %v", err)
				}
			}()
		}
		defer func() { _ = os.Remove(*sock) }()
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig

	log.Println("收到退出信号，停止任务")
	// 先停调度器：否则退出瞬间到点的任务还会再起一局。
	sched.Close()
	app.mu.Lock()
	if app.engine != nil {
		app.engine.Stop("服务退出")
	}
	app.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
}

// withBasePath 让服务同时适配两种访问方式：
//  1. Nginx / App 反代到 /app/fnspeed/ → 剥掉前缀后交给 mux
//  2. 本机回环直连 http://127.0.0.1:8976/ → 原样交给 mux
//
// 前端一律使用相对路径（api/status），因此两种入口都能正确命中。
func withBasePath(h http.Handler, base string) http.Handler {
	base = strings.TrimSuffix(base, "/")
	if base == "" || base == "/" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == base {
			// 不带尾斜杠时相对路径会解析错，统一跳一次
			http.Redirect(w, r, base+"/", http.StatusMovedPermanently)
			return
		}
		if strings.HasPrefix(p, base+"/") {
			r.URL.Path = strings.TrimPrefix(p, base)
		}
		h.ServeHTTP(w, r)
	})
}

// registerPprof 挂上性能剖析入口，只在 -pprof 打开时调用。
//
// 每个 handler 前面都套了本机回环校验：进程虽然只绑 127.0.0.1，但同一个 mux
// 还挂在 fnOS 网关的 Unix Socket 上，不拦的话这个口子会顺着网关暴露给网页端。
// pprof 能看到完整调用栈与堆内容，不该有第二个入口。
func registerPprof(mux *http.ServeMux) {
	local := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil || !net.ParseIP(host).IsLoopback() {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/debug/pprof/", local(pprof.Index))
	mux.HandleFunc("/debug/pprof/cmdline", local(pprof.Cmdline))
	mux.HandleFunc("/debug/pprof/profile", local(pprof.Profile))
	mux.HandleFunc("/debug/pprof/symbol", local(pprof.Symbol))
	mux.HandleFunc("/debug/pprof/trace", local(pprof.Trace))
}

// itoa 只是 strconv.Itoa 的别名。
// 手写版本在 n==0 时返回空串（循环一次都不进，切片从末尾开始），
// 端口传 0 会拼成 "127.0.0.1:" —— 报错信息完全对不上原因，没必要为省一个
// import 留这个坑。
func itoa(n int) string { return strconv.Itoa(n) }
