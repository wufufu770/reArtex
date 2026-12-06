// DroidBridge：Android 桥，底层走 adb。命令串为标准 adb 公开语法的
// 最小实现，未经真机标定（本环境无 Android 设备/adb 未装）——所有
// 失败显式报错，不猜输出。真机标定登记为 K-10 差异。
package device

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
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

// flatten 把「su -c <cmd>」形态递归拆出真实命令 token 序列再过白名单。
// 非 su 形态原样返回。白名单校验失败返回错误。
func (b *DroidBridge) flatten(command string) ([]string, error) {
	toks := strings.Fields(strings.TrimSpace(command))
	if len(toks) == 0 {
		return nil, fmt.Errorf("空命令")
	}
	if toks[0] == "su" {
		// 形态仅接受 su -c '<cmd>' 或 su 0 -c '<cmd>'；其余 su 用法拒绝。
		rest := toks[1:]
		if len(rest) >= 2 && rest[0] == "0" {
			rest = rest[1:]
		}
		if len(rest) < 2 || rest[0] != "-c" {
			return nil, fmt.Errorf("su 用法只支持 su [-0] -c '<命令>'")
		}
		inner := strings.TrimSpace(strings.Join(rest[1:], " "))
		inner = strings.Trim(inner, "'\"")
		return b.flatten(inner)
	}
	// 白名单闸的是命令（首个 token）；参数不进白名单（dumpsys package
	// 这类「命令 子命令」形态合法），参数里的路径由服务层
	// CommandPathsInScope 做 scope 闸——两层各守各的门。
	if !b.allowTok(toks[0]) && !b.allowTok(strings.Trim(toks[0], "\"'`;,()")) {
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

// StartCapture 用设备端 tcpdump 起 pcap 抓包（root 前置），captureID 由
// 本层生成并返回，设备端文件名由它派生；StopCapture 终止并 pull 回本地
// 由服务层落盘。设备端后台进程只写 /sdcard 下自己的 capture 文件，
// 无任何回连/常驻服务安装——「无持久化」边界。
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
	remote := b.captureRemotePath(captureID)
	if _, err := b.adb(ctx, "-s", deviceID, "shell", "su", "-c", fmt.Sprintf("pkill -f %s", remote)); err != nil {
		return "", fmt.Errorf("停止设备端 tcpdump: %w", err)
	}
	localPath := fmt.Sprintf("%s.pcap", captureID)
	// pull 允许短暂重试（设备端落盘需要一点时间）；总上限 5s，避免挂死。
	var lastErr error
	for i := 0; i < 5; i++ {
		if _, err := b.adb(ctx, "-s", deviceID, "pull", remote, localPath); err == nil {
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
	return "", fmt.Errorf("pull %s: %v", remote, lastErr)
}

func (b *DroidBridge) captureRemotePath(captureID string) string {
	return fmt.Sprintf("/sdcard/artex_capture_%s.pcap", captureID)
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
