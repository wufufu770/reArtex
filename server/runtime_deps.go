package server

import (
	"log"
	"os"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/credbreaker"
	"github.com/Autumn-27/artex/mcphttp"
	"github.com/Autumn-27/artex/traffic"
)

// ARTEX_RUNTIME_DEPS_MODE 控制旧包级 setter 的兼容口径：
//   - 空串 / 其它值 / "compat"（默认）：兼容双写——New() 中既保留旧包级 setter
//     的调用，又把同一份依赖登记进 RuntimeDeps，再由 installRuntimeDeps 显式装配；
//   - "explicit"：仅显式——New() 中跳过旧包级 setter 的直接调用，所有依赖统一
//     经 RuntimeDeps + installRuntimeDeps 落地。
//
// 为什么默认双写而不是一次性删掉旧行：既有测试与其它装配入口直接依赖包级全局，
// 一键删除会把它们全部打挂；双写让显式容器与旧路径在切换期行为完全等价，
// 待全部调用点迁移完再收紧开关。
const (
	envRuntimeDepsMode      = "ARTEX_RUNTIME_DEPS_MODE"
	runtimeDepsModeCompat   = "compat"
	runtimeDepsModeExplicit = "explicit"
)

// runtimeDepsMode 返回当前依赖装配模式（启动期读一次环境变量即可，进程内不变）。
func runtimeDepsMode() string {
	if strings.EqualFold(strings.TrimSpace(os.Getenv(envRuntimeDepsMode)), runtimeDepsModeExplicit) {
		return runtimeDepsModeExplicit
	}
	return runtimeDepsModeCompat
}

// runtimeDepsCompatMode 报告是否保留旧包级 setter 的兼容 forwarding。
func runtimeDepsCompatMode() bool {
	return runtimeDepsMode() != runtimeDepsModeExplicit
}

// keepLegacyWiring 执行 New() 里保留的旧包级 setter/全局赋值（兼容 forwarding）。
// 显式模式下不执行——对应依赖由 installRuntimeDeps 统一落地。
func keepLegacyWiring(legacy func()) {
	if legacy == nil || !runtimeDepsCompatMode() {
		return
	}
	legacy()
}

// RuntimeDeps 聚合 server.New 原本以包级全局 setter / 全局赋值注入的**非 Tier-0**
// 依赖。它是纯数据容器：构造两份 RuntimeDeps 互不触碰进程级状态，也不会互相污染；
// 真正落进全局落点的动作只发生在 (*Server).installRuntimeDeps。
//
// Tier-0 安全钩子（sod.SetContextReader、sodChainSlot、WrapHookRunner、
// agent.InstallActionGate、pathguard.SetSecretConfigPath）**刻意不在容器内**，
// 见 server/tier0_freeze.go 的冻结清单。
type RuntimeDeps struct {
	// --- mcphttp 包级注入 ---
	CredBreaker         *credbreaker.Breaker
	EgressDenialAuditor func(target, detail string)

	// --- engine 字段注入（总控播报 / 升级观察 / 空缺唤醒 / 暂停策略）---
	ActivityMirror          func(taskID string, r db.Activity)
	ClaimMirror             func(taskID, workerKey string, intentID int64, summary string)
	DenialWatcher           func(taskID, toolName, denialMessage string, intentID int64)
	GapOpener               func(taskID int64, kind, detail string)
	OnLLMQuotaExhausted     func(taskID string)
	OnLLMQuotaExhaustedSync func(taskID string) error
	OnNoProgressStall       func(taskID string)

	// --- agent 包级注入 ---
	PromptOverride      func(agentKey string) (string, bool)
	PromptSplitWarn     func(agentKey, reason string)
	RouteDecisionNotify func(agent.RouteDecision)
	// ThinkingOverride 的类型与 agent.SetThinkingOverride 的参数一致
	//（agent.thinkingOverrideFn 是未导出别名）。
	ThinkingOverride func(agentKey string) (thinking, effort string)
	SodReviewStore   agent.SodReviewStoreAPI
	ScrubSecretEnv   func()

	// --- traffic 包级注入 ---
	WebSearchScope *traffic.WebSearchScope
}

// installRuntimeDeps 把显式 RuntimeDeps 容器装配到真实宿主落点。
//
// nil 字段表示「本容器未提供该依赖」，不覆盖现有落点（不卸载）；因此既能装
// server.New 构造的完整集合，也能在定向单测里只注入关心的 fake 依赖。
// 所有写入与旧包级 setter 完全同值，compat / explicit 两档行为一致。
func (s *Server) installRuntimeDeps(deps RuntimeDeps) {
	if s == nil {
		return
	}
	if deps.CredBreaker != nil {
		mcphttp.SetCredBreaker(deps.CredBreaker)
	}
	if deps.EgressDenialAuditor != nil {
		mcphttp.SetEgressDenialAuditor(deps.EgressDenialAuditor)
	}
	if s.engine != nil {
		if deps.ActivityMirror != nil {
			s.engine.ActivityMirror = deps.ActivityMirror
		}
		if deps.ClaimMirror != nil {
			s.engine.ClaimMirror = deps.ClaimMirror
		}
		if deps.DenialWatcher != nil {
			s.engine.DenialWatcher = deps.DenialWatcher
		}
		if deps.GapOpener != nil {
			s.engine.GapOpener = deps.GapOpener
		}
		if deps.OnLLMQuotaExhausted != nil {
			s.engine.OnLLMQuotaExhausted = deps.OnLLMQuotaExhausted
		}
		// settleTask 额度拦截的同步暂停落点：显式容器未单独提供时默认复用宿主
		// 的同步自动暂停控制链（与异步版同链），无需改 server.New 的装配表。
		syncQuota := deps.OnLLMQuotaExhaustedSync
		if syncQuota == nil {
			syncQuota = s.autoPauseTaskOnLLMQuotaSync
		}
		s.engine.SetOnLLMQuotaExhaustedSync(syncQuota)
		if deps.OnNoProgressStall != nil {
			s.engine.OnNoProgressStall = deps.OnNoProgressStall
		}
	}
	if deps.PromptOverride != nil {
		agent.PromptOverride = deps.PromptOverride
	}
	if deps.PromptSplitWarn != nil {
		agent.PromptSplitWarn = deps.PromptSplitWarn
	}
	if deps.RouteDecisionNotify != nil {
		agent.RouteDecisionNotify = deps.RouteDecisionNotify
	}
	if deps.ThinkingOverride != nil {
		agent.SetThinkingOverride(deps.ThinkingOverride)
	}
	if deps.SodReviewStore != nil {
		agent.SodReviewStore = deps.SodReviewStore
	}
	if deps.ScrubSecretEnv != nil {
		deps.ScrubSecretEnv()
	}
	if deps.WebSearchScope != nil {
		traffic.InstallWebSearchScope(deps.WebSearchScope)
	}
	log.Printf("[runtime-deps] 显式依赖容器装配完成（mode=%s）", runtimeDepsMode())
}
