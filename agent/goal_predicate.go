package agent

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// 目标种类与验收指标口径。kind 省略 = 自由文本（存量目标，payload 不写该键）。
const (
	GoalKindAcceptance  = "acceptance"
	GoalKindExploration = "exploration"
)

const (
	GoalMetricCoveragePct       = "coverage_pct"        // 0–1 比值，与 coverage.pct 同口径
	GoalMetricConfirmedFindings = "confirmed_findings"  // 排除 dismissed/refuted 的发现数
	GoalMetricGoalEvidenceCount = "goal_evidence_count" // 本目标已连的 proves 证据数
)

// GoalCheck 是一条确定性验收条件：metric op value（如 coverage_pct >= 1）。
type GoalCheck struct {
	Metric string  `json:"metric"`
	Op     string  `json:"op"`
	Value  float64 `json:"value"`
}

func validGoalMetric(metric string) bool {
	switch metric {
	case GoalMetricCoveragePct, GoalMetricConfirmedFindings, GoalMetricGoalEvidenceCount:
		return true
	default:
		return false
	}
}

func validGoalOp(op string) bool {
	switch op {
	case ">=", ">", "<=", "<", "==":
		return true
	default:
		return false
	}
}

func rawChecksPresent(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}

// parseGoalChecks 解析并校验 checks 原始 JSON。present 表示调用方是否显式给出了
// checks（区别于省略/null）。任何未知指标、非法比较符、非数值 value 都直接拒绝。
func parseGoalChecks(raw json.RawMessage) (checks []GoalCheck, present bool, err error) {
	if !rawChecksPresent(raw) {
		return nil, false, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, true, fmt.Errorf("checks 必须是数组：[{\"metric\":...,\"op\":...,\"value\":...}]")
	}
	if len(items) == 0 {
		return nil, true, fmt.Errorf("checks 不能为空数组：kind=acceptance 至少需要一条验收条件")
	}
	for i, rawItem := range items {
		var item struct {
			Metric string          `json:"metric"`
			Op     string          `json:"op"`
			Value  json.RawMessage `json:"value"`
		}
		if err := json.Unmarshal(rawItem, &item); err != nil {
			return nil, true, fmt.Errorf("checks[%d] 必须是对象（metric/op/value）", i)
		}
		metric := strings.TrimSpace(item.Metric)
		if !validGoalMetric(metric) {
			return nil, true, fmt.Errorf("checks[%d] 指标 %q 不支持：只能是 %s / %s / %s",
				i, item.Metric, GoalMetricCoveragePct, GoalMetricConfirmedFindings, GoalMetricGoalEvidenceCount)
		}
		op := strings.TrimSpace(item.Op)
		if !validGoalOp(op) {
			return nil, true, fmt.Errorf("checks[%d] 比较符 %q 不支持：只能是 >= / > / <= / < / ==", i, item.Op)
		}
		valRaw := strings.TrimSpace(string(item.Value))
		if valRaw == "" || valRaw == "null" {
			return nil, true, fmt.Errorf("checks[%d] value 必填且必须是数值", i)
		}
		var v float64
		if err := json.Unmarshal(item.Value, &v); err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, true, fmt.Errorf("checks[%d] value 必须是数值，收到 %s", i, valRaw)
		}
		checks = append(checks, GoalCheck{Metric: metric, Op: op, Value: v})
	}
	return checks, true, nil
}

// normalizeGoalKindAndChecks 校验 set_goals 传入的 kind/checks 组合并返回规范化结果。
func normalizeGoalKindAndChecks(kindRaw string, checksRaw json.RawMessage) (string, []GoalCheck, error) {
	kind := strings.ToLower(strings.TrimSpace(kindRaw))
	switch kind {
	case "", GoalKindAcceptance, GoalKindExploration:
	default:
		return "", nil, fmt.Errorf("kind %q 不支持：只能是 acceptance / exploration（省略=自由文本）", kindRaw)
	}
	checks, present, err := parseGoalChecks(checksRaw)
	if err != nil {
		return "", nil, err
	}
	if kind == GoalKindAcceptance {
		if !present {
			return "", nil, fmt.Errorf("kind=acceptance 的目标必须提供 checks（非空指标条件数组）")
		}
		return kind, checks, nil
	}
	if present {
		return "", nil, fmt.Errorf("只有 kind=acceptance 的目标可以带 checks；自由文本/exploration 目标请省略 checks")
	}
	return kind, nil, nil
}

// parseStoredGoalSpec 从已落库的 goal payload 读取 kind/checks。存量自由文本目标
// 没有 kind 键，返回 ("", nil, nil) 走原路径。
func parseStoredGoalSpec(payload json.RawMessage) (string, []GoalCheck, error) {
	if len(payload) == 0 {
		return "", nil, nil
	}
	var p struct {
		Kind   string          `json:"kind"`
		Checks json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", nil, fmt.Errorf("目标 payload 无法解析: %w", err)
	}
	if strings.TrimSpace(p.Kind) == "" {
		if rawChecksPresent(p.Checks) {
			return "", nil, fmt.Errorf("目标未声明 kind 却带有 checks")
		}
		return "", nil, nil
	}
	return normalizeGoalKindAndChecks(p.Kind, p.Checks)
}

func goalTextOf(n *db.Node) string {
	if n == nil || len(n.Payload) == 0 {
		return ""
	}
	var p struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(n.Payload, &p)
	return strings.TrimSpace(p.Text)
}

type goalMetricReading struct {
	Value float64
	Err   string // 非空 = 指标不可用（fail-closed）
}

func formatGoalNumber(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func goalCheckSatisfied(actual float64, op string, want float64) bool {
	switch op {
	case ">=":
		return actual >= want
	case ">":
		return actual > want
	case "<=":
		return actual <= want
	case "<":
		return actual < want
	case "==":
		return actual == want
	default:
		return false
	}
}

// coverageMetricForGoal 集中 coverage.pct 的 null/关闭语义：与 graph_overview 的
// coverage 块完全同口径（coverageDisabled ⇒ 键缺失；分母 0 ⇒ pct=null；查询失败 ⇒
// 不可用），任何不可用状态一律 fail-closed。
func (t *ToolSet) coverageMetricForGoal() goalMetricReading {
	if t.coverageDisabled {
		return goalMetricReading{Err: "本任务未启用覆盖度（tasks.coverage_enabled=false，coverage.pct 键缺失）"}
	}
	if t.as == nil || t.taskID <= 0 {
		return goalMetricReading{Err: "覆盖度不可用：未装配资产库或缺少任务上下文"}
	}
	cov, err := t.as.TaskCoverageWithSources(t.taskID)
	if err != nil {
		return goalMetricReading{Err: "覆盖度查询失败: " + err.Error()}
	}
	if cov == nil || cov.Denominator == 0 || cov.Pct == nil {
		return goalMetricReading{Err: "范围未锚定（覆盖度分母为 0，coverage.pct=null）"}
	}
	return goalMetricReading{Value: *cov.Pct}
}

func (t *ToolSet) readGoalMetric(metric string, goalID, evidenceID int64) goalMetricReading {
	switch metric {
	case GoalMetricCoveragePct:
		return t.coverageMetricForGoal()
	case GoalMetricConfirmedFindings:
		if t.ts == nil {
			return goalMetricReading{Err: "探索图未装配"}
		}
		n, err := t.ts.CountConfirmedFindingsVisible(t.scopeTaskID())
		if err != nil {
			return goalMetricReading{Err: "已确认发现数查询失败: " + err.Error()}
		}
		return goalMetricReading{Value: float64(n)}
	case GoalMetricGoalEvidenceCount:
		if t.ts == nil {
			return goalMetricReading{Err: "探索图未装配"}
		}
		edges, err := t.ts.EdgesTouching([]int64{goalID})
		if err != nil {
			return goalMetricReading{Err: "目标证据边查询失败: " + err.Error()}
		}
		seen := map[int64]bool{}
		for _, e := range edges {
			if e.Rel == db.RelProves && e.To == goalID {
				seen[e.From] = true
			}
		}
		// 本次 prove_goal 引用的证据在通过谓词后就会连上，按「含本次证据」计数，
		// 否则要求 >=1 的目标永远无法首次达成。
		if evidenceID > 0 {
			seen[evidenceID] = true
		}
		return goalMetricReading{Value: float64(len(seen))}
	default:
		return goalMetricReading{Err: fmt.Sprintf("未知指标 %q", metric)}
	}
}

// checkAcceptanceGoal 对验收型目标执行确定性谓词；任一条件不满足（含指标不可用）
// 返回可行动错误，调用方不得建边、不得标 met。
func (t *ToolSet) checkAcceptanceGoal(goalID, evidenceID int64, text string, checks []GoalCheck) error {
	cache := map[string]goalMetricReading{}
	var failures []string
	for _, c := range checks {
		reading, ok := cache[c.Metric]
		if !ok {
			reading = t.readGoalMetric(c.Metric, goalID, evidenceID)
			cache[c.Metric] = reading
		}
		req := fmt.Sprintf("%s 要求 %s %s", c.Metric, c.Op, formatGoalNumber(c.Value))
		if reading.Err != "" {
			failures = append(failures, fmt.Sprintf("%s，实测不可用（%s）", req, reading.Err))
			continue
		}
		if !goalCheckSatisfied(reading.Value, c.Op, c.Value) {
			failures = append(failures, fmt.Sprintf("%s，实测 %s", req, formatGoalNumber(reading.Value)))
		}
	}
	if len(failures) == 0 {
		return nil
	}
	label := fmt.Sprintf("目标 %d", goalID)
	if text != "" {
		label += fmt.Sprintf("（%s）", text)
	}
	return fmt.Errorf("%s 未满足验收条件，拒绝标 met：%s。请先让上述指标达标后再调用 prove_goal(goal_id=%d, evidence_id=%d, reason=...)",
		label, strings.Join(failures, "；"), goalID, evidenceID)
}
