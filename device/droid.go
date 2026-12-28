// DroidBridge：Android 桥，底层走 adb。命令串为标准 adb 公开语法的
// 最小实现，未经真机标定（本环境无 Android 设备/adb 未装）——所有
// 失败显式报错，不猜输出。真机标定登记为 K-10 差异。
package device

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/config"
)

// DefaultShellAllow 是 DroidBridge.Shell 的命令白名单（首个 token 精确
// 匹配）。授权应用测试所需的观测/应用面命令，不含 rm/dd/mkfs 等破坏性
// 命令与网络工具。su 只作为「以 root 身份执行白名单内命令」的入口，
// 递归展开后再过一次白名单。
var DefaultShellAllow = []string{
	"id", "getprop", "ps", "ls", "cat", "logcat", "dumpsys", "pm", "am", "su",
}

// DroidBridge 是 adb 驱动的 Android 桥。
type DroidBridge struct {
	// ShellAllow 是 Shell 的命令白名单；nil 时用 DefaultShellAllow。
	ShellAllow []string
	// CaptureDir 是宿主机 pcap 落盘目录（注入口）；空时用本地数据目录下的
	// device_captures（config.DataDir()，与进程 CWD 脱钩）。
	CaptureDir string
}

// NewDroidBridge 构造默认桥。
func NewDroidBridge() *DroidBridge {
	return &DroidBridge{}
}

func (b *DroidBridge) allow() []string {
	if b.ShellAllow != nil {
		return b.ShellAllow
	}
	return DefaultShellAllow
}

func (b *DroidBridge) adb(ctx context.Context, args ...string) (string, error) {
	bin, err := lookTool("adb")
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("adb %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// allowTok 判白名单。
func (b *DroidBridge) allowTok(tok string) bool {
	for _, a := range b.allow() {
		if a == tok {
			return true
		}
	}
	return false
}

// shellSafeArg 校验要交给设备端 shell 的字符串：只允许保守字符集。
//
// 为什么不能只闸首 token：adb shell 会把 argv 重新拼成一条命令交给设备端
// /system/bin/sh 解释，参数里的 ; | & > < $ ` ( ) 与引号、换行同样会被执行。
// 旧实现只比首 token、且先 strings.Trim(tok, "\"'`;,()") 剥元字符——
// `ls; reboot` 的首 token 剥完是 `ls`，整条命令因此过了白名单（0.18.3 修）。
func shellSafeArg(s string) error {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == ' ', r == '-', r == '_', r == '.', r == '/', r == ':', r == ',', r == '=', r == '+', r == '@', r == '%':
		default:
			return fmt.Errorf("命令含设备端 shell 会解释的字符 %q（只允许字母数字与 - _ . / : , = + @ %% 与空格）", r)
		}
	}
	return nil
}

// validCaptureID：captureID 只接受 newCaptureID 的形态（32 位小写 hex）。
// 它既拼进设备端 pkill 命令，又派生出**宿主机** pull 落盘路径，必须既不可
// 注入也不可穿越。
func validCaptureID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// flatten 把「su -c <cmd>」形态递归拆出真实命令 token 序列，再整体过元字符闸
// 与白名单。非 su 形态原样返回。校验失败返回错误。
func (b *DroidBridge) flatten(command string) ([]string, error) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return nil, fmt.Errorf("空命令")
	}
	if cmd == "su" || strings.HasPrefix(cmd, "su ") {
		// 形态仅接受 su [-0] -c '<命令>'；其余 su 用法拒绝。
		rest := strings.TrimSpace(strings.TrimPrefix(cmd, "su"))
		if rest == "0" || strings.HasPrefix(rest, "0 ") {
			rest = strings.TrimSpace(strings.TrimPrefix(rest, "0"))
		}
		if !strings.HasPrefix(rest, "-c ") {
			return nil, fmt.Errorf("su 用法只支持 su [-0] -c '<命令>'")
		}
		inner := strings.TrimSpace(rest[len("-c "):])
		if len(inner) >= 2 && (inner[0] == '\'' || inner[0] == '"') && inner[len(inner)-1] == inner[0] {
			inner = inner[1 : len(inner)-1]
		} else if strings.ContainsAny(inner, "'\"") {
			return nil, fmt.Errorf("su -c 的命令必须整体用一对引号包住")
		}
		// su 不是绕过元字符闸的门：内层递归再过一遍。
		return b.flatten(inner)
	}
	if err := shellSafeArg(cmd); err != nil {
		return nil, err
	}
	toks := strings.Fields(cmd)
	if len(toks) == 0 {
		return nil, fmt.Errorf("空命令")
	}
	// 白名单闸的是命令（首个 token）；参数不进白名单（dumpsys package
	// 这类「命令 子命令」形态合法），参数里的路径由服务层
	// CommandPathsInScope 做 scope 闸——两层各守各的门。
	if !b.allowTok(toks[0]) {
		return nil, fmt.Errorf("命令 %q 不在设备 shell 白名单", toks[0])
	}
	return toks, nil
}

// Shell 白名单 + 越界路径双闸后执行 adb shell。调用方（服务层）已在
// 入口做过登记/root/scope 校验与审计；这里再做实现层防线。
func (b *DroidBridge) Shell(ctx context.Context, deviceID, command string) (string, error) {
	if strings.TrimSpace(deviceID) == "" {
		return "", fmt.Errorf("设备 id 为空")
	}
	toks, err := b.flatten(command)
	if err != nil {
		return "", err
	}
	return b.adb(ctx, append([]string{"-s", deviceID, "shell"}, toks...)...)
}

// ListFiles 用 ls -1 列目录（白名单内命令）。输出按行拆，空行与
// adb 无设备的报错行（含 "* daemon" / "adb: no devices"）透传给调用方
// 判断——不编造解析规则，标定后收紧。
func (b *DroidBridge) ListFiles(ctx context.Context, deviceID, path string) ([]string, error) {
	// path 同样进设备端 shell（adb shell ls -1 <path>），元字符闸不能漏。
	if err := shellSafeArg(path); err != nil {
		return nil, err
	}
	out, err := b.adb(ctx, "-s", deviceID, "shell", "ls", "-1", path)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "* ") && !strings.HasPrefix(line, "adb: ") {
			files = append(files, line)
		}
	}
	return files, nil
}

// validProxyPort 只接受 1..65535 的规范十进制端口（无前导零/空白/元字符）。
// 端口会进 adb reverse 与 adb shell settings 的 argv，绝不允许设备端 shell
// 解释的元字符；非法端口在触碰 adb 之前拒绝（fail-closed）。
func validProxyPort(port string) (string, bool) {
	if len(port) == 0 || len(port) > 5 || port[0] == '0' {
		return "", false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", false
	}
	return strconv.Itoa(n), true
}

// AttachHTTPProxy 把设备 HTTP(S) 流量指向平台受控的本地代理入口：
// adb reverse tcp:<port> tcp:<port> + settings put global http_proxy 127.0.0.1:<port>。
// 宿主机侧只监听 127.0.0.1 且唯一出口是同一项目 MITM 代理（带任务令牌），
// 设备侧不安装常驻服务、不写持久化脚本——「无持久化」边界不变。
func (b *DroidBridge) AttachHTTPProxy(ctx context.Context, deviceID, port string) error {
	p, ok := validProxyPort(port)
	if !ok {
		return fmt.Errorf("代理端口非法（应为 1..65535 十进制端口）：%q", port)
	}
	if strings.TrimSpace(deviceID) == "" {
		return fmt.Errorf("设备 id 为空")
	}
	if _, err := b.adb(ctx, "-s", deviceID, "reverse", "tcp:"+p, "tcp:"+p); err != nil {
		return fmt.Errorf("adb reverse 设备代理端口 %s 失败: %w", p, err)
	}
	// settings put global http_proxy 只接受 host:port（不含 userinfo）；
	// 任务身份由宿主机转发端在出网前注入 Proxy-Authorization，与 MITM egress 闸同口径。
	if _, err := b.adb(ctx, "-s", deviceID, "shell", "settings", "put", "global",
		"http_proxy", "127.0.0.1:"+p); err != nil {
		_, _ = b.adb(ctx, "-s", deviceID, "reverse", "--remove", "tcp:"+p)
		return fmt.Errorf("下发设备端全局代理失败: %w", err)
	}
	return nil
}

// DetachHTTPProxy 撤销设备端全局代理与 adb reverse 端口映射。
func (b *DroidBridge) DetachHTTPProxy(ctx context.Context, deviceID, port string) error {
	p, ok := validProxyPort(port)
	if !ok {
		return fmt.Errorf("代理端口非法（应为 1..65535 十进制端口）：%q", port)
	}
	if strings.TrimSpace(deviceID) == "" {
		return fmt.Errorf("设备 id 为空")
	}
	_, proxyErr := b.adb(ctx, "-s", deviceID, "shell", "settings", "delete", "global", "http_proxy")
	_, revErr := b.adb(ctx, "-s", deviceID, "reverse", "--remove", "tcp:"+p)
	if proxyErr != nil {
		return fmt.Errorf("清理设备端全局代理失败: %w", proxyErr)
	}
	if revErr != nil {
		return fmt.Errorf("清理 adb reverse 端口 %s 失败: %w", p, revErr)
	}
	return nil
}

// StartCapture 用设备端 tcpdump 起 pcap 抓包（root 前置），captureID 由
// 本层生成并返回，设备端文件名由它派生；StopCapture 终止并 pull 回本地
// 由服务层落盘。设备端后台进程只写 /sdcard 下自己的 capture 文件，
// 无任何回连/常驻服务安装——「无持久化」边界。
//
// ARCH-2.3：pcap 是**诊断/取证旁路**，不是设备流量入口——它绕过平台 MITM
// 出网闸与范围判定、不入 traffic 索引；服务层必须默认拒绝，并在 operator
// 显式确认诊断旁路后才允许启动，同时留告警与审计。设备流量统一走
// AttachHTTPProxy → 项目 MITM 代理。
func (b *DroidBridge) StartCapture(ctx context.Context, deviceID string) (string, error) {
	captureID, err := newCaptureID()
	if err != nil {
		return "", err
	}
	remote := b.captureRemotePath(captureID)
	// run_in_background 由 shell 语义承担（&），设备端 tcpdump 独立写文件。
	if _, err := b.adb(ctx, "-s", deviceID, "shell",
		fmt.Sprintf("su -c 'tcpdump -i any -s 0 -w %s' >/dev/null 2>&1 &", remote)); err != nil {
		return "", err
	}
	return captureID, nil
}

// StopCapture pkill 设备端 tcpdump 并把 pcap pull 回 localDir，返回本地
// 文件路径。
func (b *DroidBridge) StopCapture(ctx context.Context, deviceID, captureID string) (string, error) {
	// captureID 来自请求体：既拼进设备端 pkill 命令，又派生宿主机 pull 落盘
	// 路径——只认 newCaptureID 的形态，其余一律拒绝。
	if !validCaptureID(captureID) {
		return "", fmt.Errorf("captureID 非法（应为 32 位小写 hex）：%q", captureID)
	}
	remote := b.captureRemotePath(captureID)
	if _, err := b.adb(ctx, "-s", deviceID, "shell", "su", "-c", fmt.Sprintf("pkill -f %s", remote)); err != nil {
		return "", fmt.Errorf("停止设备端 tcpdump: %w", err)
	}
	// pcap 落到本地数据目录（或注入的 CaptureDir），绝不写进程 CWD；
	// captureID 已过 32 位小写 hex 闸，拼出的文件名无穿越风险。
	// P1-10：pcap 含明文设备流量，目录 0700 + 文件 0600，阻断同机 UID 65534
	// 遍历与读取（adb 以 root 落盘通常得 0644）。
	dir := b.captureLocalDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建本地抓包目录 %s: %w", dir, err)
	}
	// 存量部署可能遗留 0755 目录，MkdirAll 对已存在目录不改权限；
	// 拒绝软链目录并把权限收紧到 0700（不跟随软链 chmod）。
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("检查本地抓包目录 %s: %w", dir, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return "", fmt.Errorf("本地抓包目录 %s 不是普通目录", dir)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", fmt.Errorf("收紧本地抓包目录权限 %s: %w", dir, err)
		}
	}
	localPath := filepath.Join(dir, captureID+".pcap")
	// 预建 0600 收窄 pull 期间的暴露窗口；O_EXCL 避免跟随已有软链或改写既有文件。
	if f, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		_ = f.Close()
	}
	// pull 允许短暂重试（设备端落盘需要一点时间）；总上限 5s，避免挂死。
	var lastErr error
	for i := 0; i < 5; i++ {
		if _, err := b.adb(ctx, "-s", deviceID, "pull", remote, localPath); err == nil {
			// pull 可能重建文件或使用宽松 umask，成功后强制收紧到 0600。
			if err := os.Chmod(localPath, 0o600); err != nil {
				return "", fmt.Errorf("收紧抓包文件权限 %s: %w", localPath, err)
			}
			return localPath, nil
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	// 失败也不留 0644 半截 pcap。
	if _, err := os.Lstat(localPath); err == nil {
		_ = os.Chmod(localPath, 0o600)
	}
	return "", fmt.Errorf("pull %s: %v", remote, lastErr)
}

func (b *DroidBridge) captureRemotePath(captureID string) string {
	return fmt.Sprintf("/sdcard/artex_capture_%s.pcap", captureID)
}

// captureLocalDir 返回宿主机 pcap 落盘目录：注入优先，否则绑定本地数据目录。
func (b *DroidBridge) captureLocalDir() string {
	if b != nil {
		if dir := strings.TrimSpace(b.CaptureDir); dir != "" {
			return dir
		}
	}
	return filepath.Join(config.DataDir(), "device_captures")
}

// DebugApp 以 am start 拉起授权包的调试入口（root 前置由服务层闸）。
// entry 为空时用 launcher intent 形态 am start；包名 scope 校验在服务层。
func (b *DroidBridge) DebugApp(ctx context.Context, deviceID, bundleID string) error {
	_, err := b.adb(ctx, "-s", deviceID, "shell", "am", "start", "--attach-agent",
		fmt.Sprintf("%s/.artex.DebugEntry", strings.TrimSpace(bundleID)))
	return err
}

// AppInfo 用 dumpsys package 查授权包信息；原文透传，不做字段级解析
// （无真机标定，编造解析规则正是任务卡禁止的）。
func (b *DroidBridge) AppInfo(ctx context.Context, deviceID, bundleID string) (map[string]any, error) {
	out, err := b.adb(ctx, "-s", deviceID, "shell", "dumpsys", "package", strings.TrimSpace(bundleID))
	if err != nil {
		return nil, err
	}
	return map[string]any{"raw": out}, nil
}
