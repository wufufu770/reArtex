package actionpolicy

// ActionGate 决策核（任务包 reartex-agent-task-pack-v1 §7.3 / 卡 AUTO-23）。
//
// 卡面骨架声明 package guard；guard/ 是 Tier-0 保护面（不经评审不得触碰），
// 按 AUTO-21 已登记的分工落在本中立包（§7.2 明言 guard/AutoGate 只依赖
// internal/actionpolicy 不反向 import agent）——差异登记，语义与卡面一致。
//
// BeforeExecute 四步流（卡面原文钉住）：
//  1. scope / tenant / policy / budget 校验，越界直接 deny；
//  2. 从 ToolMeta + 结构化参数 + HTTP/SQL/CLI 语义识别实际 action，识别
//     失败 deny（fail-closed）；
//  3. 唯一需要人工确认的动作是删除：CreatePending 产审批请求 → 返回
//     delete_pending（审批仅对这一条 digest 生效，不形成永久 allowlist）；
//  4. 其他 scope 内非删除动作自动进入原有安全执行链（allow）。
//
// 宿主回放（AUTO-21 原则⑤）：ApprovalID 仅宿主回放时可注入，agent 输入
// 无权伪造——本核做两层防御：CallerKind==agent 且带 ApprovalID 一律 deny；
// 宿主回放走 ConsumeApproval 一次性核销（task/session/tool/目标/digest 全绑定
// 精确匹配，AUTO-47），核销失败 deny。放行的回放仍由宿主走完整安全管道（enforceToolPolicy → ActionGate
// → guardPanic → SoD executor → 真实工具）。
//
// 装配缺失 fail-closed（旧任务兼容）：ScopeChecker 未装配 → deny；删除
// 分类命中但 DeleteStore 未装配 → deny（绝不静默放行删除）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// ActionDecision 是闸门三态决策。
type ActionDecision string

const (
	DecisionAllow         ActionDecision = "allow"
	DecisionDeny          ActionDecision = "deny"
	DecisionDeletePending ActionDecision = "delete_pending"
)

// ActionEnvelope 是一次待执行动作的封套（宿主从工具调用投影）。
type ActionEnvelope struct {
	TaskID     int64
	SessionID  string
	ToolName   string
	Effect     ToolEffect
	Input      json.RawMessage
	TargetRefs []string
	ScopeID    string
	CallerKind string
	ApprovalID string // 仅宿主回放时可注入；agent 输入无权伪造
}

// ActionResult 是闸门决策结果。
type ActionResult struct {
	Decision   ActionDecision
	Reason     string
	ApprovalID string
}

// ScopeChecker 校验 envelope 的 scope / 租户 / 策略 / budget 面；返回 nil
// 表示在界内，非 nil 错误 = 越界（闸门转 deny，不透传错误）。
type ScopeChecker func(ctx context.Context, a ActionEnvelope) error

// DeleteApprovalStore 是删除审批存储面（AUTO-25 db.delete_approvals 落地；
// 本卡只定义接口 + 测试桩）。
type DeleteApprovalStore interface {
	// CreatePending 为一次精确删除请求建 pending 审批（按 digest 一次一议）。
	CreatePending(ctx context.Context, a ActionEnvelope, targets []string, digest string) (approvalID string, err error)
	// ConsumeApproval 一次性核销审批凭证：凭证必须存在、状态为 approved、未过期，
	// 且 bind 的 task / session / tool / 目标引用 / digest 与台账**逐项精确匹配**
	// （AUTO-47）；核销后不可复用。ok=false 表示凭证无效（不区分哪一项不符）。
	ConsumeApproval(ctx context.Context, approvalID string, bind ApprovalBinding) (ok bool, err error)
}

// ApprovalBinding 是核销时必须与台账逐项精确匹配的全绑定（AUTO-47）。由闸核从
// 本次动作的封套投影：任务/会话来自宿主运行上下文，工具名与目标引用来自本次
// 调用本身，digest 是本次入参摘要——任何一项与建单时不一致即失配。
type ApprovalBinding struct {
	TaskID     int64
	SessionID  string
	ToolName   string
	TargetRefs []string
	Digest     string
}

// ActionGate 是删除宿主拦截的决策闸。
type ActionGate struct {
	Scope ScopeChecker        // scope/租户/策略/budget 校验器（未装配=全 deny）
	Del   DeleteApprovalStore // 删除审批存储（未装配时删除动作 deny）
}

// CallerKindAgent 是 agent 侧调用者的标记（审批凭证不可经此通道注入）。
const CallerKindAgent = "agent"

// BeforeExecute 在真实工具执行前做确定性闸门决策（无模型参与）。
func (g *ActionGate) BeforeExecute(ctx context.Context, a ActionEnvelope) (ActionResult, error) {
	// 宿主回放分支：带审批凭证的调用先核销一次性凭证。
	if a.ApprovalID != "" {
		return g.replay(ctx, a)
	}

	// 1. scope / tenant / policy / budget 校验；越界直接 deny。
	if g == nil || g.Scope == nil {
		return ActionResult{Decision: DecisionDeny, Reason: "scope 校验器未装配（fail-closed）"}, nil
	}
	if err := g.Scope(ctx, a); err != nil {
		return ActionResult{Decision: DecisionDeny, Reason: err.Error()}, nil
	}

	// 2. 从 ToolMeta + 结构化参数 + HTTP/SQL/CLI 语义识别实际 action。
	meta := ToolMeta{Name: a.ToolName, Effect: a.Effect}
	class, targets, err := ClassifyAction(meta, a.Input)
	if err != nil {
		return ActionResult{Decision: DecisionDeny, Reason: "action cannot be classified"}, nil
	}

	// 3. 唯一需要人工确认的动作：删除。
	if class == ActionDelete {
		if g.Del == nil {
			return ActionResult{Decision: DecisionDeny, Reason: "删除审批存储未装配（fail-closed，删除绝不静默放行）"}, nil
		}
		if len(targets) == 0 {
			targets = []string{a.ToolName}
		}
		id, err := g.Del.CreatePending(ctx, a, targets, InputDigest(a.Input))
		if err != nil {
			return ActionResult{}, err
		}
		return ActionResult{
			Decision:   DecisionDeletePending,
			Reason:     "删除操作等待用户确认；尚未执行",
			ApprovalID: id,
		}, nil
	}

	// 4. 其他 scope 内非删除动作自动进入原有安全执行链。
	return ActionResult{Decision: DecisionAllow}, nil
}

// replay 处理宿主回放：核销一次性审批凭证（digest+task 精确匹配）。agent
// 通道注入凭证一律 deny（凭证只能由宿主回放路径注入）。
func (g *ActionGate) replay(ctx context.Context, a ActionEnvelope) (ActionResult, error) {
	if a.CallerKind == CallerKindAgent {
		return ActionResult{Decision: DecisionDeny, Reason: "审批凭证只能由宿主回放注入，agent 输入无权伪造"}, nil
	}
	if g == nil || g.Del == nil {
		return ActionResult{Decision: DecisionDeny, Reason: "删除审批存储未装配（fail-closed）"}, nil
	}
	ok, err := g.Del.ConsumeApproval(ctx, a.ApprovalID, ApprovalBinding{
		TaskID:     a.TaskID,
		SessionID:  a.SessionID,
		ToolName:   a.ToolName,
		TargetRefs: a.TargetRefs,
		Digest:     InputDigest(a.Input),
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !ok {
		return ActionResult{Decision: DecisionDeny, Reason: "审批凭证无效或不匹配（一次性凭证已核销或不存在）"}, nil
	}
	return ActionResult{Decision: DecisionAllow, Reason: "宿主回放：凭证核销通过，仍走完整安全管道"}, nil
}

// InputDigest 是精确到入参的审批摘要（sha256 hex；审批仅对这一条 digest
// 生效，参数改一个字节即失配）。
func InputDigest(input json.RawMessage) string {
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])
}

// String 是 ActionResult 的审计友好单行形式。
func (r ActionResult) String() string {
	return fmt.Sprintf("%s approval=%s reason=%s", r.Decision, r.ApprovalID, r.Reason)
}
