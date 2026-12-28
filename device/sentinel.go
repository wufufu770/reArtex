// SentinelBridge：iOS 桥，底层走 libimobiledevice CLI（idevice*）。
// 本环境只有 libimobiledevice 运行库，无 idevice* 命令行工具、无真机：
// 全部方法 fail-closed。越狱检测以 operator 申报为准（登记字段 rooted），
// 桥接面不做猜测性检测；调试面需要 frida/ssh 等额外工具链，缺一律显式
// 拒绝。真机标定登记为 K-10 差异。
package device

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// SentinelBridge 是 idevice* 驱动的 iOS 桥。
type SentinelBridge struct{}

// NewSentinelBridge 构造默认桥。
func NewSentinelBridge() *SentinelBridge { return &SentinelBridge{} }

func (b *SentinelBridge) idevice(ctx context.Context, tool string, args ...string) (string, error) {
	bin, err := lookTool(tool)
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", tool, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// Shell：iOS 侧 shell 依赖越狱设备上的 ssh/frida 工具链，本桥不装任何
// 东西（无持久化边界），缺工具链直接 ErrToolMissing 拒绝。
func (b *SentinelBridge) Shell(ctx context.Context, deviceID, command string) (string, error) {
	return "", fmt.Errorf("%w: iOS shell 需要 ssh 工具链，未安装且未标定（fail-closed）", ErrToolMissing)
}

// ListFiles 用 AFC（idevice 的 afc 面只能看沙盒媒体区；沙盒应用目录
// 需要越狱 AFC2）。工具缺失/未越狱都在这一步显式失败。
func (b *SentinelBridge) ListFiles(ctx context.Context, deviceID, path string) ([]string, error) {
	out, err := b.idevice(ctx, "idevice_ls", "-u", deviceID, "-o", strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

// StartCapture：iOS 抓包需要远端虚拟接口（rvictl 只在 macOS）或越狱
// 设备端抓包工具链，Linux 桥上无对应实现——显式拒绝，不降级。
func (b *SentinelBridge) StartCapture(ctx context.Context, deviceID string) (string, error) {
	return "", fmt.Errorf("%w: iOS 抓包需要越狱设备端工具链（rvictl/pcapd），未标定（fail-closed）", ErrToolMissing)
}

// StopCapture 与 StartCapture 同因 fail-closed。
func (b *SentinelBridge) StopCapture(ctx context.Context, deviceID, captureID string) (string, error) {
	return "", fmt.Errorf("%w: iOS 抓包需要越狱设备端工具链（rvictl/pcapd），未标定（fail-closed）", ErrToolMissing)
}

// AttachHTTPProxy / DetachHTTPProxy：iOS 设备侧代理配置需 aesxp/配置描述文件或
// 越狱工具链，Linux 桥未标定——显式拒绝，不降级到 pcap 旁路（fail-closed）。
func (b *SentinelBridge) AttachHTTPProxy(ctx context.Context, deviceID, port string) error {
	return fmt.Errorf("%w: iOS 代理配置下发未标定（fail-closed，不降级到 pcap 旁路）", ErrToolMissing)
}
func (b *SentinelBridge) DetachHTTPProxy(ctx context.Context, deviceID, port string) error {
	return fmt.Errorf("%w: iOS 代理配置清理未标定（fail-closed）", ErrToolMissing)
}

// DebugApp 需要 frida 工具链；缺失显式拒绝。
func (b *SentinelBridge) DebugApp(ctx context.Context, deviceID, bundleID string) error {
	if _, err := lookTool("frida"); err != nil {
		return err
	}
	out, err := b.idevice(ctx, "frida", "-U", "-f", strings.TrimSpace(bundleID))
	if err != nil {
		return err
	}
	_ = out
	return nil
}

// AppInfo 用 ideviceinfo 查设备面信息 + ideviceinstaller 查授权包。
func (b *SentinelBridge) AppInfo(ctx context.Context, deviceID, bundleID string) (map[string]any, error) {
	info := map[string]any{}
	if out, err := b.idevice(ctx, "ideviceinfo", "-u", deviceID); err == nil {
		info["device"] = out
	} else {
		return nil, err
	}
	if bundleID != "" {
		if out, err := b.idevice(ctx, "ideviceinstaller", "-u", deviceID, "-l"); err == nil {
			info["apps"] = out
		}
	}
	return info, nil
}
