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
// 宿主回放（AUTO-21 原则⑤ + AUTO-48 两段校验）：ApprovalID 仅宿主回放时可注入，
// agent 输入无权伪造——CallerKind==agent 且带 ApprovalID 一律 deny。
//
// 「已批准」不等于通行证：回放**不短路**，必须重跑当前执行许可，再核销凭证。
//   第 1 段 当前执行许可（不消耗凭证）：重跑本核第 1 步 g.Scope（生产装配是
//     直通校验器，但**必须真的调用**，不得跳过）与第 2 步 ClassifyAction——
//     识别失败 deny；识别结果必须是删除（审批只对删除签发），非删除 deny；
//     目标引用由本核产出（AUTO-47 的接线层投影收口进闸核，单一识别面）。
//   第 2 段 审批有效性 + 原子核销（单条语句）：ConsumeApproval 全绑定精确匹配
//     （task/session/tool/目标/digest，AUTO-47）+ 未过期 + 审批绑定的 scope_version
//     必须等于**当前**任务范围版本（当前版本在核销语句内取，防 TOCTOU）。
// 前置检查失败一律**不消耗凭证**、直接拒绝。放行的回放仍由宿主走完整安全管道
// （enforceToolPolicy → ActionGate → guardPanic → SoD executor → 真实工具）。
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

	// 运行面身份三面（AUTO-59）：这次动作在哪条 lane、哪个意图、哪个工作目录下
	// 发起。三者一律由宿主从**运行上下文**读出后以纯数据类型送进来（agent 层
	// 读 ctx 与执行期形参），闸核只做投影、不解释：
	//   - **不解析入参 JSON**（入参是调用方可填字段，采信它等于让调用方自报身份）；
	//   - **不从台账行反查**（反查是猜测，并发运行面下有歧义）；
	//   - **不兜底**（空值不得填 "/"、进程 cwd、任务级目录或零值冒充——空就一路
	//     传到台账，由台账的精确相等谓词拒建单/拒核销，方向是删不了）。
	AgentKey   string
	IntentID   int64
	WorkingDir string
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
	// AUTO-48：台账侧同时要求审批绑定的 scope_version 等于当前任务范围版本
	// （当前版本在核销那一条语句里取，不经本接口传参——传参会重新打开 TOCTOU）。
	ConsumeApproval(ctx context.Context, approvalID string, bind ApprovalBinding) (ok bool, err error)
}

// ApprovalBinding 是核销时必须与台账逐项精确匹配的全绑定（AUTO-47）。由闸核从
// 本次动作的封套投影：任务/会话来自宿主运行上下文，工具名来自本次调用本身，
// 目标引用由闸核自己的 ClassifyAction 产出（不采信封套里的 TargetRefs——那是
// 调用方可填字段，采信它等于让调用方自报绑定），digest 是本次入参摘要——任何
// 一项与建单时不一致即失配。
//
// 刻意**不含** ScopeVersion：当前范围版本必须在核销语句内读取（防 TOCTOU），
// 由台账实现自行闭合；闸核不预读、不传参。
//
// AUTO-59：运行面身份三面（AgentKey / IntentID / WorkingDir）与目标引用同一条
// 纪律——**一律从本次封套投影**，闸核不从入参 JSON 解析、不从台账行反查、不给
// 零值兜底。建单腿（CreatePending 收 envelope）与回放腿（本结构体）因此同源：
// 同一运行面发起的建单与回放，三面逐字相等；换 lane / 换意图 / 换目录即失配，
// 台账条件更新 0 行 ⇒ 凭证无效（fail-closed）。
type ApprovalBinding struct {
	TaskID     int64
	SessionID  string
	ToolName   string
	TargetRefs []string
	Digest     string
	// 运行面身份三面：取值口径与 ActionEnvelope 同名三段逐字一致（同一封套投影）。
	AgentKey   string
	IntentID   int64
	WorkingDir string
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
	// 宿主回放分支：带审批凭证的调用**不短路**——重跑当前执行许可（scope +
	// 动作识别）后才核销一次性凭证（AUTO-48 两段校验，见 replay）。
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

// replay 处理宿主回放（AUTO-48 两段校验，顺序钉死：先当前许可、后原子核销）。
//
//	防御：CallerKind==agent 一律 deny（凭证只能由宿主回放路径注入）。
//	装配：Scope 或 Del 未装配一律 deny（fail-closed，绝不因「有凭证」就放行）。
//	第 1 段（不消耗凭证）：g.Scope(ctx,a) + ClassifyAction；识别失败 / 非删除 → deny。
//	第 2 段（单条语句原子核销）：全绑定 + 未过期 + scope_version 等于当前版本。
//
// 前置检查失败**不消耗凭证**：核销只在第 1 段全部通过后才会被调用。
func (g *ActionGate) replay(ctx context.Context, a ActionEnvelope) (ActionResult, error) {
	if a.CallerKind == CallerKindAgent {
		return ActionResult{Decision: DecisionDeny, Reason: "审批凭证只能由宿主回放注入，agent 输入无权伪造"}, nil
	}
	if g == nil || g.Scope == nil {
		return ActionResult{Decision: DecisionDeny, Reason: "scope 校验器未装配（fail-closed）"}, nil
	}
	if g.Del == nil {
		return ActionResult{Decision: DecisionDeny, Reason: "删除审批存储未装配（fail-closed）"}, nil
	}

	// ── 第 1 段：当前执行许可（不消耗凭证）──────────────────────────────
	// 「已批准」只说明当时有人批过；当前是否仍被允许执行必须重跑本核自己的腿。
	if err := g.Scope(ctx, a); err != nil {
		return ActionResult{Decision: DecisionDeny, Reason: err.Error()}, nil
	}
	meta := ToolMeta{Name: a.ToolName, Effect: a.Effect}
	class, targets, err := ClassifyAction(meta, a.Input)
	if err != nil {
		return ActionResult{Decision: DecisionDeny, Reason: "action cannot be classified"}, nil
	}
	if class != ActionDelete {
		// 审批只对删除签发：带着删除凭证回放非删除动作 = 凭证挪作他用，一律 deny。
		return ActionResult{Decision: DecisionDeny, Reason: "回放动作不是删除（审批只对删除签发，拒绝放行）"}, nil
	}
	if len(targets) == 0 {
		targets = []string{a.ToolName} // 与建单面同一兜底，保证与台账 target_refs 同口径
	}

	// ── 第 2 段：审批有效性 + 原子核销（单条语句）──────────────────────
	// 全绑定（task/session/tool/目标/digest）+ 未过期 + scope_version 等于当前版本，
	// 全部由台账侧在同一条条件更新里判定；目标引用取本核上面产出的那一组。
	ok, err := g.Del.ConsumeApproval(ctx, a.ApprovalID, ApprovalBinding{
		TaskID:     a.TaskID,
		SessionID:  a.SessionID,
		ToolName:   a.ToolName,
		TargetRefs: targets,
		Digest:     InputDigest(a.Input),
		// AUTO-59：运行面身份三面取自**本次封套**（与建单腿同源；不从入参 JSON
		// 解析、不从台账反查、不兜底）。空值照实投影 ⇒ 台账谓词失配 ⇒ 拒核销。
		AgentKey:   a.AgentKey,
		IntentID:   a.IntentID,
		WorkingDir: a.WorkingDir,
	})
	if err != nil {
		return ActionResult{}, err
	}
	if !ok {
		return ActionResult{Decision: DecisionDeny, Reason: "审批凭证无效或不匹配（一次性凭证已核销或不存在）"}, nil
	}
	return ActionResult{Decision: DecisionAllow, Reason: "宿主回放：当前许可重跑通过 + 凭证核销通过，仍走完整安全管道"}, nil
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
