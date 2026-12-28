package playwrightguard

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// @playwright/mcp 官方支持的隔离参数（playwright.dev/mcp/configuration/options）：
//
//	--isolated: 浏览器 profile 常驻内存、不落盘；默认持久化 profile 会跨会话保留
//	            cookie/localStorage，故必须显式打开 --isolated。
//	--storage-state <path>: 仅用于隔离会话的初始状态；--isolated 与 --user-data-dir
//	            互斥，同时传会导致 MCP 启动失败。
//
// 官方 CLI 选项表**没有** --disable-dev-shm-usage（那是 Chromium 启动参数，只能走
// --config 的 browser.launchOptions.args 或容器层）；因此绝不往 MCP argv 塞该参数，
// /dev/shm 由本包的 Go watchdog ≥1GB 告警统一覆盖，puppeteer/Chromium 直启路径
// （skills/api-recon/scripts/runtime_harvest.js:97）已有 --disable-dev-shm-usage。
const (
	IsolatedFlag     = "--isolated"
	StorageStateFlag = "--storage-state"
	UserDataDirFlag  = "--user-data-dir"
	ShmDisableFlag   = "--disable-dev-shm-usage"
)

// EnsureMCPIsolation 在 MCP 启动 argv 上幂等装配会话隔离：
//   - 剔除 --user-data-dir（与 --isolated 互斥，持久化 profile 会跨任务共享状态）；
//   - 替换既有 --storage-state 为本次任务的路径（storageState=="" 时剥除旧值）；
//   - 补上 --isolated；不改动入参切片，兼容 --headless/--proxy-server/CA env。
func EnsureMCPIsolation(args []string, storageState string) []string {
	out := make([]string, 0, len(args)+3)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == UserDataDirFlag || strings.HasPrefix(a, UserDataDirFlag+"=") {
			if a == UserDataDirFlag && i+1 < len(args) {
				i++ // 跳过空格形态的值
			}
			continue
		}
		if a == StorageStateFlag || strings.HasPrefix(a, StorageStateFlag+"=") {
			if a == StorageStateFlag && i+1 < len(args) {
				i++
			}
			continue
		}
		out = append(out, a)
	}
	hasIsolated := false
	for _, a := range out {
		if a == IsolatedFlag {
			hasIsolated = true
			break
		}
	}
	if !hasIsolated {
		out = append(out, IsolatedFlag)
	}
	if storageState != "" {
		out = append(out, StorageStateFlag+"="+storageState)
	}
	return out
}

// DefaultStorageStateDir 是 per-task storage-state 文件的默认根目录。
// 允许运维/测试通过 ARTEX_PLAYWRIGHT_STATE_DIR 覆盖；路径仅用于隔离状态，不放凭据。
func DefaultStorageStateDir() string {
	if d := strings.TrimSpace(os.Getenv("ARTEX_PLAYWRIGHT_STATE_DIR")); d != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "artex-playwright-state")
}

// TaskStorageStatePath 按任务/会话派生确定性且互不共享的 storage-state 路径。
// 身份未知（taskID<=0 且 sessionID 为空）返回 ("", false) —— fail-closed：
// 绝不退回共享的全局状态文件；只有 --isolated 生效。
func TaskStorageStatePath(stateDir string, taskID int64, sessionID string) (string, bool) {
	if stateDir == "" {
		return "", false
	}
	if taskID > 0 {
		return filepath.Join(stateDir, "playwright-state", "task-"+strconv.FormatInt(taskID, 10)+".json"), true
	}
	if sessionID != "" {
		sum := sha256.Sum256([]byte(sessionID))
		return filepath.Join(stateDir, "playwright-state", "session-"+hex.EncodeToString(sum[:8])+".json"), true
	}
	return "", false
}

// StorageStateForRun 返回本次 run 实际存在的 storage-state 路径。
// @playwright/mcp 在 --storage-state 指向不存在文件时会启动失败，因此仅在文件
// 真实存在且为普通文件时注入；否则纯 --isolated（全新无状态上下文）。
func StorageStateForRun(stateDir string, taskID int64, sessionID string) string {
	p, ok := TaskStorageStatePath(stateDir, taskID, sessionID)
	if !ok {
		return ""
	}
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return p
}

// DescribeShm 给日志/告警用的可读描述。
func DescribeShm(s ShmInfo) string {
	return fmt.Sprintf("%s 可用 %d MiB / 总 %d MiB", s.Path, s.AvailableBytes>>20, s.TotalBytes>>20)
}
