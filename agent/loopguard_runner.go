package agent

// LoopGuardRunner 把 LoopGuard 包成 harness.HookRunner（0.15.34，批次 F）：
// PreToolUse 边界先做重复调用判定（第 2 次软警告、3× 硬拦），未拦再透传内层
//（SoD 合并闸）。放在 SoD 链外层的原因：空转拦截不消耗 SoD 账本行——重复调用
// 是流程缺陷不是裁决事件；且内层可能 deny，deny 后模型换参数重试属正常路径，
// 不该计入守卫。
//
// per-run 生命周期：engine 在每次 intent 执行时 NewLoopGuard() 一枚，
// 随 run 结束丢弃（重复检测是 run 内语义，跨 run 不累计——换意图/续跑是
// 新策略的开始）。
//
// H-03（0.15.199）增量：① 软警告（第 2 次）落日志——norma 分发器放行分支忽略
// message 参数（Tier-0），警告文本进不了模型上下文，人可见降级；② Stop 边界：
// 拦满 LoopGuardEscalateAfter ⇒ 优雅 halt（prevent=true，结构化摘要即收场文本
// ——本轮不再调模型），先于内层判定（halt 优先级最高）。

import (
	"context"
	"log"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

type loopGuardContextKey struct{}

// WithLoopGuard 把本次 run 的 LoopGuard 挂到执行上下文，供工具装饰器
// loopguardResultWrap 在工具结果尾部注入软警告与调用 ResetOnProgress。
// per-run 生命周期：调用方每次意图/chat 新建一枚并随 run 丢弃，不跨 run 持久化。
func WithLoopGuard(ctx context.Context, g *LoopGuard) context.Context {
	if ctx == nil || g == nil {
		return ctx
	}
	return context.WithValue(ctx, loopGuardContextKey{}, g)
}

// LoopGuardFromContext 取本次 run 的守卫（未挂时为 nil）。
func LoopGuardFromContext(ctx context.Context) *LoopGuard {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(loopGuardContextKey{}).(*LoopGuard)
	return g
}

// LoopGuardRunner 是 loopguard 的 HookRunner 包装。
type LoopGuardRunner struct {
	Inner harness.HookRunner
	Guard *LoopGuard
}

// NewLoopGuardRunner 组装（guard 为 nil 时不拦截，纯透传——防御性）。
func NewLoopGuardRunner(inner harness.HookRunner, guard *LoopGuard) *LoopGuardRunner {
	return &LoopGuardRunner{Inner: inner, Guard: guard}
}

// PreToolUse 先过 loopguard，未拦再进内层。
func (r *LoopGuardRunner) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	if r.Guard != nil {
		v := r.Guard.Observe(name, input)
		if v.Block {
			return true, v.Message, nil
		}
		if v.Warn {
			// 软警告：放行但人可见（模型可见性差异登记于 loopguard.go 文件头）。
			log.Printf("%s（tool=%s）", v.Message, name)
		}
	}
	if r.Inner != nil {
		return r.Inner.PreToolUse(ctx, name, input)
	}
	return false, "", nil
}

// PostToolUse 透传内层（loopguard 无后置逻辑）。
func (r *LoopGuardRunner) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if r.Inner != nil {
		r.Inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

// Stop：拦满上限或归一目标层连续命中 ⇒ 优雅 halt / 挂起当前意图并切换方向
// （卡面 H-03「每轮 livelock 上限」的落地通道——norma 的 Stop prevent=true
// 会以 ReasonStopHookPrevented 收场，返回的 message 即 run 的结构化收场摘要）。
// 未达阈值透传内层。
func (r *LoopGuardRunner) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	if r.Guard != nil && r.Guard.ShouldSwitchIntent() {
		return true, nil, r.Guard.HaltSummary()
	}
	if r.Inner != nil {
		return r.Inner.Stop(ctx, messages)
	}
	return false, nil, ""
}
