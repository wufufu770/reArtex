// K-10 桥接驱动接口。五类能力是接口方法，不是 shell 直通：实现层做
// 命令白名单（DroidBridge.ShellAllow）与参数校验，任务卡骨架原样保留。
//
// BridgeFor 是唯一构建源：平台词表外的平台直接拒绝；底层工具缺失时
// 各方法返回 ErrToolMissing（fail-closed），不做能力降级偷跑。
package device

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os/exec"
)

// newCaptureID 生成抓包会话 id（128bit 随机 hex）。
func newCaptureID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成 captureID: %v", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// Bridge 是设备五类能力的统一驱动面（任务卡骨架）。
// 实现：DroidBridge（adb）、SentinelBridge（idevice*）。
type Bridge interface {
	// Shell 在设备上执行白名单内的 shell 命令（未 root 拒绝）。
	Shell(ctx context.Context, deviceID, command string) (string, error)
	// ListFiles 列设备路径（scope 外路径由服务层用 PathInScope 拦截）。
	ListFiles(ctx context.Context, deviceID, path string) ([]string, error)
	// StartCapture 启动设备端抓包，返回 captureID（未 root 拒绝）。
	StartCapture(ctx context.Context, deviceID string) (captureID string, err error)
	// StopCapture 停止抓包并把 pcap 落到本地数据目录，返回本地文件路径
	// （StartCapture 的配对面；任务卡接口只有 Start，这里作为显式扩展
	// 补上——没有 stop 的 capture 无法产出可用 pcap，也不留常驻进程）。
	StopCapture(ctx context.Context, deviceID, captureID string) (string, error)
	// DebugApp 对授权 bundle 启动调试面（越狱/root 前置）。
	DebugApp(ctx context.Context, deviceID, bundleID string) error
	// AppInfo 查询授权 bundle 的应用信息。
	AppInfo(ctx context.Context, deviceID, bundleID string) (map[string]any, error)
	// AttachHTTPProxy 下发设备侧 HTTP(S) 代理配置：port 是平台受控转发端的
	// 十进制端口（1..65535），Android 走 adb reverse + 全局代理；iOS fail-closed。
	AttachHTTPProxy(ctx context.Context, deviceID, port string) error
	// DetachHTTPProxy 撤销设备侧代理配置与端口映射。
	DetachHTTPProxy(ctx context.Context, deviceID, port string) error
}

// BridgeFor 按 platform 返回驱动（任务卡骨架）。android→DroidBridge，
// ios→SentinelBridge；未知平台拒绝。
func BridgeFor(platform string) (Bridge, error) {
	switch platform {
	case PlatformAndroid:
		return NewDroidBridge(), nil
	case PlatformIOS:
		return NewSentinelBridge(), nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownPlatform, platform)
	}
}

// lookTool 解析桥接依赖的系统工具绝对路径；缺失即 ErrToolMissing。
// 只用 LookPath 解析 PATH 中已安装的工具，不做任何下载/安装——
// 桥接层零安装行为是「无持久化」边界的一部分。
func lookTool(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%w: %s 未安装", ErrToolMissing, name)
	}
	return p, nil
}
