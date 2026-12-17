package agent

import (
	"log"
	"path/filepath"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/noaadapter"
)

// noaWarn returns a diagnostics sink tagging non-fatal noa messages with the
// session, routed through the package logger (agents have no per-instance one).
func noaWarn(session string) func(string) {
	return func(msg string) { log.Printf("[noa] %s: %s", session, msg) }
}

// noa 是 norma v0.4.0 引入的「模型驱动上下文压缩」机制,作为平台实验功能由用户在
// 系统设置中开关。它与内置 compaction 互斥:noaadapter.Enable 是唯一入口,一次挂上
// 上下文接管器(Compactor)、Compress 工具与三段常驻提示词,不调用 Enable 即为关闭
// (内置 compaction 照常工作)。开关由每个 agent 注入的 noaEnabledFn 解析,每 run 读
// 一次,故切换只影响之后启动的 run,无需重建 agent。

// enableNoa 在解析器报告开启时把 noa 接入 opts。archiveRoot 是压缩原文的持久化基目录
// (取全局 workDir,各 agent 统一落在 <workDir>/noa 下,不随任务/意图目录分散),sessionID
// 命名其下的归档子目录(全局唯一,故同一基目录内不冲突)。
//
// noa 是实验功能:接入失败不得中断真实任务。发生错误时经 onWarn 上报并回退内置压缩。
// 启用成功时清掉 opts.Compaction,避免 agentcore 因「两个上下文管理器同时设置」告警。
func enableNoa(opts *agentcore.Options, enabled func() bool, archiveRoot, sessionID string, onWarn func(string)) {
	if enabled == nil || !enabled() {
		return
	}
	if opts.OnWarn == nil {
		opts.OnWarn = onWarn
	}
	// NOA-BOUNDARY-1：记录宿主原本的断点与已有追加段数。noaadapter.Enable 会把
	// 全部段（含宿主动态 tail 与记忆块）一并划进缓存前缀，启用成功后需重锚边界。
	origBoundary := opts.DynamicBoundary
	beforeAppend := len(opts.AppendSystemPrompt)
	if err := noaadapter.Enable(opts, noaadapter.Options{
		ArchiveBaseDir: filepath.Join(archiveRoot, "noa"),
		SessionID:      sessionID,
		OnWarn:         onWarn,
	}); err != nil {
		if onWarn != nil {
			onWarn("noa 压缩启用失败,回退内置压缩:" + err.Error())
		}
		return
	}
	// 只把 noa 自己追加的静态提示移进缓存前缀，宿主动态 tail 与记忆块留在断点外。
	reanchorNoaBoundary(opts, origBoundary, beforeAppend)
	// Compactor 覆盖 Compaction,但两者并存时 agentcore 每次会告警;明确清掉。
	opts.Compaction = nil
}

// reanchorNoaBoundary 重锚 noa 启用后的系统段与缓存断点（NOA-BOUNDARY-1）。
//
// noaadapter.Enable 把 noa 的静态提示追加到 AppendSystemPrompt，并把
// DynamicBoundary 设为 len(SystemPrompt)+len(AppendSystemPrompt)——这会把宿主
// 在 AppendSystemPrompt 里的记忆块、以及 SystemPrompt 断点之后的动态 tail
// （worker 逐意图 runDir/意图块/资产行、chat 逐轮 groupDigest/shared 等）全部
// 纳入缓存前缀。本函数把 Enable 新追加的段（opts.AppendSystemPrompt[beforeAppend:]）
// 从尾部取出，插到宿主原断点 origBoundary 的位置（SystemPrompt 内），并把断点
// 前移到 noa 段之后：
//
//	out = [stable..., noa..., tail..., memory...]
//	boundary = origBoundary + len(added)
//
// 这样 noa 静态提示被缓存，宿主动态 tail 与记忆块留在断点之外。
//
// 边界约定：
//   - 所有切片均重新分配，不与调用前的底层数组共享可写存储（防 append 别名）。
//   - added 为空时只恢复 origBoundary（Enable 仍会覆写断点），段数组不变。
//   - origBoundary <= 0 表示宿主明确不设缓存断点（anthropic 侧 b<=0 不加
//     cache_control）：noa 段追加到 SystemPrompt 末尾以保持宿主段序，断点保持 0。
//   - origBoundary 超出 SystemPrompt 长度时夹到末尾。
func reanchorNoaBoundary(opts *agentcore.Options, origBoundary, beforeAppend int) {
	if opts == nil {
		return
	}
	if beforeAppend < 0 {
		beforeAppend = 0
	}
	if beforeAppend > len(opts.AppendSystemPrompt) {
		beforeAppend = len(opts.AppendSystemPrompt)
	}
	added := opts.AppendSystemPrompt[beforeAppend:]
	if len(added) == 0 {
		opts.DynamicBoundary = origBoundary
		return
	}
	// 保留 Enable 之前就存在的追加段（如 W3 记忆块），并重新分配存储。
	kept := append([]string(nil), opts.AppendSystemPrompt[:beforeAppend]...)
	opts.AppendSystemPrompt = kept

	pos := origBoundary
	boundary := origBoundary
	if origBoundary <= 0 {
		// 宿主未设断点：noa 段放到 SystemPrompt 末尾，断点仍为 0。
		pos = len(opts.SystemPrompt)
		boundary = 0
	} else if pos > len(opts.SystemPrompt) {
		pos = len(opts.SystemPrompt)
		boundary = pos + len(added)
	} else {
		boundary = pos + len(added)
	}
	// 重新分配 SystemPrompt，避免 append 就地改写调用前的底层数组。
	system := make([]string, 0, len(opts.SystemPrompt)+len(added))
	system = append(system, opts.SystemPrompt[:pos]...)
	system = append(system, added...)
	system = append(system, opts.SystemPrompt[pos:]...)
	opts.SystemPrompt = system
	opts.DynamicBoundary = boundary
}
