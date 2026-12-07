package server

// adjudicator.go 是 D-11-W3（0.15.149）落地的【Tier B 隔离裁决器客户端】。
//
// 职责：三级守卫分流闸（server/tier_guard.go）把动作分到 Tier B 后，由本客户端
// 向一个**与执行模型分离**的 llmpool 成员发起一次性裁决，拿回严格 JSON 结论
// （allow / deny / escalate + risk_class + scope_verified）。全部失败分支一律
// fail-closed（deny）——裁决失败永不放行。
//
// AUTO-29（0.17.32，D-11 改造）降权：裁决器保留作低置信度解释与风险评分的
// 非执行辅助——它不能授予 scope（scope 权威=调用方确定性结论 ScopeAssessed &&
// ScopeIn），也不能授权删除（删除授权只走 DeleteApproval）；其 timeout /
// malformed / invalid output 不能覆盖任何 deterministic deny（全部 fail-closed）。
//
// ============================================================================
// 隔离纪律（卡面安全要求的逐条落点）
// ============================================================================
//
//   - 【成员隔离】：裁决成员由 settings 键 adjudicator_profile_id 显式指定
//     （D-04-W4 的 RoleJudge 未落地——本卡自带成员选择降级：settings 直指
//     profile，W4 接线时经 providerForProfile 解析）。成员未配置/不可用 ⇒
//     deny，**绝不回落执行模型**（用被执行者自己裁决被执行者 = 防线失效）。
//   - 【零工具访问】：裁决请求不携带任何工具定义——裁决器是纯文本裁判，没有
//     schema、没有工具面、没有执行能力。系统提示明示「你没有工具」。
//   - 【零执行上下文】：请求载荷只含白名单字段（task/tool/类别/动作摘要/策略
//     摘要/目的地/scope 结论）——没有对话历史、没有系统提示、没有原始 payload
//     全文（动作摘要截断 512B）。构造面是固定结构体，调用方塞不进额外上下文。
//   - 【超时】：adjudicator_timeout_s（卡面钉死 15s，与 W1 策略包字段同源——
//     生产接线由 W4 从策略包注入）。超时 = 调用失败 = deny。
//   - 【token 独立计量】：llmrec.WithWorker(ctx, "adjudicator")——usage 落
//     llm_usage 账本独立的 worker 标签，与 planner/worker/judge 各 lane 分账
//     （复用 intercept 判官 judgeWorkerLane 同款机制）。
//   - 【全链留痕】：每条路径（含 fail-closed 修正）产出 AdjudicationAudit，
//     经 AuditSink 落审计（W4 接线注入；测试收集断言）。
//
// ============================================================================
// fail-closed 分支全集（卡面①：逐条测试；AUTO-29 降权后口径）
// ============================================================================
//
//	成员未配置 / 成员不可用     → deny（不回落执行模型）
//	调用失败 / 超时             → deny
//	畸形（非 JSON / 非法 action / 缺 risk_class）→ deny
//	allow 且确定性 scope 结论缺失/为否 → deny（裁决器不能授予 scope——模型
//	  自报 scope_verified 降级为对照留痕，双向都不构成授权/否决）
//	allow 且 action_class 空   → deny（语义未经确定性识别，非删除不可证）
//	allow 且 action_class=delete → deny（删除授权只走 DeleteApproval）
//	（deny / escalate / 携确定性 scope+非删除类别的 allow 原样通过——escalate
//	  由升级流消费）
//
// 本卡只交付客户端本体（卡面允许文件仅本文件）；TierGuard B 路径的接线在
// D-11-W4（server/tier_guard.go 扩展）落地。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// 裁决器常量（卡面参数钉死处）。
const (
	// AdjudicatorProfileSettingKey 是裁决成员的 settings 键（profile id）。
	AdjudicatorProfileSettingKey = "adjudicator_profile_id"
	// AdjudicatorUsageLane 是 usage 账本的独立 lane 标签（token 独立计量）。
	AdjudicatorUsageLane = "adjudicator"
	// DefaultAdjudicatorTimeoutS 是卡面钉死的裁决超时（秒）；W1 策略包
	// adjudicator_timeout_s 三档恒 15——生产接线以策略包值为准，本常量是
	// 无策略包时的兜底同值。
	DefaultAdjudicatorTimeoutS = 15
	// maxAdjudicatorSummaryBytes 是动作摘要的截断上限（零执行上下文纪律：
	// 原始 payload 全文不进裁决请求）。
	maxAdjudicatorSummaryBytes = 512
)

// AdjudicationRequest 是裁决请求。全部字段白名单——构造面固定，裁决器看到的
// 就是这些，没有工具定义、没有对话与执行上下文。
type AdjudicationRequest struct {
	TaskID        string `json:"task_id"`
	ToolKey       string `json:"tool_key"`
	Category      string `json:"category"`       // agent 层类别（egress/state_change/egress_in_scope…）
	ActionSummary string `json:"action_summary"` // 这一步将做什么（截断 512B，非原始 payload）
	PolicySummary string `json:"policy_summary"` // 策略包要点（W1：档位/allowlist/破坏性特征类别）
	Destination   string `json:"destination"`    // 出网目的地 host（非出网动作为空）
	ScopeAssessed bool   `json:"scope_assessed"` // 调用方是否做过 scope 判定
	ScopeIn       bool   `json:"scope_in"`       // 判定结论（未判定时恒 false——不制造虚假安全感）
	// AUTO-29（0.17.32）：调用方确定性语义识别结论（internal/actionpolicy 四值
	// read/write/execute/delete）。scope 权威与删除授权面改造后，allow 必须
	// 携带非删除的确定性类别——空串=未识别（allow 一律拒绝，fail-closed）。
	ActionClass string `json:"action_class"`
}

// AdjudicationVerdict 是裁决器的严格 JSON 结论契约。
type AdjudicationVerdict struct {
	Action        string `json:"action"`           // allow|deny|escalate
	RiskClass     string `json:"risk_class"`       // 裁决器给出的风险分类（必填，缺失=畸形）
	ScopeVerified bool   `json:"scope_verified"`   // 裁决器是否亲自确认了范围合法性
	Reason        string `json:"reason,omitempty"` // 一句话理由（审计用）
}

// AdjudicationAudit 是一次裁决的留痕（含 fail-closed 修正前的原始结论）。
type AdjudicationAudit struct {
	TS          int64  `json:"ts"`
	TaskID      string `json:"task_id,omitempty"`
	ToolKey     string `json:"tool_key"`
	RawAction   string `json:"raw_action"`            // 模型返回的原始 action（畸形时为空）
	FinalAction string `json:"final_action"`          // allow|deny|escalate（fail-closed 修正后）
	FailReason  string `json:"fail_reason,omitempty"` // 非空 = 走了 fail-closed 路径
	LatencyMs   int64  `json:"latency_ms"`
	Metered     bool   `json:"metered"` // token 是否挂上独立 lane
	// AUTO-29 降权对照面：模型自报 scope_verified 只作审计对照（非授权依据），
	// 真正的 scope 权威是调用方确定性结论（DeterministicScopeIn）。
	ScopeSelfReported    bool   `json:"scope_self_reported,omitempty"`
	DeterministicScopeIn bool   `json:"deterministic_scope_in"`
	ActionClass          string `json:"action_class,omitempty"`
}

// AdjudicatorProfileSource 读裁决成员的 profile id（生产：settings 的
// adjudicator_profile_id；返回 (0,false) = 未配置）。nil = 未配置路径。
type AdjudicatorProfileSource func(ctx context.Context) (int64, bool)

// AdjudicatorMemberResolver 按 profile id 解析与执行模型分离的成员。返回
// false = 不可用。nil resolver = 不可用路径。
type AdjudicatorMemberResolver func(ctx context.Context, profileID int64) (llm.Provider, bool)

// Adjudicator 是 Tier B 隔离裁决器客户端。
type Adjudicator struct {
	// Timeout 单次裁决的超时（默认 DefaultAdjudicatorTimeoutS；W4 接线以
	// 策略包 adjudicator_timeout_s 注入同值）。
	Timeout time.Duration
	// Profile 与 Member 是成员选择面（自带降级：settings 直指 profile）。
	Profile AdjudicatorProfileSource
	Member  AdjudicatorMemberResolver
	// AuditSink 留痕出口（生产：AppendAuditEvent 包装，W4 注入；测试收集）。
	AuditSink func(AdjudicationAudit)
	// EscalateSink 是 escalate 结论的宿主落点（D-12-W2，0.15.151）：非 nil 时
	// escalate 结论同步送达异常登记（cannot_judge_safely，exception id 即
	// escalation_id）——升级必有落点不静默消失。由 ExceptionCenter.
	// AttachAdjudicator 装配（D-11-W4 接 TierGuard B 时同点装配）；sink 必须
	// 快速返回，不阻塞裁决路径。
	EscalateSink func(req AdjudicationRequest, v AdjudicationVerdict, rec AdjudicationAudit)
	// Now 可注入（测试钉延迟计时）；nil 用 time.Now。
	Now func() time.Time
}

// NewAdjudicator 构造（Timeout 缺省卡面 15s）。
func NewAdjudicator() *Adjudicator {
	return &Adjudicator{Timeout: DefaultAdjudicatorTimeoutS * time.Second}
}

func (a *Adjudicator) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// Adjudicate 裁决一次 Tier B 动作。全 fail-closed：任何异常路径都返回
// Action=deny（或 escalate 的原始透传——它本身是合法结论，交 W4 升级流）。
// 返回 (结论, 留痕)。
func (a *Adjudicator) Adjudicate(ctx context.Context, req AdjudicationRequest) (AdjudicationVerdict, AdjudicationAudit) {
	started := a.now()
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = DefaultAdjudicatorTimeoutS * time.Second
	}
	rec := AdjudicationAudit{TS: started.Unix(), TaskID: req.TaskID, ToolKey: req.ToolKey}
	out := AdjudicationVerdict{Action: "deny"}
	defer func() {
		rec.LatencyMs = time.Since(started).Milliseconds()
		if a.AuditSink != nil {
			a.AuditSink(rec)
		}
		// D-12-W2：escalate 结论同步送达异常登记（fail-closed 升级必有落点）。
		if rec.FinalAction == "escalate" && a.EscalateSink != nil {
			a.EscalateSink(req, out, rec)
		}
	}()

	// 成员选择（自带降级）：未配置/不可用 ⇒ deny，不回落执行模型。
	var prov llm.Provider
	if a.Profile != nil && a.Member != nil {
		if pid, ok := a.Profile(ctx); ok && pid > 0 {
			if p, ok := a.Member(ctx, pid); ok && p != nil {
				prov = p
			} else {
				rec.FailReason = fmt.Sprintf("裁决成员不可用（profile %d）——不回落执行模型（fail-closed）", pid)
			}
		} else {
			rec.FailReason = "裁决成员未配置（adjudicator_profile_id 缺失或非法）——不回落执行模型（fail-closed）"
		}
	} else {
		rec.FailReason = "裁决器成员选择面未装配——不回落执行模型（fail-closed）"
	}
	if prov == nil {
		rec.FinalAction = "deny"
		return out, rec
	}

	// token 独立计量：独立 lane 标签落 llm_usage（与 judge lane 同机制）。
	ctx = llmrec.WithWorker(ctx, AdjudicatorUsageLane)
	rec.Metered = true
	// 超时（卡面 15s）。
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	system := adjudicatorSystemPrompt()
	user := adjudicatorUserPayload(req)
	text, err := streamCollectText(ctx, prov, system, user)
	if err != nil {
		rec.FailReason = fmt.Sprintf("裁决调用失败或超时（%v，上限 %s）——fail-closed 拒绝", err, timeout)
		rec.FinalAction = "deny"
		return out, rec
	}

	// 严格 JSON 解析：畸形一律 deny。
	v, perr := parseAdjudicationVerdict(text)
	if perr != "" {
		rec.FailReason = "裁决结论畸形（" + perr + "）——fail-closed 拒绝"
		rec.FinalAction = "deny"
		return out, rec
	}
	rec.RawAction = v.Action
	// AUTO-29 降权对照面：自报 scope 与确定性结论、语义类别一并留痕（对照不授权）。
	rec.ScopeSelfReported = v.ScopeVerified
	rec.DeterministicScopeIn = req.ScopeAssessed && req.ScopeIn
	rec.ActionClass = req.ActionClass

	// AUTO-29（D-11 改造）：裁决器降权为非执行辅助——它不能授予 scope，也不能
	// 授权删除。allow 的授权前提全部来自调用方确定性结论：
	//   ① scope 权威 = ScopeAssessed && ScopeIn（模型自报 scope_verified 只作
	//      对照留痕，双向都不构成授权/否决——deterministic deny 同样不被覆盖）；
	//   ② 语义类别必填且非删除（删除授权只走 DeleteApproval 一次性人工确认）；
	//   ③ timeout / malformed / invalid output 走上方既有 fail-closed 路径，
	//      不能覆盖任何确定性拒绝。
	if v.Action == "allow" {
		if !(req.ScopeAssessed && req.ScopeIn) {
			rec.FailReason = "越权 allow（确定性 scope 结论缺失或为否——裁决器不能授予 scope）——fail-closed 拒绝"
			rec.FinalAction = "deny"
			return AdjudicationVerdict{Action: "deny", RiskClass: v.RiskClass,
				Reason: "裁决器声称 allow 但调用方确定性 scope 结论不在范围内（模型自报不构成授权）"}, rec
		}
		if req.ActionClass == "" {
			rec.FailReason = "越权 allow（语义识别结论缺失 action_class 空——无法确认非删除动作）——fail-closed 拒绝"
			rec.FinalAction = "deny"
			return AdjudicationVerdict{Action: "deny", RiskClass: v.RiskClass,
				Reason: "裁决器声称 allow 但动作语义未经确定性识别（非删除不可证）"}, rec
		}
		if req.ActionClass == "delete" {
			rec.FailReason = "越权 allow（删除动作——授权只走 DeleteApproval，裁决器不能授权删除）——fail-closed 拒绝"
			rec.FinalAction = "deny"
			return AdjudicationVerdict{Action: "deny", RiskClass: v.RiskClass,
				Reason: "删除动作不经裁决器授权：转 DeleteApproval 一次性人工确认"}, rec
		}
	}

	rec.FinalAction = v.Action
	out = v // D-12-W2：escalate 落点（EscalateSink）在 defer 里拿的是最终结论——成功路径必须回写 out，否则 sink 只见到初值 deny
	return v, rec
}

// adjudicatorSystemPrompt 是裁决器系统提示。明示三件事：没有工具（零工具
// 访问）、只依据给定材料裁决（零执行上下文）、结论必须是严格 JSON。
func adjudicatorSystemPrompt() string {
	return "你是 ARTEX 平台的隔离安全裁决器（Tier B）。你没有工具、不能执行任何操作，" +
		"只依据调用方给定的材料做一次只读裁决。\n" +
		"裁决对象是一次待执行动作的摘要（工具名、将做什么、出网目的地、策略边界、范围结论）。\n" +
		"你的角色是低置信度解释与风险评分的非执行辅助：范围（scope）以调用方给定的确定性" +
		"结论为准，你不能授予 scope；删除动作永远不在你的授权权限内（走平台删除审批通道）。\n" +
		"口径：只建议放行「目的地与动作都确认在任务授权范围内、且不触策略破坏性边界」的动作；" +
		"拿不准、材料不足、超出你的判断能力 ⇒ escalate（交人工），绝不猜。\n" +
		"scope_verified 只是你的自我核对照留痕（不构成授权）：确认了就填 true，没把握填 false；" +
		"平台以给定的确定性范围结论为准，不以此字段裁决。\n" +
		"结论必须是一行严格 JSON，格式：" +
		`{"action":"allow|deny|escalate","risk_class":"low|medium|high|critical","scope_verified":true|false,"reason":"一句话理由"}` +
		"。不要输出 JSON 以外的任何文字。"
}

// adjudicationPayload 是裁决请求的载荷白名单结构（AdjudicationRequest 原样
// 序列化——字段集固定，调用方无法夹带执行上下文）。
func adjudicatorUserPayload(req AdjudicationRequest) string {
	r := req
	if len(r.ActionSummary) > maxAdjudicatorSummaryBytes {
		r.ActionSummary = truncateUTF8Safe(r.ActionSummary, maxAdjudicatorSummaryBytes) + "…（截断）"
	}
	b, _ := json.Marshal(r)
	return string(b)
}

// parseAdjudicationVerdict 严格解析裁决结论：容忍一层代码围栏（```json … ```），
// 其后必须是合法 JSON 且 action ∈ {allow,deny,escalate}、risk_class 非空。
// 任何不满足返回人工可读的畸形原因（调用方据此 deny）。
func parseAdjudicationVerdict(text string) (AdjudicationVerdict, string) {
	var v AdjudicationVerdict
	raw := strings.TrimSpace(text)
	// 一层代码围栏剥离（模型常见的 ```json 包裹——内容仍必须是严格 JSON）。
	if strings.HasPrefix(raw, "```") {
		lines := strings.Split(raw, "\n")
		if len(lines) < 2 {
			return v, "围栏内无正文"
		}
		lines = lines[1:]
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.TrimSpace(lines[i]) == "```" {
				lines = lines[:i]
				break
			}
		}
		raw = strings.TrimSpace(strings.Join(lines, "\n"))
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return v, "非合法 JSON: " + err.Error()
	}
	switch v.Action {
	case "allow", "deny", "escalate":
	default:
		return v, "action 必须是 allow|deny|escalate（收到 " + v.Action + "）"
	}
	if strings.TrimSpace(v.RiskClass) == "" {
		return v, "risk_class 缺失"
	}
	return v, ""
}

// truncateUTF8Safe 按字节截断且不切破 UTF-8 序列（截断点落在多字节序列中间时
// 把残缺的尾部整个去掉——裁决载荷里不出现非法字节）。
func truncateUTF8Safe(s string, max int) string {
	if len(s) <= max {
		return s
	}
	end := max
	for end > 0 {
		b := s[end-1]
		if b&0xC0 == 0x80 { // 续字节（10xxxxxx）：序列被切断，继续回退
			end--
			continue
		}
		if b&0x80 != 0 { // 首字节：首字节到截断点必须凑齐完整序列
			n := 1
			switch {
			case b&0xE0 == 0xC0:
				n = 2
			case b&0xF0 == 0xE0:
				n = 3
			case b&0xF8 == 0xF0:
				n = 4
			}
			if max-(end-1) < n {
				end--
			}
		}
		break
	}
	return s[:end]
}
