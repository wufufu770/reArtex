// Package renderpipeline 是红框标注的出图管线（0.15.183 F-08）：annotate 解析
// 出行号区间 → 拼 HTML（行号 + 红框高亮）→ 渲染器（playwright 无头截图）出
// PNG → renderstore 内容寻址落盘 → db.render_images 登记。渲染器抽成接口：
// 单测用 fake 不碰浏览器；真实渲染是能力探测（不可用 = 明确报错，不出空白
// 图假装成功）。
package renderpipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/annotate"
)

// ErrRendererUnavailable 渲染器本体不可用（npx/playwright 未安装）；
// ErrRenderFailed 渲染执行失败（浏览器起不来/页面崩溃/超时）。两者分开：
// 不可用是环境事实（可引导安装），失败是执行事故（可重试/查日志）。
// ErrRendererBusy 是进程级并发闸饱和（暂时不可用）：包住 ErrRendererUnavailable，
// 让未逐项识别的调用方（WebFuzz capture 等）仍落在既有 503 分型，不破坏旧语义。
var (
	ErrRendererUnavailable = errors.New("playwright 渲染器不可用")
	ErrRenderFailed        = errors.New("playwright 渲染失败")
	ErrRendererBusy        = fmt.Errorf("%w: 渲染并发已满", ErrRendererUnavailable)
)

// 进程级渲染资源护栏（W4b / §3.1 3a）：renderSlots 是有界并发闸，跨请求
// 新建的 PlaywrightRenderer 实例共用同一把闸；maxRenderPNGBytes 限制单张
// 截图字节，避免 PNG 全量无界驻留内存。
const (
	maxConcurrentRenders = 3
	maxRenderPNGBytes    = 16 << 20
)

var renderSlots = make(chan struct{}, maxConcurrentRenders)

// setRenderProcessGroup 将子进程放入独立进程组（Unix Setpgid；用反射设置以兼容
// Windows 上字段名不同的 SysProcAttr，不引入 build tag 文件）。超时按 -pid 杀
// 整组，避免 npx 的子进程 chromium 成为孤儿常驻。
func setRenderProcessGroup(cmd *exec.Cmd) {
	attr := &syscall.SysProcAttr{}
	if f := reflect.ValueOf(attr).Elem().FieldByName("Setpgid"); f.IsValid() && f.Kind() == reflect.Bool {
		f.SetBool(true)
	}
	cmd.SysProcAttr = attr
}

// killRenderProcessGroup 杀整个进程组；失败退回单进程（Windows 上负 pid 无效）。
func killRenderProcessGroup(p *os.Process) error {
	if p == nil {
		return nil
	}
	if g, err := os.FindProcess(-p.Pid); err == nil && g.Kill() == nil {
		return nil
	}
	return p.Kill()
}

// useRenderProcessGroup 配置进程组与超时整组回收；与 exec.CommandContext 同用。
func useRenderProcessGroup(cmd *exec.Cmd) {
	setRenderProcessGroup(cmd)
	cmd.Cancel = func() error { return killRenderProcessGroup(cmd.Process) }
}

// readPNGCapped 先 Stat 拒绝超限文件，再以 LimitReader 读 limit+1 字节兜住
// Stat 与 Read 之间文件变大；绝不无界 os.ReadFile 一张 PNG。
func readPNGCapped(path string, limit int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("截图文件 %d 字节超过上限 %d 字节", info.Size(), limit)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("截图文件超过上限 %d 字节", limit)
	}
	return b, nil
}

// Input 是一次出图请求：单面报文原文 + 已解析的红框区间。
type Input struct {
	Side    annotate.Side
	Content string // 报文原文（head + body，行即红框定位单元）
	Ranges  []annotate.Range
}

// Renderer 把报文 + 红框区间渲染成 PNG 字节。
type Renderer interface {
	Render(ctx context.Context, in Input) ([]byte, error)
}

// Available 报告渲染器在当前环境是否可用（供测试跳过与端点预检）。
func PlaywrightAvailable(ctx context.Context) error {
	var p PlaywrightRenderer
	return p.probe(ctx)
}

// PlaywrightRenderer 用 npx playwright screenshot 无头出图。零新依赖：repo
// 已有 node + playwright（Dockerfile 预装），本包只是调用它。
type PlaywrightRenderer struct {
	Npx     string        // npx 可执行名（默认 npx；测试可注入绝对路径）
	Timeout time.Duration // 单次渲染超时（默认 30s）
}

// viewport 宽度：报文行较长，固定 960px 出图，高度按内容走 --full-page。
const viewportWidth = 960

// Render 拼页面并调用 playwright 截图。
func (p *PlaywrightRenderer) Render(ctx context.Context, in Input) ([]byte, error) {
	return p.RenderHTML(ctx, buildAnnotatedHTML(in))
}

// RenderHTML 把一份完整 HTML 渲染成 PNG（L-04 WebFuzz 重放证据，0.15.242）。
// 与 Render 共同一条 playwright 截图路径；调用方自己拼页（全量转义由拼页方
// 负责——证据原文绝不能当标记渲染）。同一探测与超时口径。
func (p *PlaywrightRenderer) RenderHTML(ctx context.Context, page []byte) ([]byte, error) {
	// 进程级有界并发闸：非阻塞超限即拒（ErrRendererBusy），不无限 fork
	// npx/chromium；annotate（Pipeline）与 WebFuzz capture 共用一把闸。
	select {
	case renderSlots <- struct{}{}:
		defer func() { <-renderSlots }()
	default:
		return nil, fmt.Errorf("%w（上限 %d，请稍后重试）", ErrRendererBusy, maxConcurrentRenders)
	}
	if err := p.probe(ctx); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "artex-render-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	pagePath := filepath.Join(dir, "page.html")
	if err := os.WriteFile(pagePath, page, 0o600); err != nil {
		return nil, err
	}
	shot := filepath.Join(dir, "shot.png")
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	npx := p.Npx
	if npx == "" {
		npx = "npx"
	}
	cmd := exec.CommandContext(cctx, npx, "playwright", "screenshot",
		"--viewport-size", fmt.Sprintf("%d,400", viewportWidth),
		"--full-page", "file://"+pagePath, shot)
	useRenderProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if cctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("%w: 超时（%s）", ErrRenderFailed, timeout)
		}
		return nil, fmt.Errorf("%w: %v: %s", ErrRenderFailed, err, clip(out))
	}
	png, err := readPNGCapped(shot, maxRenderPNGBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: 截图读取失败: %v", ErrRenderFailed, err)
	}
	return png, nil
}

// probe 一次性确认 playwright 可用。只查 --version 会误判：npx 能现场解析
// playwright CLI 的机器（CI runner 实证，v0.17.3 首推 go-test 红）版本查询
// 照样成功，真渲染才炸「Executable doesn't exist」——可用性 = 能真出图，所以
// 探测本身就是一次最小真实渲染（F-08「缺环境跳过不红」语义的落实）。版本查询
// 保留在前：完全没装 node/playwright 的环境快速失败并给出安装指引。
func (p *PlaywrightRenderer) probe(ctx context.Context) error {
	npx := p.Npx
	if npx == "" {
		npx = "npx"
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	vcmd := exec.CommandContext(pctx, npx, "playwright", "--version")
	useRenderProcessGroup(vcmd)
	out, err := vcmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %v: %s（需要 node + playwright + chromium，见 Dockerfile）",
			ErrRendererUnavailable, err, clip(out))
	}
	dir, derr := os.MkdirTemp("", "artex-probe-")
	if derr != nil {
		return derr
	}
	defer os.RemoveAll(dir)
	pagePath := filepath.Join(dir, "probe.html")
	if werr := os.WriteFile(pagePath, []byte("<!doctype html><title>probe</title>ok"), 0o600); werr != nil {
		return werr
	}
	shot := filepath.Join(dir, "probe.png")
	sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
	defer scancel()
	cmd := exec.CommandContext(sctx, npx, "playwright", "screenshot",
		"--viewport-size", "320,80", "file://"+pagePath, shot)
	useRenderProcessGroup(cmd)
	if sout, serr := cmd.CombinedOutput(); serr != nil {
		return fmt.Errorf("%w: playwright CLI 在但浏览器不可用（需 npx playwright install chromium）: %v: %s",
			ErrRendererUnavailable, serr, clip(sout))
	}
	return nil
}

// clip 截断工具输出（错误信息里只留有用片段）。
func clip(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// buildAnnotatedHTML 拼单面报文页：行号列 + 等宽正文，命中行套红框（2px 红
// 边 + 浅红底）。HTML 全量转义——报文是证据原文，绝不能当标记渲染。
func buildAnnotatedHTML(in Input) []byte {
	var b bytes.Buffer
	b.WriteString(`<!doctype html><html><head><meta charset="utf-8"><style>
body{margin:0;background:#fff;font:13px/1.55 "SFMono-Regular",Consolas,Menlo,monospace;}
.wrap{padding:12px 16px;}
.bar{font:600 13px system-ui,sans-serif;color:#7f1d1d;background:#fef2f2;border:1px solid #fecaca;
border-radius:4px;padding:4px 10px;margin-bottom:8px;display:inline-block;}
.row{display:flex;align-items:stretch;}
.ln{flex:0 0 46px;text-align:right;padding:0 8px 0 0;color:#9ca3af;user-select:none;}
.tx{flex:1;white-space:pre-wrap;word-break:break-all;padding:0 8px;}
.hl{border:2px solid #dc2626;background:#fee2e2;border-radius:3px;margin:1px 0;}
</style></head><body><div class="wrap">`)
	label := "响应"
	if in.Side == annotate.SideRequest {
		label = "请求"
	}
	fmt.Fprintf(&b, `<div class="bar">reArtex 标注 · %s面 · %d 处红框</div>`, label, len(in.Ranges))
	lines := strings.Split(in.Content, "\n")
	hl := make(map[int]bool, len(in.Ranges))
	for _, rg := range in.Ranges {
		for i := rg.From; i <= rg.To && i <= len(lines); i++ {
			hl[i] = true
		}
	}
	for i, line := range lines {
		n := i + 1
		cls := "row"
		if hl[n] {
			cls = "row hl"
		}
		fmt.Fprintf(&b, `<div class="%s"><div class="ln">%d</div><div class="tx">%s</div></div>`,
			cls, n, html.EscapeString(line))
	}
	b.WriteString(`</div></body></html>`)
	return b.Bytes()
}
