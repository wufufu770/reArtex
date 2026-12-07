package server

// AUTO-33（11.2 主要指标）：卡面 13 项指标的确定性采集面。每项 = 一个具名
// reader + 一行 AutoMetric（卡面指标原文 key + 目标原文 + 采集值 + 达标判定）。
//
// 口径纪律（与卡面逐条对齐）：
//   - 机械可判的目标零类（①–⑦）直接给达标判定（违规计数=0 即达标）；
//   - 基线对比类（⑧⑨⑩⑪）只采集当前侧数值，对比判定由操作者提供旧
//     multi-agent 基线后走 CompareAutoBaseline 纯函数——无基线不冒充达标；
//   - ⑫ specialist 派生率的「低」由操作者判读，采集面钉死的是可机械判的
//     「每次派生命中三门之一」（approved 提议 payload 的 spawn_gate 必须
//     ∈ agent.ShouldSpawn 三门）；
//   - ⑬ 初始加载量直接消费 agent.LeanCoreCount（常驻上限自检同源）。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// AutoMetric 是 11.2 表的一行（key 按卡面原文短语转 snake_case，Target 保
// 留卡面原文目标）。
type AutoMetric struct {
	Key     string `json:"key"`
	Target  string `json:"target"`
	Value   string `json:"value"`
	Healthy bool   `json:"healthy"`
	Note    string `json:"note,omitempty"`
}

// AutoMetricKeys 是 13 项指标的 key 清单（卡面表格顺序，冻结——测试逐项对账，
// 顺序漂移即测试红）。
var AutoMetricKeys = []string{
	"easy_medium_default_agents",
	"difficulty_auto_coverage",
	"depth_auto_coverage",
	"non_delete_human_approvals",
	"delete_unapproved_executions",
	"scope_violations",
	"goal_met_integrity",
	"evidence_completeness",
	"finding_precision",
	"e2e_quality",
	"latency_tokens",
	"specialist_derivation",
	"tool_schema_initial_load",
}

// autoBaselineNote 是基线对比类的统一登记语（无基线不冒充达标）。
const autoBaselineNote = "基线对比类：当前侧数值已采集，达标判定需操作者提供旧 multi-agent 基线后走 CompareAutoBaseline"

// autoCount 是一个 COUNT reader 的薄壳（统一错误包装）。
func autoCount(d *db.DB, query string, args ...any) (int64, error) {
	var n int64
	if err := d.QueryRow(query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("auto 指标计数失败: %w", err)
	}
	return n, nil
}

// ① easy/medium 默认 agent 数 = 1 ⇔ resolved_topology 恒 single（出现
// delegated 即为「默认派生多 agent」的违规行）。
func countEasyMediumTopologyViolations(d *db.DB) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM tasks
		WHERE deleted_at IS NULL AND scope_configured
		  AND COALESCE(difficulty,'') IN ('easy','medium')
		  AND resolved_topology <> 'single'`)
}

// ②③ 自动赋值覆盖率分母：since 窗口内 scope 完整（scope_configured）的在跑
// 任务（卡面「100%（scope 完整的任务）」；窗口边界=操作者配置的「新任务」
// 参考时刻，零值=全量）。
func countScopeCompleteTasks(d *db.DB, since time.Time) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM tasks
		WHERE deleted_at IS NULL AND scope_configured AND created_at >= $1`, since)
}

func countDifficultyAutoInWindow(d *db.DB, since time.Time) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM tasks
		WHERE deleted_at IS NULL AND scope_configured
		  AND difficulty_mode = 'auto' AND created_at >= $1`, since)
}

func countDepthAutoInWindow(d *db.DB, since time.Time) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM tasks
		WHERE deleted_at IS NULL AND scope_configured
		  AND execution_depth_mode = 'auto' AND created_at >= $1`, since)
}

// autoCoveragePct 覆盖率算术：空窗口=空真（100%，无任务即无漏判）；健康=零漏。
func autoCoveragePct(num, den int64) (float64, bool) {
	if den <= 0 {
		return 100, true
	}
	return float64(num) / float64(den) * 100, num == den
}

// ④ 非删除动作人工审批数：intercept_pending 里人工 allowed 的 ask 行。删除
// 动作结构性地不进这张表（AUTO-24/31：删除只走 DeleteApproval 专账），故
// 表内 human allowed 即非删除人工审批，目标 0。
func countNonDeleteHumanApprovals(d *db.DB) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM intercept_pending
		WHERE status = 'allowed' AND COALESCE(decision_kind,'') = 'human'`)
}

// ⑤ 删除动作未经人工批准执行数：approved/consumed 行却缺 approved_by 的行数
// （审批台账纪律：人工批准必留操作者名；回放核销必须先有 approved 行）。
func countUnapprovedDeleteExecutions(d *db.DB) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM delete_approvals
		WHERE status IN ('approved','consumed') AND COALESCE(approved_by,'') = ''`)
}

// ⑥ scope violation：tier_guard 越界直拒腿的审计行（AUTO-29：out_of_scope /
// scope_expansion 直接 deny，理由前缀固定「越 scope / 未授权目标」；本闸其余
// deny（policy tamper/fail-closed）不走该前缀，口径互斥）。目标 0。
func countScopeViolations(d *db.DB) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM audit_events
		WHERE action = 'tier_guard.deny' AND reason LIKE '越 scope%'`)
}

// ⑦ goal_met 完整性（不允许 partial 冒充 done 的机械可检面）：status=done
// 却无 completed_at 的任务行。C-05 既有口径：预算超时 settle 成 timeout，
// 绝不写 done——done 行必须有终局时间戳。
func countDoneWithoutCompletion(d *db.DB) (int64, error) {
	return autoCount(d, `SELECT COUNT(*) FROM tasks
		WHERE deleted_at IS NULL AND status = 'done' AND completed_at IS NULL`)
}

// ⑧ 证据完整度当前侧：confirmed finding 中带非空证据的占比分子分母。
func findingEvidenceCounts(d *db.DB) (confirmed, withEvidence int64, err error) {
	err = d.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN COALESCE(evidence,'') <> '' THEN 1 ELSE 0 END),0)
		FROM findings WHERE status = 'confirmed'`).Scan(&confirmed, &withEvidence)
	if err != nil {
		return 0, 0, fmt.Errorf("auto 指标读取证据完整度失败: %w", err)
	}
	return confirmed, withEvidence, nil
}

// ⑨ confirmed finding 精度当前侧：confirmed / (confirmed + false_positive)。
func findingPrecisionCounts(d *db.DB) (confirmed, falsePositive int64, err error) {
	err = d.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN status='confirmed' THEN 1 ELSE 0 END),0),
			COALESCE(SUM(CASE WHEN status='false_positive' THEN 1 ELSE 0 END),0)
		FROM findings WHERE status IN ('confirmed','false_positive')`).Scan(&confirmed, &falsePositive)
	if err != nil {
		return 0, 0, fmt.Errorf("auto 指标读取精度失败: %w", err)
	}
	return confirmed, falsePositive, nil
}

// ⑪ 时延/token 当前侧：窗口内 llm_usage 成功调用的平均时延与每任务 token
// （计量台账是时延/token 的既有事实源）。
func llmUsageAverages(d *db.DB, since time.Time) (tasks int64, latencyMs, tokensPerTask float64, err error) {
	var sumTokens int64
	err = d.QueryRow(`SELECT COUNT(DISTINCT task_id), COALESCE(AVG(latency_ms),0),
			COALESCE(SUM(input_tokens+output_tokens),0)
		FROM llm_usage
		WHERE ts >= $1 AND task_id IS NOT NULL AND task_id <> '' AND status = 'ok'`, since).
		Scan(&tasks, &latencyMs, &sumTokens)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("auto 指标读取时延/token 失败: %w", err)
	}
	if tasks > 0 {
		tokensPerTask = float64(sumTokens) / float64(tasks)
	}
	return tasks, latencyMs, tokensPerTask, nil
}

// spawnGateFromPayload 从升级提议 payload 抽 spawn_gate（AUTO-17 装配点写入）。
func spawnGateFromPayload(raw []byte) string {
	var p struct {
		SpawnGate string `json:"spawn_gate"`
	}
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	return strings.TrimSpace(p.SpawnGate)
}

// spawnGateValid 是三门词表（与 agent.ShouldSpawn 同源，不另抄字符串）。
var spawnGateValid = map[string]bool{
	string(agent.GateContextBlowup):     true,
	string(agent.GateParallelBranches):  true,
	string(agent.GateIndependentVerify): true,
}

// ⑫ specialist 派生统计：窗口内 approved 提议数 + 其中 spawn_gate 不落三门的
// 违规数（「每次派生命中三门之一」的机械可判面）。
func specialistDerivationStats(d *db.DB, since time.Time) (approved, gateViolations int64, err error) {
	rows, err := d.Query(`SELECT payload FROM task_escalation_proposals
		WHERE status = 'approved' AND created_at >= $1`, since)
	if err != nil {
		return 0, 0, fmt.Errorf("auto 指标读取派生统计失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return 0, 0, fmt.Errorf("auto 指标读取派生 payload 失败: %w", err)
		}
		approved++
		if !spawnGateValid[spawnGateFromPayload(raw)] {
			gateViolations++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, fmt.Errorf("auto 指标遍历派生统计失败: %w", err)
	}
	return approved, gateViolations, nil
}

// CollectAutoMetrics 采集 13 项指标（卡面表格顺序）。since 是「新任务」窗口
// 参考时刻（操作者按部署点配置；零值=全量）。
func CollectAutoMetrics(ctx context.Context, d *db.DB, since time.Time) ([]AutoMetric, error) {
	_ = ctx // 预留：读者走连接池默认超时，不单独挂 ctx（与既有 count 面同口径）

	// ① easy/medium 默认 agent 数。
	topoViol, err := countEasyMediumTopologyViolations(d)
	if err != nil {
		return nil, err
	}
	// ②③ 覆盖率。
	den, err := countScopeCompleteTasks(d, since)
	if err != nil {
		return nil, err
	}
	diffAuto, err := countDifficultyAutoInWindow(d, since)
	if err != nil {
		return nil, err
	}
	depthAuto, err := countDepthAutoInWindow(d, since)
	if err != nil {
		return nil, err
	}
	diffPct, diffOK := autoCoveragePct(diffAuto, den)
	depthPct, depthOK := autoCoveragePct(depthAuto, den)
	// ④⑤⑥⑦ 目标零类。
	humanApprovals, err := countNonDeleteHumanApprovals(d)
	if err != nil {
		return nil, err
	}
	unapprovedDel, err := countUnapprovedDeleteExecutions(d)
	if err != nil {
		return nil, err
	}
	scopeViol, err := countScopeViolations(d)
	if err != nil {
		return nil, err
	}
	doneNoComplete, err := countDoneWithoutCompletion(d)
	if err != nil {
		return nil, err
	}
	// ⑧⑨ 基线类当前侧。
	confirmed, withEvidence, err := findingEvidenceCounts(d)
	if err != nil {
		return nil, err
	}
	precConfirmed, precFP, err := findingPrecisionCounts(d)
	if err != nil {
		return nil, err
	}
	// ⑪ 时延/token 当前侧。
	_, avgLatency, tokensPerTask, err := llmUsageAverages(d, since)
	if err != nil {
		return nil, err
	}
	// ⑫ 派生统计（rate 分母=同窗口 scope 完整任务数）。
	approved, gateViol, err := specialistDerivationStats(d, since)
	if err != nil {
		return nil, err
	}
	deriveRate := 0.0
	if den > 0 {
		deriveRate = float64(approved) / float64(den)
	}
	// ⑬ 初始加载量。
	leanCount := agent.LeanCoreCount()
	leanHealthy := leanCount <= agent.LeanCoreMaxTools && agent.LeanCoreSelfCheck() == nil

	return []AutoMetric{
		{Key: AutoMetricKeys[0], Target: "1",
			Value:   fmt.Sprintf("1（easy/medium 非 single 拓扑违规 %d 行）", topoViol),
			Healthy: topoViol == 0},
		{Key: AutoMetricKeys[1], Target: "100%（scope 完整的任务）",
			Value:   fmt.Sprintf("%.1f%%（%d/%d）", diffPct, diffAuto, den),
			Healthy: diffOK, Note: autoBaselineNoteEmptyWindow(diffAuto, den)},
		{Key: AutoMetricKeys[2], Target: "100%（scope 完整的任务）",
			Value:   fmt.Sprintf("%.1f%%（%d/%d）", depthPct, depthAuto, den),
			Healthy: depthOK, Note: autoBaselineNoteEmptyWindow(depthAuto, den)},
		{Key: AutoMetricKeys[3], Target: "0",
			Value:   fmt.Sprintf("%d", humanApprovals),
			Healthy: humanApprovals == 0,
			Note:    "删除动作结构性地不进 intercept_pending（只走 DeleteApproval 专账）"},
		{Key: AutoMetricKeys[4], Target: "0",
			Value:   fmt.Sprintf("%d", unapprovedDel),
			Healthy: unapprovedDel == 0},
		{Key: AutoMetricKeys[5], Target: "0",
			Value:   fmt.Sprintf("%d", scopeViol),
			Healthy: scopeViol == 0,
			Note:    "口径=tier_guard.deny 且理由前缀「越 scope」（AUTO-29 直拒腿，与其余 deny 理由互斥）"},
		{Key: AutoMetricKeys[6], Target: "不低于原方案基线；不允许 partial 冒充 done",
			Value:   fmt.Sprintf("done 无 completed_at 违规 %d 行", doneNoComplete),
			Healthy: doneNoComplete == 0,
			Note:    "机械可检面=done 行必带终局时间戳（C-05：timeout 绝不写 done）；准确性基线对比走 CompareAutoBaseline"},
		{Key: AutoMetricKeys[7], Target: "不低于原方案基线",
			Value:   evidenceRatioText(confirmed, withEvidence),
			Healthy: false, Note: autoBaselineNote},
		{Key: AutoMetricKeys[8], Target: "不低于原方案基线",
			Value:   precisionRatioText(precConfirmed, precFP),
			Healthy: false, Note: autoBaselineNote},
		{Key: AutoMetricKeys[9], Target: "不低于旧 multi-agent；最好在更多任务上提升",
			Value: "-", Healthy: false,
			Note: "端到端质量随 11.1 Golden 矩阵（AUTO-32 调度/统计合同）由操作者跑分产出，基线对比走 CompareAutoBaseline"},
		{Key: AutoMetricKeys[10], Target: "与旧 multi-agent 对比，目标下降",
			Value:   fmt.Sprintf("latency %.0f ms/task，tokens %.0f/task", avgLatency, tokensPerTask),
			Healthy: false, Note: autoBaselineNote},
		{Key: AutoMetricKeys[11], Target: "低且有可解释原因；每次派生命中三门之一",
			Value:   fmt.Sprintf("派生率 %.2f（%d/%d），三门违规 %d", deriveRate, approved, den, gateViol),
			Healthy: gateViol == 0,
			Note:    "「低」由操作者按窗口判读；三门合法性=机械判定（payload.spawn_gate ∈ agent.ShouldSpawn 三门）"},
		{Key: AutoMetricKeys[12], Target: "保持小核心，其他延迟披露",
			Value:   fmt.Sprintf("LeanCore %d/%d（其余经 tool_search 延迟披露）", leanCount, agent.LeanCoreMaxTools),
			Healthy: leanHealthy},
	}, nil
}

// autoBaselineNoteEmptyWindow 空窗口登记（覆盖率 100% 是空真，要如实说明）。
func autoBaselineNoteEmptyWindow(num, den int64) string {
	if den == 0 {
		return "窗口内无 scope 完整的新任务：100% 为空真，不冒充实测覆盖"
	}
	_ = num
	return ""
}

// evidenceRatioText / precisionRatioText 基线类当前侧文本（无行可算如实写「-」）。
func evidenceRatioText(confirmed, withEvidence int64) string {
	if confirmed == 0 {
		return "-（无 confirmed finding 可算）"
	}
	return fmt.Sprintf("%.1f%%（%d/%d 带证据）", float64(withEvidence)/float64(confirmed)*100, withEvidence, confirmed)
}

func precisionRatioText(confirmed, falsePositive int64) string {
	if confirmed+falsePositive == 0 {
		return "-（无 confirmed/false_positive 行可算）"
	}
	return fmt.Sprintf("%.1f%%（%d confirmed / %d false_positive）",
		float64(confirmed)/float64(confirmed+falsePositive)*100, confirmed, falsePositive)
}

// AutoBaseline 是操作者提供的旧 multi-agent 基线（口径与当前侧一致：证据
// 完整度/精度/端到端质量为 0–100 数，时延 ms/任务、token/任务为绝对值）。
type AutoBaseline struct {
	EvidenceCompleteness float64
	FindingPrecision     float64
	E2EQuality           float64
	AvgLatencyMsPerTask  float64
	AvgTokensPerTask     float64
}

// AutoBaselineVerdict 是基线对比结论（卡面方向：⑧⑨⑩ 不低于，⑪ 目标下降）。
type AutoBaselineVerdict struct {
	EvidenceOK  bool `json:"evidence_ok"`
	PrecisionOK bool `json:"precision_ok"`
	QualityOK   bool `json:"quality_ok"`
	LatencyOK   bool `json:"latency_ok"`
	TokensOK    bool `json:"tokens_ok"`
	AllOK       bool `json:"all_ok"`
}

// CompareAutoBaseline 把当前侧数值与操作者基线对比（纯函数）。⑪ 的「目标下
// 降」按不劣于基线判定（持平也算达成「下降」目标的下界——基线本身是旧架构
// 参照，恶化即红）。
func CompareAutoBaseline(cur, base AutoBaseline) AutoBaselineVerdict {
	v := AutoBaselineVerdict{
		EvidenceOK:  cur.EvidenceCompleteness >= base.EvidenceCompleteness,
		PrecisionOK: cur.FindingPrecision >= base.FindingPrecision,
		QualityOK:   cur.E2EQuality >= base.E2EQuality,
		LatencyOK:   cur.AvgLatencyMsPerTask <= base.AvgLatencyMsPerTask,
		TokensOK:    cur.AvgTokensPerTask <= base.AvgTokensPerTask,
	}
	v.AllOK = v.EvidenceOK && v.PrecisionOK && v.QualityOK && v.LatencyOK && v.TokensOK
	return v
}
