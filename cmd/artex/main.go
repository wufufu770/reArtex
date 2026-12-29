// Command artex runs the ARTEX backend: the dual SQLite graph stores,
// the event-driven exploration engine, and the JSON HTTP API consumed by the
// shadcn/ui frontend.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/internal/procguard"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/pathguard"
	"github.com/Autumn-27/artex/selfupdate"
	"github.com/Autumn-27/artex/server"
)

// version is the build version, injected at release time via
// -ldflags "-X main.version=<tag>". Defaults to "dev" for local builds.
var version = "dev"

// printVersion writes the build version to out.
//
// 镜像构建期要靠它确认装进去的二进制就是刚编出来的那个：直接 grep 二进制里的
// 版本串并不可靠（七位十六进制的版本号在几十 MB 的二进制里偶然出现的概率不小），
// 而版本号本身也可能短到无法区分。跑一次二进制拿它自己的输出，才是准确答案。
func printVersion(out io.Writer) {
	fmt.Fprintln(out, version)
}

const banner = `
    _    ____ _____ _______  __
   / \  |  _ \_   _| ____\ \/ /
  / _ \ | |_) || | |  _|  \  /
 / ___ \|  _ < | | | |___ /  \
/_/   \_\_| \_\|_| |_____/_/\_\
`

// printBanner writes the startup banner + version/runtime info to stdout.
func printBanner(addr string) {
	fmt.Print(banner)
	fmt.Println("  AI 自主渗透测试系统")
	fmt.Printf("  版本 %s  ·  %s/%s  ·  %s  ·  监听 %s\n\n",
		version, runtime.GOOS, runtime.GOARCH, runtime.Version(), addr)
}

// main only maps run's result onto the process exit code. The exit code is part
// of the update protocol — the supervising start script reads it to decide
// whether to relaunch us (see selfupdate.ExitRestart) — so the body has to live
// in a function that can *return* rather than os.Exit past its own defers.
func main() {
	os.Exit(run())
}

func run() int {
	// 配置损坏不得静默回落默认 data 目录：DataDirErr 把 LoadErr 的解析/读取错误
	// 明确上抛，启动期直接失败退出。
	defaultDataDir, err := config.DataDirErr()
	if err != nil {
		log.Printf("[config] 读取 data_dir 失败: %v", err)
		return 1
	}
	var (
		addr    = flag.String("addr", ":8787", "HTTP listen address")
		dataDir = flag.String("data", defaultDataDir, "data/work directory (precedence: -data flag > ARTEX_DATA_DIR env > config.json data_dir > data/ next to the binary; never deleted on version updates)")
		proxy   = flag.String("proxy", "127.0.0.1:8788", "traffic recording proxy address (empty to disable)")
		showVer = flag.Bool("version", false, "print build version and exit")
	)
	flag.Parse()

	if *showVer {
		printVersion(os.Stdout)
		return 0
	}

	// hand the build version to the server package so GET /api/health can report it
	// to the frontend top bar.
	server.BuildVersion = version

	printBanner(*addr)

	// capture backend logs into the in-memory sink (still to stderr) so the /logs
	// page can show a live log stream. Do this first, to catch startup logs too.
	server.StartLogCapture()

	// 平台进程自身加 /proc 保护：置为不可 dump 后，内核把它的 /proc/<pid>/*
	// 归到 root 所有，并拒绝没有 CAP_SYS_PTRACE 的进程 ptrace attach 它 ——
	// agent 的子进程读不到平台的环境块、文件描述符与内存。
	// 为什么用 prctl 而不是给 /proc 挂 hidepid=2：hidepid 需要重新挂载 /proc，
	// 而生产容器跑在 docker 默认 AppArmor profile 下，那条 profile 全局禁止
	// mount(2)；prctl 不需要任何 capability，能原样迁到生产。详见
	// internal/procguard 的包注释。
	// 失败就硬失败：这条保护不生效，agent 就还能读平台的 /proc。
	if err := procguard.Apply(); err != nil {
		log.Fatalf("[security] 设置 PR_SET_DUMPABLE 失败: %v", err)
	}

	// Self-update bootstrap: swap in a staged binary, or count a post-swap boot
	// attempt and roll back if the new build keeps dying. Must run before we open
	// the stores or bind a port — this may end with "exit and let the start script
	// relaunch me", and there is no point paying for either first.
	action, upState := selfupdate.Bootstrap()
	server.SetBootUpdateState(upState)
	if action == selfupdate.Restart {
		return selfupdate.ExitRestart
	}

	// surface which config file the binary reads (absolute, so `go run`'s relative
	// "config.json" — resolved against the CWD — is unambiguous).
	cfgPath, err := config.PathErr()
	if err != nil {
		log.Printf("[config] 确定配置文件路径失败: %v", err)
		return 1
	}
	if abs, e := filepath.Abs(cfgPath); e == nil {
		cfgPath = abs
	}
	if _, e := os.Stat(cfgPath); e == nil {
		log.Printf("[config] 配置文件: %s", cfgPath)
		// A-09（0.15.79）：config.json 可能含明文 DSN，登记进 pathguard 的
		// 平台秘密清单（agent 的文件工具一律不得读写）。只在文件真实存在时
		// 登记——Path() 对不存在的配置返回候选路径，无秘密可守。
		pathguard.SetSecretConfigPath(cfgPath)
	} else {
		log.Printf("[config] 配置文件: %s (不存在 — 将仅尝试环境变量 ARTEX_PG_DSN)", cfgPath)
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, shutdown := shutdownContext(sigCtx)
	defer shutdown(agent.AbortShutdown)

	mgr, err := server.NewManager(*dataDir, *proxy)
	if err != nil {
		log.Fatalf("open stores: %v", err)
	}
	defer mgr.Close()

	// 任务工作区前缀注入（0.15.5）：SoD 的「本地任务目录豁免」按
	// <data_dir>/tasks 判定——不注入就用容器默认 /app/data/tasks，裸机部署
	// 的本地文件操作会被当无目标动作全量拒绝（实测 授权测试靶场 靶场任务）。
	sod.SetTaskDirPrefix(filepath.Join(*dataDir, "tasks"))

	// Surviving this long means a freshly swapped-in build actually works, so drop
	// the upgrade marker and stop counting attempts. Until it fires, every boot
	// increments the count and a build that keeps dying gets rolled back.
	settle := time.AfterFunc(selfupdate.SettleDelay, selfupdate.Settle)
	defer settle.Stop()

	skillDir, err := config.SkillDirErr()
	if err != nil {
		// 目录建不出来或配置损坏 ⇒ 拒绝继续启动（不静默用不可用的技能目录）。
		log.Printf("[config] 技能目录初始化失败: %v", err)
		return 1
	}
	if abs, err := filepath.Abs(skillDir); err == nil {
		skillDir = abs
	}
	log.Printf("[config] skill 目录: %s", skillDir)
	// JWT keyDir 可经 ARTEX_KEY_DIR 覆盖（方案 v9 批次1③）：默认跟可执行文件
	// 走（容器内=镜像层，重建即丢 key、全端掉线）。compose 用独立挂载卷
	// /app/key 持久化——既不在镜像层，也不在可浏览的 dataDir（key 不可被
	// 文件管理器列出）。
	configuredKeyDir := strings.TrimSpace(os.Getenv("ARTEX_KEY_DIR"))
	keyDir := configuredKeyDir
	if keyDir == "" {
		keyDir = config.BaseDir()
	}
	// P1-7（A-16）：启动期只注入 config.Path() 时，实际生效的 JWT 签名密钥
	// （<ARTEX_KEY_DIR 或 BaseDir()>/jwt.key，server/auth.go:55-69）与主密钥
	// （ARTEX_MASTER_KEY_FILE，config/masterkey.go:52-76）都不在 pathguard
	// 清单里——裸机/自定义目录下 agent 文件工具可直接读到。这里按真实落点登记：
	//   - jwt.key 精确文件 + 显式 ARTEX_KEY_DIR 的目录级拒绝；
	//   - BaseDir()/jwt.key 与 <dataDir>/jwt.key（旧密钥/迁移窗口残留）；
	//   - <dataDir>/kb_token（KB 服务令牌，P2-1）；
	//   - ARTEX_MASTER_KEY_FILE 所指主密钥文件（专属父目录自动升级为拒绝根）。
	pathguard.RegisterSecretFile(filepath.Join(keyDir, "jwt.key"))
	if base, err := filepath.Abs(config.BaseDir()); err == nil {
		pathguard.RegisterSecretFile(filepath.Join(base, "jwt.key"))
	}
	if dataAbs, err := filepath.Abs(*dataDir); err == nil {
		pathguard.RegisterSecretFile(filepath.Join(dataAbs, "jwt.key"))
		// P2-1（替换后审查报告 §3.4）：KB 服务令牌（server/kb_api.go:49-77，0600）
		// 落在 dataDir 根且由 loadKBToken 懒生成；与 jwt.key 同口径按绝对路径登记，
		// 这样 agent 文件工具连首次启动前的创建窗口也读不到 / 覆盖不了它。
		pathguard.RegisterSecretFile(filepath.Join(dataAbs, "kb_token"))
	}
	if configuredKeyDir != "" {
		pathguard.RegisterSecretDir(keyDir)
	}
	if masterKey := config.MasterKeyPath(); masterKey != "" {
		pathguard.RegisterSecretFile(masterKey)
	}
	srv := server.New(ctx, mgr, skillDir, *dataDir, keyDir)
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           requestBodyLimit(srv.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		// 0.18.7（A12）：此前只有 ReadHeaderTimeout —— 头读完之后的 body 可以无限慢地
		// 滴（慢速 body 占连接），未认证端点还能拿大 body 打内存。ReadTimeout 覆盖
		//「头 + body 读完」全过程；取值刻意放大到 15 分钟，必须高于最大上传通道
		//（工作区上传 512 MiB）在慢链路上的耗时。
		ReadTimeout: 15 * time.Minute,
		IdleTimeout: 120 * time.Second,
		// 刻意不设 WriteTimeout：本进程有 5 处 SSE 长连接（日志订阅、侧问、MITM 流、
		// 更新进度、会话流），写超时会把它们在空闲时直接掐断。
	}

	go func() {
		log.Printf("ARTEX %s backend listening on %s (data=%s, workers=%d)", version, *addr, *dataDir, mgr.Workers())
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("serve: %v", err)
		}
	}()

	// Two ways out: a signal (normal stop → exit 0, the start script stops looping)
	// or a staged update / rollback (→ exit 75, the script relaunches us and the
	// bootstrap above installs the new build).
	code := 0
	select {
	case <-ctx.Done():
	case <-server.RestartRequested():
		code = selfupdate.ExitRestart
		shutdown(agent.AbortShutdown)
	}

	log.Println("shutting down...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		// Shutdown 超时（或其他错误）时仍有活跃连接（如 SSE 长连接）占着资源，
		// 必须显式 Close 强制断开残留连接，不能把错误丢掉后继续往下走。
		log.Printf("http shutdown: %v", err)
		if cerr := httpSrv.Close(); cerr != nil {
			log.Printf("http close: %v", cerr)
		}
	}
	// ARCH-SHUTDOWN-ORDER-1：defer 注册顺序按 LIFO 会先 mgr.Close()（关 PG 池）
	// 再 shutdown(ctx)（取消后台循环），存在循环在池已关闭后继续写库的窗口。
	// 这里显式先取消 ctx（CancelCauseFunc 幂等），再让 defer mgr.Close 收池。
	shutdown(agent.AbortShutdown)
	// P2-33：先等事件派发器退出再让 defer mgr.Close 关闭 PG 池，
	// 消除在途事件消费者写已关闭连接池的窗口。
	if srv != nil {
		srv.Stop()
	}
	return code
}

// shutdownContext deliberately does not derive from signalCtx. If it did, the
// parent's plain context.Canceled could win the race before AbortShutdown was
// attached to the child, losing the diagnostic cause in every running Agent.
func shutdownContext(signalCtx context.Context) (context.Context, context.CancelCauseFunc) {
	ctx, shutdown := context.WithCancelCause(context.Background())
	go func() {
		select {
		case <-signalCtx.Done():
			shutdown(agent.AbortShutdown)
		case <-ctx.Done():
		}
	}()
	return ctx, shutdown
}

// requestBodyLimit 给 /api/ 入口加默认 8 MiB（server.MaxDecodeBodyBytes，与
// decode/decodeMax 同口径）请求体上限：约 50 处 handler 直接
// json.NewDecoder(r.Body) 绕过 decodeMax，ReadTimeout 只限时长不限分配量，
// 必须由入口统一兜底。大体积上传白名单由 server.RequestBodyLimit 决定，
// 各自仍受 handler 自身的 MaxBytesReader / LimitReader 约束。
//
// 只拦有请求体的写方法：GET/HEAD/OPTIONS（含 5 处 SSE 长连接与流式下载）
// 原样透传，不碰 ResponseWriter；也不提前读 body，不破坏鉴权顺序。
func requestBodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.Body == nil ||
			r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		over := false
		// 用原始 w 构造 MaxBytesReader：保留 net/http 的 requestTooLarger 语义，
		// 使 handler 内层 MaxBytesReader 的既有 413 行为不变。
		limited := &bodyLimitReader{
			ReadCloser: http.MaxBytesReader(w, r.Body, server.RequestBodyLimit(r)),
			overLimit:  &over,
		}
		limitW := &bodyLimitResponseWriter{ResponseWriter: w, overLimit: &over}
		r.Body = limited
		next.ServeHTTP(limitW, r)
		if over && !limitW.wrote {
			writeBodyTooLarge(limitW.ResponseWriter)
		}
	})
}

// bodyLimitReader 只标记「入口上限」触发的 *http.MaxBytesError，不把内层
// MaxBytesReader 的更小上限误判成入口超限（保持既有 400/413 分支原样）。
type bodyLimitReader struct {
	io.ReadCloser
	overLimit *bool
}

func (b *bodyLimitReader) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		*b.overLimit = true
	}
	return n, err
}

// bodyLimitResponseWriter 在入口超限发生时把 handler 原本的 400/200 响应
// 替换成固定 413 文案（不回显原始错误）；未超限时完全透明，并转发 Flush/
// Hijack/Unwrap，不影响流式响应。
type bodyLimitResponseWriter struct {
	http.ResponseWriter
	overLimit  *bool
	wrote      bool
	overridden bool
}

func (w *bodyLimitResponseWriter) WriteHeader(code int) {
	if !w.wrote && *w.overLimit {
		w.wrote = true
		w.overridden = true
		writeBodyTooLarge(w.ResponseWriter)
		return
	}
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *bodyLimitResponseWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.overridden {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *bodyLimitResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *bodyLimitResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *bodyLimitResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func writeBodyTooLarge(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = w.Write([]byte(`{"error":"请求正文过大"}` + "\n"))
}
