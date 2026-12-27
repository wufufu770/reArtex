// Package device 实现 K-10（Android/iOS 设备测试）的桥接层。
//
// 边界（硬性，源自任务卡）：
//   - 本包是「授权应用测试」的设备桥，不是后渗透、不是 C2：无回连、
//     无持久化、无监听 socket（全包零 net.Listen/零自启写入，验收③的
//     代码审计面对应本文件头注释）。
//   - 设备必须由 operator 事先登记（db.devices）后才可被调用；未登记
//     设备在服务层一律拒绝，本包不做兜底放行。
//   - Android 需 root、iOS 需越狱是前置条件，条件不满足时上层任务
//     明确拒绝而不是降级偷跑。
//
// 命令串口径：底层走 adb / idevice* 系统工具。任务卡明确「命令名与
// 输出格式以实测设备为准，不编造具体命令串」——本仓库当前无真机
// （VMware 虚拟 USB，无 Android/iOS 设备接入），因此本包所有底层
// 命令为标准公开语法的最小实现，**未经真机标定**，失败一律显式报错
// （fail-closed），绝不猜测输出继续走。真机标定登记为 K-10 差异。
package device

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// 平台词表。BridgeFor 只认这两个词，其他一律拒绝。
const (
	PlatformAndroid = "android"
	PlatformIOS     = "ios"
)

// Device 是一台已登记的测试设备。存储形态见 db/devices.go（表 devices），
// 本结构是桥接层与服务层共用的传输形态（任务卡骨架原样保留字段语义）。
type Device struct {
	ID        string `json:"id"`       // 设备 id：adb serial / iOS UDID
	Platform  string `json:"platform"` // android | ios
	Rooted    bool   `json:"rooted"`   // Android root / iOS 越狱（operator 申报）
	Online    bool   `json:"online"`   // 最近一次桥接调用是否成功
	Scope     string `json:"scope"`    // 授权的应用包名/路径前缀（逗号分隔）
	OSVersion string `json:"os_version,omitempty"`
}

// 错误词表。全部为显式拒绝路径：调用方据此回 4xx 并记审计。
var (
	ErrDeviceNotRegistered = errors.New("设备未登记")
	ErrDeviceNotRooted     = errors.New("设备未 root/未越狱——任务拒绝，不降级")
	ErrDeviceOutOfScope    = errors.New("目标超出设备授权范围")
	ErrToolMissing         = errors.New("桥接工具未安装")
	ErrUnknownPlatform     = errors.New("未知设备平台")
)

// ValidPlatform 判平台词表。
func ValidPlatform(p string) bool {
	return p == PlatformAndroid || p == PlatformIOS
}

// scopeEntries 把设备 scope 字段拆成条目（去空白、去空项）。
// 约定：以 "/" 开头的条目是路径前缀（pathguard 式白名单），
// 其余条目是应用包名/bundle id（精确匹配）。
func scopeEntries(scope string) []string {
	var out []string
	for _, part := range strings.Split(scope, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// PathInScope 做 pathguard 式前缀匹配：目标路径必须落在 scope 中至少一个
// 路径前缀条目之内。scope 为空 = 未授权任何路径 = 全拒。
// 匹配规则：先用 path.Clean 消解 '.'/'..' 与重复分隔符（词法归一，不做设备端
// symlink 解析），再要求前缀逐字节相等且目标在前缀结束处是边界（前缀尾或 '/'），
// 避免 /data/data/com.a 放行 /data/data/com.ab；任何经 '..' 上溯出 scope 的路径
// （如 /data/data/com.a/../../etc/passwd → /etc/passwd）归一后不再落在任一前缀内，
// 一律拒绝（fail-closed）。
func PathInScope(scope, p string) bool {
	clean := path.Clean(strings.TrimSpace(p))
	if !strings.HasPrefix(clean, "/") {
		return false
	}
	for _, e := range scopeEntries(scope) {
		if !strings.HasPrefix(e, "/") {
			continue
		}
		root := path.Clean(e)
		if root == "/" || clean == root || strings.HasPrefix(clean, root+"/") {
			return true
		}
	}
	return false
}

// BundleInScope 做包名精确匹配（大小写敏感，包名本身区分大小写）。
func BundleInScope(scope, bundle string) bool {
	b := strings.TrimSpace(bundle)
	if b == "" {
		return false
	}
	for _, e := range scopeEntries(scope) {
		if strings.HasPrefix(e, "/") {
			continue
		}
		if e == b {
			return true
		}
	}
	return false
}

// CommandPathsInScope 尽力扫描 shell 命令串里的绝对路径 token，任一
// 绝对路径在 scope 外即拒绝。这是纵深防御（best-effort）：shell 的完整
// 等价路径形式无法穷举解析，真实权限边界以设备端 root 面为准，注释
// 如实登记该局限——不做「解析成功所以绝对安全」的虚假声明。
func CommandPathsInScope(scope, command string) error {
	for _, tok := range strings.Fields(command) {
		if strings.HasPrefix(tok, "/") {
			// 剥掉可能的引号与尾部标点后再判。
			tok = strings.Trim(tok, "\"'`;,()")
			if tok == "" || !strings.HasPrefix(tok, "/") {
				continue
			}
			if !PathInScope(scope, tok) {
				return fmt.Errorf("%w: 命令引用了 scope 外路径 %q", ErrDeviceOutOfScope, tok)
			}
		}
	}
	return nil
}
