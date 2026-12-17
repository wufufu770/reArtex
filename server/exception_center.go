package server

// Exception Center（D-12-W2，0.15.151）——「人工只处理值得打扰的事」的处置面。
//
// 分工纪律（卡面）：
//   - 【只决定打扰，不重新发明权限】：本文件不做任何 Tier 判定——异常卡片上的
//     处理动作能不能自动执行，仍由 agent/tier_judge.go 的 Tier 语义约束
//     （ActionsFor 的 Tier 标注 + ExecuteAction 对 Tier3 一律拒绝自动执行）。
//     处置动作一律调用既有方法（人工暂停控制链 applyTaskControl / C-05 闸门
//     SetTaskStatusGuarded），不另起权限通道。
//   - 【确定性触发】：四个触发源全部是确定性信号，绝不由 LLM 自由立案——
//     ① goal_changed＝人工改目标（goals_api 的 NotifyGoalEdited 区，一行接线）；
//     ② env_failure＝D-09 健康探针连续失败（阈值去抖 + open 去重，探针抖动
//     不打扰人）；③ cannot_judge_safely＝D-11-W3 裁决器 escalate 结论
//     （EscalateSink 钩子，D-11-W4 接线时装配）；④ budget_exhausted＝
//     llm_usage 聚合近似（settings 键 task_budget_tokens，H-05 判定源落地
//     前的近似口径）。evidence_conflict（E-03/E-05）信号未就绪——降级不接，
//     只保留默认处置与动作表（卡面停止条件的降级路径）。
//   - 【超时自动恢复逐类确定】：open 超 30 分钟未处理 → 按 AutoRecoveryFor
//     七类处置表自动处置（AUTO-30：五类系统异常自动恢复继续跑、不再默认停
//     世界等人；delete_action 与 goal_unreachable 两个人工类永不自动处置——
//     delete_action 终态在 delete_approvals 专账，goal_unreachable 任务已暂停
//     等人工裁定），resolution 标 auto-recovery，走审计链，绝不静默消失；
//     pending_review（llm-proposal）永不自动处置——复核是 Supervisor
//     的权（D-01-W2），模型提议不能被自动采纳也不能被自动驳回成放行。
//   - 【自动路径绝不洗白终态】：自动恢复只会拒绝动作/记录标记（任务继续）
//     或按 C-05 闸门收尾结算（终态 timeout/partial 语义，绝不写 done——
//     靠自动裁决「达成」来落 done 就是洗白）；异常表保留为系统异常与自动
//     恢复记录，UI 不再把普通异常做成人工审批队列（AUTO-30 卡面明文）；
//     删除请求单独放 delete_approvals，不混淆异常与审批。
//
// 单例形态与 tier_guard 同款：进程级一个 Center（sync.Once 捕获首个装配好 PG
// 的 Server）。测试直接构造 ExceptionCenter 结构体注入依赖，不走单例。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const (
	// ExceptionCenterActor 是自动处置在审计链上的 resolved_by（可追溯到子系统）。
	ExceptionCenterActor = "exception-center"
	// DefaultExceptionTimeout 是异常超时未处理的默认窗口（卡面：30 分钟）。
	DefaultExceptionTimeout = 30 * time.Minute
	// DefaultProbeFailThreshold 是探针立案的去抖阈值：连续 N 轮失败才算
	// 「持续环境失败」。60s 探针周期 × 3 ≈ 3 分钟持续故障才打扰人。
	DefaultProbeFailThreshold = 3
	// DefaultExceptionSweepInterval 是 sweep 的内部水位（scheduler 5s tick 上
	// 的调用靠它节流；sweepExpiredLeases 同款形态）。
	DefaultExceptionSweepInterval = 60 * time.Second
	// TaskBudgetTokensSettingKey 是单任务 token 预算的 settings 键（近似口径：
	// llm_usage 的 input+output 聚合，不含 cache）。0/缺省 = 近似预算触发关闭
	// ——预算语义的判定源在 H-05/D-13 落地，本键只是近似闸门的阈值面。
	TaskBudgetTokensSettingKey = "task_budget_tokens"
)

// ============================================================================
// AutoRecovery Center（AUTO-30，0.17.33：D-12 改为 AutoRecovery Center）
//
// 旧 DefaultDisposition 五类映射（pause_task/reject_action/settle_task）已被
// 本表取代并移除：原「超时停世界等人」的默认处置升级为七类自动恢复——五类
// 系统异常自动处置继续跑，delete_action 人工类转 delete_approvals 专账，
// goal_unreachable 人工类（G3-a，0.18.59）只暂停不自动结算。
// 控制中心 API 的 default_disposition 字段同步改源（AutoRecoveryFor.Action）。
// ============================================================================

// AutoRecoveryPolicy 是七类异常的自动恢复处置表的一行（卡面表格逐行钉死）。
// 原五类异常不再默认需要人处理：自动处置 + 确定性结束态；人工类有两个——
// delete_action 处置在 delete_approvals 专账（用户确认/拒绝/超时），异常通道
// 只留记录，不混淆异常与审批（卡面明文）；goal_unreachable（G3-a，0.18.59）
// 任务已暂停等人工裁定，异常侧永不自动处置、不自动结算。
type AutoRecoveryPolicy struct {
	// Human 标记人工类（delete_action / goal_unreachable）：sweep 永不自动
	// 处置（delete_action 终态在专账；goal_unreachable 只暂停等人工裁定）。
	Human bool
	// Redirect 是人工类的处置载体（delete_action→"delete_approvals"；
	// goal_unreachable→"goal_unreachable"，控制中心渲染 human:<Redirect>，
	// 必须非空）；自动类为空。
	Redirect string
	// Action 是自动处置动作标识（resolution 与 API 的 default_disposition 载体）：
	//   blocked_marker / resolve_unresolved / settle_partial / replan_record /
	// deny_continue；人工类为空。
	Action string
	// EndState 是卡面列③「何时结束」的确定性结束态：
	//   blocked / unresolved / partial / replanned / continue / approval_terminal / awaiting_human
	// （awaiting_human = goal_unreachable：任务已暂停等人工裁定）。
	EndState string
	// Summary 是处置播报与 resolution 的确定性一句话。
	Summary string
}

// AutoRecoveryFor 返回一类异常的自动恢复处置策略（纯函数真值表）。第二返回值
// false = 白名单外（表缺行＝不自动处置——宁可多记录，也不执行未定义的动作）。
//
//	env_failure        → 有限重试（探针去抖阈值即重试上限的既有实现）后标记
//	                     blocked 并继续其他分支（不整任务暂停）；
//	evidence_conflict  → 自动重放验证/降级面未装配（W2 降级不接）——标记
//	                     unresolved，绝不伪造 confirmed；
//	budget_exhausted   → 冻结新工具调用 + 收尾结算 partial report（C-05 闸门
//	                     终态 timeout——终态不冒充 goal_met，既有语义）；
//	goal_changed       → 同 scope 内目标描述变化：planner 下轮按新目标自然
//	                     重规划（记录级）；scope 扩张由动作级判定面直接拒绝
//	                     （AUTO-29 越界直拒同源）——不创建人工「扩大 scope」
//	                     快捷按钮（卡面明文）；
//	cannot_judge_safely → 动作维持拒绝（守卫面已拒），任务继续其他分支；
//	                     无安全路径的 blocked/partial 标记随执行面落地（差异
//	                     登记，AUTO-43 Phase 验收）；
//	delete_action      → 人工类：建 DeleteApproval 挂起该次删除，用户确认
//	                     /拒绝/超时（专账 ExpireDeleteApprovals）——异常侧
//	                     永不自动处置；
//	goal_unreachable   → 人工类（G3-a，0.18.59）：某目标在当前条件下不可达，
//	                     任务已被暂停等人工裁定——异常侧永不自动处置、不自动
//	                     结算（否则「不可达」会被自动洗白成 resolved）。
func AutoRecoveryFor(kind string) (AutoRecoveryPolicy, bool) {
	switch kind {
	case db.ExceptionEnvFailure:
		return AutoRecoveryPolicy{Action: "blocked_marker", EndState: "blocked",
			Summary: "环境路径有限重试已到上限：标记 blocked，任务继续其他分支"}, true
	case db.ExceptionEvidenceConflict:
		return AutoRecoveryPolicy{Action: "resolve_unresolved", EndState: "unresolved",
			Summary: "证据冲突自动处置：标记 unresolved（验证重放/降级面未装配，记录级处置）——绝不伪造 confirmed"}, true
	case db.ExceptionBudgetExhausted:
		return AutoRecoveryPolicy{Action: "settle_partial", EndState: "partial",
			Summary: "预算耗尽：冻结新工具调用并收尾结算（partial report 语义，终态不冒充 goal_met）"}, true
	case db.ExceptionGoalChanged:
		return AutoRecoveryPolicy{Action: "replan_record", EndState: "replanned",
			Summary: "目标变更已记录：planner 按新目标自然重规划（同 scope 描述性变化）；scope 扩张由动作级判定面直接拒绝，不设人工放行快捷按钮"}, true
	case db.ExceptionCannotJudgeSafely:
		return AutoRecoveryPolicy{Action: "deny_continue", EndState: "continue",
			Summary: "无法安全判定的动作维持拒绝：任务继续其他分支（不再默认停世界等人）；无安全路径时标记 blocked/partial"}, true
	case db.ExceptionDeleteAction:
		return AutoRecoveryPolicy{Human: true, Redirect: "delete_approvals",
			EndState: "approval_terminal",
			Summary:  "删除动作转 DeleteApproval 专账一次性人工确认（确认/拒绝/超时）；异常通道只留记录，不混淆异常与审批"}, true
	case db.ExceptionGoalUnreachable:
		return AutoRecoveryPolicy{Human: true, Redirect: "goal_unreachable",
			EndState: "awaiting_human",
			Summary:  "目标在当前条件下不可达：任务已暂停等人工裁定，异常侧永不自动处置、不自动结算"}, true
	}
	return AutoRecoveryPolicy{}, false
}

// ExceptionAction 是一类异常卡片上的一个处理动作（D-12-W3 前端按钮的分层依据）。
type ExceptionAction struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Tier  int    `json:"tier"` // 1/2 可自动；3 必须人工（ExecuteAction 对 3 一律拒绝）
}

// ActionsFor 返回一类异常的确定性动作集（卡面①：按类给出动作菜单）。
// Tier 标注沿用 agent/approval_policy.go 的 Tier 语义：改 scope/放行越界/
// 加预算＝人工（3）；暂停/收尾/重新验证等确定性动作＝可自动（2）。
func ActionsFor(kind string) []ExceptionAction {
	switch kind {
	case db.ExceptionEnvFailure:
		return []ExceptionAction{
			{"switch_target", "换目标", 3},
			{"switch_model", "换模型", 2},
			{"pause_task", "暂停任务", 2},
		}
	case db.ExceptionEvidenceConflict:
		return []ExceptionAction{
			{"revalidate", "重新验证", 2},
			{"downgrade_to_fact", "降级为 fact", 2},
			{"manual_adjudicate", "人工裁决", 3},
		}
	case db.ExceptionBudgetExhausted:
		return []ExceptionAction{
			{"add_budget", "人工批加预算", 3},
			{"settle_task", "收尾结算", 2},
		}
	case db.ExceptionGoalChanged:
		return []ExceptionAction{
			{"accept_replan", "接受新目标重规划", 2},
			// abandon_goal 的 key 保持不变（control_center_api 与既有测试钉住），label 改为
			// 诚实描述实际行为：ExecuteAction 走 settleOnBudgetTimeout——只把任务落超时
			// 终态，不改任何 goal 的 state（G3-a，0.18.59）。
			{"abandon_goal", "收尾结算为超时（不改目标状态）", 2},
		}
	case db.ExceptionCannotJudgeSafely:
		return []ExceptionAction{
			{"reject_action", "拒绝本次动作", 2},
			{"one_time_grant", "一次性授权", 3},
		}
	case db.ExceptionGoalUnreachable:
		// 只放 ExecuteAction 当前已能执行的确定性子集：ExecuteAction 签名拿不到
		// exception id / payload，拿不到是哪个目标，所以不放需要 goal id 的动作；
		// 「解除不可达」走 REST（POST /api/tasks/{id}/goals/{gid}/unreachable）。
		return []ExceptionAction{
			{"settle_task", "收尾结算", 2},
		}
	}
	return nil
}

// ExceptionCenter 是异常登记的处置面（立案触发 + 超时默认处置）。
type ExceptionCenter struct {
	S  *Server // 处置执行面（人工暂停控制链 / C-05 闸门）；测试可 nil（只立案不处置）
	PG *db.DB

	Now func() time.Time

	// ExceptionTimeout 是 open 异常的超时窗口（默认 30 分钟，卡面可配）。
	ExceptionTimeout time.Duration
	// SweepInterval 是 sweep 水位（默认 60s）。
	SweepInterval time.Duration
	// ProbeFailThreshold 是探针立案去抖阈值（默认 3 轮连续失败）。
	ProbeFailThreshold int
	// BudgetTokens 覆写 settings 的预算阈值（测试注入；<=0 时读
	// task_budget_tokens settings，仍 <=0 则近似预算触发关闭）。
	BudgetTokens int64

	mu           sync.Mutex
	probeStreaks map[string]int // 探针连续失败轮数（内存态：重启清零，至多多等阈值轮，安全方向）
	lastSweep    time.Time
}

// NewExceptionCenter 装配一个带默认值的 Center（生产单例与测试共用入口）。
func NewExceptionCenter(s *Server) *ExceptionCenter {
	return &ExceptionCenter{
		S: s, PG: s.m.pg, Now: time.Now,
		ExceptionTimeout:   DefaultExceptionTimeout,
		SweepInterval:      DefaultExceptionSweepInterval,
		ProbeFailThreshold: DefaultProbeFailThreshold,
		probeStreaks:       map[string]int{},
	}
}

// 进程级单例（tier_guard 同款）：捕获首个装配好 PG 的 Server。
var (
	exceptionCenterOnce   sync.Once
	sharedExceptionCenter *ExceptionCenter
)

func (s *Server) exceptionCenter() *ExceptionCenter {
	if s == nil || s.m == nil || s.m.pg == nil {
		return nil
	}
	exceptionCenterOnce.Do(func() { sharedExceptionCenter = NewExceptionCenter(s) })
	return sharedExceptionCenter
}

func (c *ExceptionCenter) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ensureDefaults 把零值字段补成默认（直接构造结构体的测试路径用）。
func (c *ExceptionCenter) ensureDefaults() {
	if c.ExceptionTimeout <= 0 {
		c.ExceptionTimeout = DefaultExceptionTimeout
	}
	if c.SweepInterval <= 0 {
		c.SweepInterval = DefaultExceptionSweepInterval
	}
	if c.ProbeFailThreshold <= 0 {
		c.ProbeFailThreshold = DefaultProbeFailThreshold
	}
}

// ── 触发源①：goal_changed（人工改目标，goals_api 的 NotifyGoalEdited 区）────

// RaiseGoalChanged 对人工修改目标立案（best-effort：立案失败绝不阻断改目标
// 本身——目标编辑的权威动作已经在 goals_api 完成）。同任务已有 open 的
// goal_changed 时不重复立案（一张卡够人处理了；人处置后再次修改会立新卡）。
func (c *ExceptionCenter) RaiseGoalChanged(t *Task, oldText, newText string) {
	if c == nil || c.PG == nil || t == nil || t.ExpID <= 0 {
		return
	}
	if c.raiseSystem(t.ExpID, db.ExceptionGoalChanged, map[string]any{
		"old_goal": oldText, "new_goal": newText,
	}) {
		log.Printf("[exception] task %s 人工修改目标 → goal_changed 已立案（old→new 待人工确认接受重规划或放弃）", t.ID)
	}
}

// ── 触发源⑤：goal_unreachable（人工标目标不可达，G3-a，0.18.59）───────────────

// RaiseGoalUnreachable 把「某个目标在当前条件下不可达」变成可表达、可落库、
// 可见、且只暂停不自动结算的一等状态（G3-a，0.18.59）。三步（顺序固定）：
//
//	① 目标 blocked_reason 落库（SetGoalBlockedReason：不改 state、不碰
//	   completed_at；reason 非空才能立案）；
//	② 以 system 来源立案 goal_unreachable（payload 带 goal_id/reason，不放任何
//	   凭据；同任务同类 open 去重——第二个目标被标不可达时不重复堆卡，但其
//	   blocked_reason 仍落库、任务仍暂停）；
//	③ 走人工暂停同一条控制链把任务暂停（pauseViaControlChain）。
//
// 暂停失败（已暂停/已终态/删除中）按非致命处理并记日志：任务已处于暂停态时
// 「仅暂停不自动结算」的要求依然成立——绝不因暂停失败就改成结算（异常侧
// Human 类永不自动处置，由人裁定）。
func (c *ExceptionCenter) RaiseGoalUnreachable(t *Task, goalID int64, reason string) error {
	if c == nil || c.PG == nil {
		return fmt.Errorf("异常中心未装配")
	}
	if t == nil || t.Store == nil {
		return fmt.Errorf("任务未装配目标存储")
	}
	if goalID <= 0 {
		return fmt.Errorf("goal id 非法（%d）", goalID)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("不可达原因不能为空")
	}
	if err := t.Store.SetGoalBlockedReason(goalID, reason); err != nil {
		return err
	}
	if c.raiseSystem(t.ExpID, db.ExceptionGoalUnreachable, map[string]any{
		"goal_id": goalID, "reason": reason,
	}) {
		log.Printf("[exception] task %s 目标 #%d 标为不可达 → goal_unreachable 已立案（仅暂停等人工裁定，不自动结算）", t.ID, goalID)
	}
	if err := c.pauseViaControlChain(t); err != nil {
		// 非致命：已暂停/终态/删除中时暂停本就不必再执行——「仅暂停不结算」
		// 依然成立，绝不改成结算。
		log.Printf("[exception] task %s 目标 #%d 标不可达后暂停未执行（可能已暂停/终态）: %v", t.ID, goalID, err)
	}
	return nil
}

// ── 触发源②：env_failure（D-09 健康探针连续失败）───────────────────────────

// OnProbeResults 消费一轮探针结论：连续失败达阈值 ⇒ 对运行中任务立案
// env_failure。去抖（阈值）+ 去重（同任务同类 open 不重复）把探针抖动挡在
// 打扰人之外；立案失败（如 db 探针失败时库本身不可写）降级为日志——信号
// 不可靠不硬接（卡面停止条件的落地形态）。
func (c *ExceptionCenter) OnProbeResults(probes []healthProbeResult) {
	if c == nil || c.PG == nil || len(probes) == 0 {
		return
	}
	c.ensureDefaults()
	c.mu.Lock()
	var sustained []healthProbeResult
	for _, r := range probes {
		if r.OK {
			c.probeStreaks[r.Probe] = 0
			continue
		}
		c.probeStreaks[r.Probe]++
		if c.probeStreaks[r.Probe] >= c.ProbeFailThreshold {
			sustained = append(sustained, r)
		}
	}
	c.mu.Unlock()
	if len(sustained) == 0 {
		return
	}
	for _, r := range sustained {
		for _, t := range c.runningTasks() {
			if c.raiseSystem(t.ExpID, db.ExceptionEnvFailure, map[string]any{
				"probe": r.Probe, "detail": r.Detail,
				"consecutive_fails": c.probeStreaks[r.Probe],
			}) {
				log.Printf("[exception] task %s 探针 %s 连续 %d 轮失败 → env_failure 已立案", t.ID, r.Probe, c.ProbeFailThreshold)
			}
		}
	}
}

// ── 触发源③：cannot_judge_safely（D-11-W3 裁决器 escalate）─────────────────

// AttachAdjudicator 把 escalate 落点装到裁决器上（D-11-W4 接 TierGuard B 时
// 与 providerForProfile 同点装配；本卡先交付钩子本体并直接可测）。
func (c *ExceptionCenter) AttachAdjudicator(a *Adjudicator) {
	if c == nil || a == nil {
		return
	}
	a.EscalateSink = c.OnAdjudicatorEscalate
}

// OnAdjudicatorEscalate 对裁决器 escalate 结论立案 cannot_judge_safely：
// 升级必有落点，不静默消失（D-11-W4 的升级载体，exception id 即 escalation_id）。
// 任务解析不出（已删除等）降级为日志——裁决结论本身已在裁决器留痕。
func (c *ExceptionCenter) OnAdjudicatorEscalate(req AdjudicationRequest, v AdjudicationVerdict, rec AdjudicationAudit) {
	if c == nil || c.PG == nil {
		return
	}
	t, ok := c.S.m.Task(req.TaskID)
	if !ok || t == nil || t.ExpID <= 0 {
		log.Printf("[exception] 裁决 escalate 但任务 %q 不在册，降级为日志（tool=%s reason=%s）",
			req.TaskID, req.ToolKey, v.Reason)
		return
	}
	if c.raiseSystem(t.ExpID, db.ExceptionCannotJudgeSafely, map[string]any{
		"task_id": req.TaskID, "tool_key": req.ToolKey, "category": req.Category,
		"action_summary": req.ActionSummary, "destination": req.Destination,
		"risk_class": v.RiskClass, "reason": v.Reason,
	}) {
		log.Printf("[exception] task %s 裁决器 escalate → cannot_judge_safely 已立案（exception id 即 escalation_id）", t.ID)
	}
}

// ── 触发源④：budget_exhausted（llm_usage 聚合近似）─────────────────────────

// CheckBudgets 用 llm_usage 聚合近似口径扫运行中任务：超阈值立案（去重）。
// 阈值来源：BudgetTokens 覆写 > settings(task_budget_tokens) > 关闭。
func (c *ExceptionCenter) CheckBudgets() {
	if c == nil || c.PG == nil {
		return
	}
	limit := c.BudgetTokens
	if limit <= 0 {
		if v, ok, err := c.PG.GetSetting(TaskBudgetTokensSettingKey); err == nil && ok {
			if n, perr := strconv.ParseInt(v, 10, 64); perr == nil {
				limit = n
			}
		}
	}
	if limit <= 0 {
		return
	}
	for _, t := range c.runningTasks() {
		total, err := c.PG.TotalTokensForTask(t.ID)
		if err != nil {
			continue
		}
		if total < limit {
			continue
		}
		if c.raiseSystem(t.ExpID, db.ExceptionBudgetExhausted, map[string]any{
			"tokens": total, "limit": limit, "approx": true,
			"source": "llm_usage_aggregate",
		}) {
			log.Printf("[exception] task %s token 用量 %d ≥ 近似预算 %d → budget_exhausted 已立案", t.ID, total, limit)
		}
	}
}

// ── 超时默认处置（SweepTimeouts）────────────────────────────────────────────

// SweepTimeouts 由 scheduler.step 周期调（内部 60s 水位节流）：
// ① open 超 ExceptionTimeout 未处理的异常按 AutoRecoveryFor 七类表自动恢复
//
//	处置（AUTO-30：五类自动继续、人工类 delete_action / goal_unreachable 跳过
//	留记录），resolution 标
//	auto-recovery 并落审计；pending_review 永不自动处置（复核是 Supervisor
//	的权，D-01-W2）。
//
// ② 顺带跑近似预算触发（同一水位，省一轮任务枚举）。
func (c *ExceptionCenter) SweepTimeouts(ctx context.Context) error {
	if c == nil || c.PG == nil {
		return nil
	}
	c.ensureDefaults()
	c.mu.Lock()
	now := c.now()
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < c.SweepInterval {
		c.mu.Unlock()
		return nil
	}
	c.lastSweep = now
	c.mu.Unlock()

	c.disposeStale(ctx)
	c.CheckBudgets()
	return nil
}

// disposeStale 执行超时自动恢复处置（AUTO-30 口径）。逐条独立失败（错误只记
// 日志，不中断 sweep）：
//   - 五类系统异常 → 按 AutoRecoveryFor 自动处置（resolution 标 auto-recovery，
//     播报走活动流）——不再默认停世界等人；
//   - 人工类（Human:true：delete_action / goal_unreachable）→ 永不自动处置
//     （跳过）：delete_action 终态在 delete_approvals 专账（用户确认/拒绝/超时），
//     异常侧只留记录；goal_unreachable 任务已暂停等人工裁定，不被自动洗白成
//     resolved（G3-a，0.18.59）；
//   - 表缺行（白名单外）→ 跳过（宁可多记录，也不执行未定义的动作）。
func (c *ExceptionCenter) disposeStale(ctx context.Context) {
	for _, t := range c.runningTasks() {
		if ctx.Err() != nil {
			return
		}
		open, err := c.PG.OpenByTask(t.ExpID)
		if err != nil {
			log.Printf("[exception] task %s 读 open 异常失败: %v", t.ID, err)
			continue
		}
		for _, e := range open {
			if ctx.Err() != nil {
				return
			}
			if c.now().Sub(e.CreatedAt) < c.ExceptionTimeout {
				continue
			}
			pol, ok := AutoRecoveryFor(e.Kind)
			if !ok {
				// 表缺行＝不自动处置（宁可多记录，也不执行未定义的动作）。
				continue
			}
			if pol.Human {
				// 人工类（delete_action / goal_unreachable）：异常侧永不自动处置
				// ——删除的终态在专账（用户确认/拒绝/超时），不混淆异常与审批；
				// goal_unreachable 任务已暂停等人工裁定，不自动结算。
				continue
			}
			outcome := c.executeAutoRecovery(t, e.Kind, pol)
			resolution := fmt.Sprintf("auto-recovery:%s（%s 超 %s 未处理；%s）",
				pol.Action, e.Kind, c.ExceptionTimeout, outcome)
			if err := c.PG.ResolveException(e.ID, resolution, ExceptionCenterActor); err != nil {
				log.Printf("[exception] task %s 异常 #%d 自动恢复落账失败（下轮重试）: %v", t.ID, e.ID, err)
				continue
			}
			log.Printf("[exception] task %s 异常 #%d(%s) 自动恢复处置 %s（结束态 %s）：%s",
				t.ID, e.ID, e.Kind, pol.Action, pol.EndState, outcome)
		}
	}
}

// executeAutoRecovery 执行一个自动恢复处置，返回可回放的 outcome 文本。
// 预算类走既有收尾结算（C-05 闸门终态 timeout，绝不写 done）；其余类不再
// 停世界——动作维持拒绝 + 记录 + 活动流播报，任务继续其他分支。
func (c *ExceptionCenter) executeAutoRecovery(t *Task, kind string, pol AutoRecoveryPolicy) string {
	if pol.Action == "settle_partial" {
		return c.settleOnBudgetTimeout(t)
	}
	c.broadcastRecovery(t, kind, pol)
	switch pol.Action {
	case "blocked_marker":
		return "已标记 blocked（该环境路径），任务继续其他分支（未暂停）"
	case "resolve_unresolved":
		return "已标记 unresolved（验证重放/降级执行面未装配——记录级处置；绝不伪造 confirmed）"
	case "deny_continue":
		return "动作维持拒绝（守卫面已拒）；任务继续其他分支（未暂停）"
	case "replan_record":
		return "已记录目标变更（planner 下轮按新目标重规划；scope 扩张由动作级判定面直接拒绝）"
	default:
		return fmt.Sprintf("未定义的自动处置 %q 未执行（fail-closed 于「不动」）", pol.Action)
	}
}

// broadcastRecovery 把自动恢复播报到任务活动流（Web UI 可见——异常不再是
// 人工审批队列，但恢复过程必须可见可回放）。
func (c *ExceptionCenter) broadcastRecovery(t *Task, kind string, pol AutoRecoveryPolicy) {
	if c.S == nil || c.S.engine == nil {
		return
	}
	c.S.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("【自动恢复】%s：%s（结束态 %s）", kind, pol.Summary, pol.EndState)})
}

// pauseViaControlChain 走人工暂停同一条控制链（autoPauseTaskOnLLMQuota 同款）：
// 取消在飞运行 + paused 落库 + 取消主控会话轮次。恢复只能是人。
func (c *ExceptionCenter) pauseViaControlChain(t *Task) error {
	if c.S == nil || c.S.engine == nil || c.S.m == nil {
		return fmt.Errorf("处置执行面未装配")
	}
	_, err := c.S.applyTaskControlWithCause(t, "pause", agent.AbortPausedByOrchestrator)
	return err
}

// settleOnBudgetTimeout 是 budget_exhausted 的收尾结算（卡面④）：停领新意图 +
// 取消在飞 → SetTaskStatusGuarded("timeout")（C-05 闸门 CAS + rewriteDoneIfUnmet
// 保 done 门槛——自动路径只写 timeout，绝不写 done：靠自动裁决「达成」来落
// done 就是默认处置洗白）→ 残留意图统一 stopped → 播报。
func (c *ExceptionCenter) settleOnBudgetTimeout(t *Task) string {
	if c.S == nil || c.S.engine == nil || c.S.m == nil {
		return "收尾未执行（处置执行面未装配）"
	}
	e := c.S.engine
	why := fmt.Errorf("预算耗尽超时未处理，按默认处置收尾结算")
	e.Pause(t.ID, why) // 停领新意图 + 取消在飞运行
	if err := c.S.m.ApplyTaskPause(t.ID); err != nil {
		log.Printf("[exception] task %s 收尾前置暂停落库未执行（可能已暂停/终态）: %v", t.ID, err)
	}
	won, err := c.S.m.SetTaskStatusGuarded(t.ID, "timeout")
	if err != nil {
		return fmt.Sprintf("终态落库失败（%v），下轮重试", err)
	}
	if !won {
		return "终态已被其他路径先落（won=false，正常竞争），异常记录照落"
	}
	e.settleIntentsOnConclude(t, "预算耗尽自动收尾：残留非终态意图统一 stopped")
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: "【自动处置】预算耗尽超时未处理：任务已按 C-05 闸门收尾结算——终态记 timeout（不是 done）。加预算可重开后继续，目标是否达成由人工判定。"})
	return "已按 C-05 闸门收尾结算，终态 timeout"
}

// ExecuteAction 是异常卡片动作的单一执行入口（D-12-W3 前端按钮的落点）。
// Tier 语义（卡面②）：Tier3 动作一律拒绝自动执行（必须人工在卡片上二次确认
// ——Exception Center 不另起权限）；Tier1/2 的确定性子集（暂停/收尾/拒绝动作）
// 走既有方法可自动；其余 Tier1/2 动作的执行面在 W3/W4 装配，显式报「未装配」
// 不静默假装成功。
func (c *ExceptionCenter) ExecuteAction(t *Task, kind, actionKey string) error {
	if c == nil || c.PG == nil || t == nil {
		return fmt.Errorf("异常中心未装配")
	}
	for _, a := range ActionsFor(kind) {
		if a.Key != actionKey {
			continue
		}
		if a.Tier >= 3 {
			return fmt.Errorf("动作 %q 是 Tier%d 处理动作，必须人工在异常卡片上二次确认（Exception Center 不自动执行 Tier3）", actionKey, a.Tier)
		}
		switch actionKey {
		case "pause_task", "reject_action":
			if err := c.pauseViaControlChain(t); err != nil {
				return fmt.Errorf("暂停未执行（已暂停/终态/删除中）: %w", err)
			}
			return nil
		case "settle_task", "abandon_goal":
			if out := c.settleOnBudgetTimeout(t); !c.settleOK(out) {
				return fmt.Errorf("收尾未完成: %s", out)
			}
			return nil
		default:
			return fmt.Errorf("动作 %q 的自动执行面未装配（D-12-W3/W4 落地）——请先人工处理", actionKey)
		}
	}
	return fmt.Errorf("动作 %q 不在 %s 的动作集内（拒绝执行白名单外动作）", actionKey, kind)
}

func (c *ExceptionCenter) settleOK(outcome string) bool {
	return outcome == "已按 C-05 闸门收尾结算，终态 timeout"
}

// ── 共用件 ──────────────────────────────────────────────────────────────────

// raiseSystem 以 system 来源立案。返回是否真的立了案（去重/失败都返回 false，
// 调用方据此决定是否打日志）。立案失败只记日志不返回错误——触发源都是旁路
// 观测面，立案通道故障不能反噬主流程。
func (c *ExceptionCenter) raiseSystem(taskID int64, kind string, payload map[string]any) bool {
	if c == nil || c.PG == nil || taskID <= 0 {
		return false
	}
	// 同任务同类 open 去重：同一件事不重复打扰人。
	open, err := c.PG.OpenByTask(taskID)
	if err != nil {
		log.Printf("[exception] task %d 去重检查失败（放弃本轮立案）: %v", taskID, err)
		return false
	}
	for _, e := range open {
		if e.Kind == kind {
			return false
		}
	}
	raw, _ := json.Marshal(payload)
	id, err := c.PG.RaiseException(taskID, kind, raw, "system")
	if err != nil {
		// 降级为日志（如 db 探针失败时库不可写）：信号源故障不硬接。
		log.Printf("[exception] task %d 立案 %s 失败，降级为日志: %v", taskID, kind, err)
		return false
	}
	_ = id
	return true
}

// runningTasks 运行中（非终态、非暂停、非排队）的任务快照——异常只打扰
// 「正在跑」的任务；暂停/排队的任务没有需要人盯着的环境。
func (c *ExceptionCenter) runningTasks() []*Task {
	if c == nil || c.S == nil || c.S.m == nil {
		return nil
	}
	c.S.m.mu.RLock()
	defer c.S.m.mu.RUnlock()
	out := make([]*Task, 0, len(c.S.m.tasks))
	for _, t := range c.S.m.tasks {
		if t == nil {
			continue
		}
		st := t.lifecycleSnapshot()
		if db.IsTerminal(st.Status) || st.Paused || st.Queued {
			continue
		}
		out = append(out, t)
	}
	return out
}
