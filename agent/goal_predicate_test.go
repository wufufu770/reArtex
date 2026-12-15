package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func newGoalPredicateTask(t *testing.T, d *db.DB, prefix string) (*db.ExplorationStore, *ToolSet, int64, int64) {
	t.Helper()
	stamp := time.Now().UnixNano()
	task, err := d.CreateTaskWithOptions(fmt.Sprintf("%s-%d", prefix, stamp), "验收目标测试", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	es := d.Exploration(task.ExplorationID)
	ts := NewToolSet(es, "planner")
	ts.SetTaskID(task.ID)
	return es, ts, task.ID, task.ExplorationID
}

func insertGoalPredicateAsset(t *testing.T, d *db.DB, domain string) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(`INSERT INTO assets(type,domain,root_domain,last_seen)
VALUES ('subdomain',$1,$1,now()) RETURNING id`, domain).Scan(&id); err != nil {
		t.Fatalf("插资产 %s 失败：%v", domain, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, id) })
	return id
}

func goalIDByText(t *testing.T, d *db.DB, expID int64, text string) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(`SELECT id FROM exploration_nodes
WHERE exploration_id=$1 AND kind='goal' AND payload->>'text'=$2 ORDER BY id DESC LIMIT 1`, expID, text).Scan(&id); err != nil {
		t.Fatalf("找不到目标 %q: %v", text, err)
	}
	return id
}

func goalStateAndProvesEdges(t *testing.T, d *db.DB, expID, goalID int64) (string, int) {
	t.Helper()
	var state string
	if err := d.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, goalID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	var edges int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_edges
WHERE exploration_id=$1 AND dst_id=$2 AND rel='proves'`, expID, goalID).Scan(&edges); err != nil {
		t.Fatal(err)
	}
	return state, edges
}

func TestProveGoalRejectsRefutedAndDismissedEvidence(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	es, ts, _, expID := newGoalPredicateTask(t, d, "goal-evidence-state")

	for _, state := range []string{"refuted", "dismissed"} {
		text := "拒绝无效证据-" + state
		if out := callDomainTool(t, ts, "set_goals", map[string]any{"text": text, "criteria": "看到有效证据"}); !strings.Contains(out, "goal added") {
			t.Fatalf("建目标失败：%s", out)
		}
		goalID := goalIDByText(t, d, expID, text)
		evID, err := es.AddNode(db.KindFact, map[string]any{"summary": text}, 0, state, "test", nil)
		if err != nil {
			t.Fatalf("建 %s fact 失败：%v", state, err)
		}
		out := callDomainTool(t, ts, "prove_goal", map[string]any{
			"goal_id": goalID, "evidence_id": evID, "reason": "试图用无效证据",
		})
		if !strings.Contains(out, state) || !strings.Contains(out, "不能作为") {
			t.Fatalf("%s 证据应被拒：%s", state, out)
		}
		gState, edges := goalStateAndProvesEdges(t, d, expID, goalID)
		if gState != "open" || edges != 0 {
			t.Fatalf("%s 被拒后目标应保持 open 且不建边，得到 state=%s edges=%d", state, gState, edges)
		}
	}

	for _, state := range []string{"confirmed", "verified", "candidate", "origin"} {
		text := "允许状态-" + state
		if out := callDomainTool(t, ts, "set_goals", map[string]any{"text": text, "criteria": "看到有效证据"}); !strings.Contains(out, "goal added") {
			t.Fatalf("建目标失败：%s", out)
		}
		goalID := goalIDByText(t, d, expID, text)
		evID, err := es.AddNode(db.KindFact, map[string]any{"summary": text}, 0, state, "test", nil)
		if err != nil {
			t.Fatalf("建 %s fact 失败：%v", state, err)
		}
		out := callDomainTool(t, ts, "prove_goal", map[string]any{
			"goal_id": goalID, "evidence_id": evID, "reason": "有效证据",
		})
		if !strings.Contains(out, "marked met") || strings.Contains(out, "拒绝") {
			t.Fatalf("%s 状态证据应放行：%s", state, out)
		}
		gState, edges := goalStateAndProvesEdges(t, d, expID, goalID)
		if gState != "met" || edges != 1 {
			t.Fatalf("%s 应标记 met 并建边：state=%s edges=%d", state, gState, edges)
		}
	}
}

func TestAcceptanceGoalCoveragePredicate(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	// 两枚范围内资产、一枚 fact 锚定其一 ⇒ coverage.pct = 1/2 = 0.5。
	es, ts, taskID, expID := newGoalPredicateTask(t, d, "goal-cov")
	ts.SetAssetStore(d.Assets(), d.Companies())
	stamp := time.Now().UnixNano()
	asset1 := insertGoalPredicateAsset(t, d, fmt.Sprintf("goal-cov-a-%d.test", stamp))
	asset2 := insertGoalPredicateAsset(t, d, fmt.Sprintf("goal-cov-b-%d.test", stamp))
	if err := d.AddTaskScopeAsset(taskID, asset1); err != nil {
		t.Fatal(err)
	}
	if err := d.AddTaskScopeAsset(taskID, asset2); err != nil {
		t.Fatal(err)
	}
	factID, err := es.AddNode(db.KindFact, map[string]any{"summary": "覆盖到资产1"}, 0, "confirmed", "test", []int64{asset1})
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range []map[string]any{
		{"text": "覆盖达标", "criteria": "覆盖度至少 50%", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 0.5}}},
		{"text": "覆盖差一点", "criteria": "覆盖度至少 60%", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 0.6}}},
	} {
		if out := callDomainTool(t, ts, "set_goals", g); !strings.Contains(out, "goal added") {
			t.Fatalf("建验收目标失败：%s", out)
		}
	}
	passID := goalIDByText(t, d, expID, "覆盖达标")
	failID := goalIDByText(t, d, expID, "覆盖差一点")

	out := callDomainTool(t, ts, "prove_goal", map[string]any{"goal_id": passID, "evidence_id": factID, "reason": "覆盖 50%"})
	if !strings.Contains(out, "marked met") || strings.Contains(out, "拒绝") {
		t.Fatalf("覆盖度达标应通过：%s", out)
	}
	out = callDomainTool(t, ts, "prove_goal", map[string]any{"goal_id": failID, "evidence_id": factID, "reason": "覆盖 50%"})
	if !strings.Contains(out, "拒绝") || !strings.Contains(out, "coverage_pct") || !strings.Contains(out, "0.6") || !strings.Contains(out, "0.5") {
		t.Fatalf("覆盖度未达标应拒绝并写清指标/要求/实测：%s", out)
	}
	if gState, edges := goalStateAndProvesEdges(t, d, expID, failID); gState != "open" || edges != 0 {
		t.Fatalf("覆盖度未达标被拒后应保持 open 且不建边，得到 state=%s edges=%d", gState, edges)
	}

	// pct=null：任务没有范围/资产 ⇒ 分母 0。
	esNull, tsNull, _, expIDNull := newGoalPredicateTask(t, d, "goal-cov-null")
	tsNull.SetAssetStore(d.Assets(), d.Companies())
	if out := callDomainTool(t, tsNull, "set_goals", map[string]any{
		"text": "空覆盖", "criteria": "覆盖度条件", "kind": "acceptance",
		"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 0}},
	}); !strings.Contains(out, "goal added") {
		t.Fatalf("建目标失败：%s", out)
	}
	nullGoal := goalIDByText(t, d, expIDNull, "空覆盖")
	nullFact, err := esNull.AddNode(db.KindFact, map[string]any{"summary": "无锚点事实"}, 0, "confirmed", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	out = callDomainTool(t, tsNull, "prove_goal", map[string]any{"goal_id": nullGoal, "evidence_id": nullFact, "reason": "试图通过"})
	if !strings.Contains(out, "拒绝") || !strings.Contains(out, "coverage.pct=null") {
		t.Fatalf("pct=null 应 fail-closed 拒绝并说明原因：%s", out)
	}
	if gState, edges := goalStateAndProvesEdges(t, d, expIDNull, nullGoal); gState != "open" || edges != 0 {
		t.Fatalf("pct=null 被拒后应保持 open 且不建边：state=%s edges=%d", gState, edges)
	}

	// 覆盖度关闭：pct 键缺失（coverageDisabled），即使有范围也必须拒绝并说明原因。
	esOff, tsOff, taskIDOff, expIDOff := newGoalPredicateTask(t, d, "goal-cov-off")
	tsOff.SetAssetStore(d.Assets(), d.Companies())
	tsOff.SetCoverageEnabled(false)
	offAsset := insertGoalPredicateAsset(t, d, fmt.Sprintf("goal-cov-off-%d.test", stamp))
	if err := d.AddTaskScopeAsset(taskIDOff, offAsset); err != nil {
		t.Fatal(err)
	}
	if out := callDomainTool(t, tsOff, "set_goals", map[string]any{
		"text": "覆盖度关闭", "criteria": "覆盖度条件", "kind": "acceptance",
		"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 0}},
	}); !strings.Contains(out, "goal added") {
		t.Fatalf("建目标失败：%s", out)
	}
	offGoal := goalIDByText(t, d, expIDOff, "覆盖度关闭")
	offFact, err := esOff.AddNode(db.KindFact, map[string]any{"summary": "事实"}, 0, "confirmed", "test", []int64{offAsset})
	if err != nil {
		t.Fatal(err)
	}
	out = callDomainTool(t, tsOff, "prove_goal", map[string]any{"goal_id": offGoal, "evidence_id": offFact, "reason": "试图通过"})
	if !strings.Contains(out, "拒绝") || !strings.Contains(out, "未启用覆盖度") {
		t.Fatalf("覆盖度关闭应拒绝并说明原因：%s", out)
	}
	if gState, edges := goalStateAndProvesEdges(t, d, expIDOff, offGoal); gState != "open" || edges != 0 {
		t.Fatalf("覆盖度关闭被拒后应保持 open 且不建边：state=%s edges=%d", gState, edges)
	}
}

func TestAcceptanceGoalConfirmedFindingsExcludesDismissed(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	es, ts, _, expID := newGoalPredicateTask(t, d, "goal-confirmed-findings")

	evID, err := es.AddNode(db.KindFact, map[string]any{"summary": "证据"}, 0, "confirmed", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := es.AddNode(db.KindFinding, map[string]any{"summary": "被驳回的发现"}, 0, "dismissed", "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := es.AddNode(db.KindFact, map[string]any{"summary": "被证伪的事实"}, 0, "refuted", "test", nil); err != nil {
		t.Fatal(err)
	}
	if out := callDomainTool(t, ts, "set_goals", map[string]any{
		"text": "至少一个确认发现", "criteria": "confirmed_findings>=1", "kind": "acceptance",
		"checks": []any{map[string]any{"metric": "confirmed_findings", "op": ">=", "value": 1}},
	}); !strings.Contains(out, "goal added") {
		t.Fatalf("建目标失败：%s", out)
	}
	goalID := goalIDByText(t, d, expID, "至少一个确认发现")

	out := callDomainTool(t, ts, "prove_goal", map[string]any{"goal_id": goalID, "evidence_id": evID, "reason": "试图通过"})
	if !strings.Contains(out, "拒绝") || !strings.Contains(out, "confirmed_findings") || !strings.Contains(out, "实测 0") {
		t.Fatalf("只有 dismissed/refuted 时 confirmed_findings 应计 0 并拒绝：%s", out)
	}
	if gState, edges := goalStateAndProvesEdges(t, d, expID, goalID); gState != "open" || edges != 0 {
		t.Fatalf("被拒后应保持 open 且不建边：state=%s edges=%d", gState, edges)
	}

	if _, err := es.AddNode(db.KindFinding, map[string]any{"summary": "确认的发现"}, 0, "confirmed", "test", nil); err != nil {
		t.Fatal(err)
	}
	out = callDomainTool(t, ts, "prove_goal", map[string]any{"goal_id": goalID, "evidence_id": evID, "reason": "已有确认发现"})
	if !strings.Contains(out, "marked met") || strings.Contains(out, "拒绝") {
		t.Fatalf("有 confirmed finding 后应通过：%s", out)
	}
}

func TestAcceptanceGoalInvalidChecksRejected(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	_, ts, _, expID := newGoalPredicateTask(t, d, "goal-invalid-checks")

	cases := []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{"unknown_metric", map[string]any{
			"text": "t1", "criteria": "c", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "bogus", "op": ">=", "value": 1}},
		}, "指标"},
		{"illegal_op", map[string]any{
			"text": "t2", "criteria": "c", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "coverage_pct", "op": "!=", "value": 1}},
		}, "比较符"},
		{"non_numeric_value", map[string]any{
			"text": "t3", "criteria": "c", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": "many"}},
		}, "数值"},
		{"free_text_with_checks", map[string]any{
			"text": "t4", "criteria": "c",
			"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 1}},
		}, "checks"},
		{"exploration_with_checks", map[string]any{
			"text": "t5", "criteria": "c", "kind": "exploration",
			"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 1}},
		}, "checks"},
		{"acceptance_without_checks", map[string]any{
			"text": "t6", "criteria": "c", "kind": "acceptance",
		}, "checks"},
		{"acceptance_empty_checks", map[string]any{
			"text": "t7", "criteria": "c", "kind": "acceptance", "checks": []any{},
		}, "checks"},
		{"unknown_kind", map[string]any{
			"text": "t8", "criteria": "c", "kind": "magic",
		}, "kind"},
	}
	for _, tc := range cases {
		out := callDomainTool(t, ts, "set_goals", tc.payload)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("%s 应被拒且提示 %q：%s", tc.name, tc.want, out)
		}
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='goal'`, expID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("非法 checks 不应留下目标，得到 %d", n)
	}

	// 自由文本目标 payload 形状不变：只有 text/criteria，不写 kind/checks。
	if out := callDomainTool(t, ts, "set_goals", map[string]any{"text": "自由文本目标", "criteria": "看到证据"}); !strings.Contains(out, "goal added") {
		t.Fatalf("建自由文本目标失败：%s", out)
	}
	freeID := goalIDByText(t, d, expID, "自由文本目标")
	var hasKind, hasChecks bool
	var keyCount int
	if err := d.QueryRow(`SELECT payload ? 'kind', payload ? 'checks', (SELECT count(*) FROM jsonb_object_keys(payload)) FROM exploration_nodes WHERE id=$1`, freeID).Scan(&hasKind, &hasChecks, &keyCount); err != nil {
		t.Fatal(err)
	}
	if hasKind || hasChecks || keyCount != 2 {
		t.Fatalf("自由文本目标 payload 形状应逐字节不变：hasKind=%v hasChecks=%v keys=%d", hasKind, hasChecks, keyCount)
	}

	// 合法验收型目标：kind/checks 落库。
	if out := callDomainTool(t, ts, "set_goals", map[string]any{
		"text": "验收目标", "criteria": "覆盖达标", "kind": "acceptance",
		"checks": []any{map[string]any{"metric": "coverage_pct", "op": ">=", "value": 0.5}},
	}); !strings.Contains(out, "goal added") {
		t.Fatalf("建合法验收目标失败：%s", out)
	}
	accID := goalIDByText(t, d, expID, "验收目标")
	var kind, metric, op string
	var value float64
	if err := d.QueryRow(`SELECT payload->>'kind', payload->'checks'->0->>'metric', payload->'checks'->0->>'op', (payload->'checks'->0->>'value')::float8 FROM exploration_nodes WHERE id=$1`, accID).Scan(&kind, &metric, &op, &value); err != nil {
		t.Fatal(err)
	}
	if kind != "acceptance" || metric != "coverage_pct" || op != ">=" || value != 0.5 {
		t.Fatalf("验收目标 payload 落库不对：kind=%s metric=%s op=%s value=%v", kind, metric, op, value)
	}
}

func TestAcceptanceGoalGoalEvidenceCount(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	es, ts, _, expID := newGoalPredicateTask(t, d, "goal-evidence-count")
	evID, err := es.AddNode(db.KindFact, map[string]any{"summary": "证据"}, 0, "confirmed", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []map[string]any{
		{"text": "至少一条证据", "criteria": "有证据", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "goal_evidence_count", "op": ">=", "value": 1}}},
		{"text": "至少两条证据", "criteria": "有两条证据", "kind": "acceptance",
			"checks": []any{map[string]any{"metric": "goal_evidence_count", "op": ">=", "value": 2}}},
	} {
		if out := callDomainTool(t, ts, "set_goals", g); !strings.Contains(out, "goal added") {
			t.Fatalf("建目标失败：%s", out)
		}
	}
	oneID := goalIDByText(t, d, expID, "至少一条证据")
	twoID := goalIDByText(t, d, expID, "至少两条证据")
	out := callDomainTool(t, ts, "prove_goal", map[string]any{"goal_id": oneID, "evidence_id": evID, "reason": "一条证据"})
	if !strings.Contains(out, "marked met") || strings.Contains(out, "拒绝") {
		t.Fatalf("goal_evidence_count>=1 应通过（含本次证据）：%s", out)
	}
	out = callDomainTool(t, ts, "prove_goal", map[string]any{"goal_id": twoID, "evidence_id": evID, "reason": "只有一条"})
	if !strings.Contains(out, "拒绝") || !strings.Contains(out, "goal_evidence_count") || !strings.Contains(out, "实测 1") {
		t.Fatalf("goal_evidence_count>=2 只有一条证据时应拒绝：%s", out)
	}
}

func TestGoalMetRequiresAllGoalsResolved(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	// 仍有 open 目标：拒绝且不置 GoalMet。
	_, ts, _, expID := newGoalPredicateTask(t, d, "goal-met-open")
	if out := callDomainTool(t, ts, "set_goals", map[string]any{"text": "还没达成的目标", "criteria": "看到证据"}); !strings.Contains(out, "goal added") {
		t.Fatalf("建目标失败：%s", out)
	}
	openID := goalIDByText(t, d, expID, "还没达成的目标")
	out := callDomainTool(t, ts, "goal_met", map[string]any{"reason": "想直接收官"})
	if !strings.Contains(out, "拒绝") || !strings.Contains(out, "prove_goal(goal_id, evidence_id, reason)") ||
		!strings.Contains(out, fmt.Sprintf("id=%d", openID)) || !strings.Contains(out, "还没达成的目标") {
		t.Fatalf("仍有 open 目标时应拒绝并点名 id/text 与 prove_goal：%s", out)
	}
	if ts.GoalMet {
		t.Fatal("被拒时不得置 GoalMet")
	}

	// 零目标：放行。
	_, tsZero, _, _ := newGoalPredicateTask(t, d, "goal-met-zero")
	out = callDomainTool(t, tsZero, "goal_met", map[string]any{"reason": "无目标收官"})
	if !strings.Contains(out, "acknowledged") || !tsZero.GoalMet || tsZero.Reason != "无目标收官" {
		t.Fatalf("零目标应放行：%s GoalMet=%v Reason=%q", out, tsZero.GoalMet, tsZero.Reason)
	}

	// 全部 met/abandoned：放行。
	esDone, tsDone, _, _ := newGoalPredicateTask(t, d, "goal-met-resolved")
	if _, err := esDone.AddNode(db.KindGoal, map[string]any{"text": "已达成", "criteria": "c"}, 0, "met", "test", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := esDone.AddNode(db.KindGoal, map[string]any{"text": "已放弃", "criteria": "c"}, 0, "abandoned", "test", nil); err != nil {
		t.Fatal(err)
	}
	out = callDomainTool(t, tsDone, "goal_met", map[string]any{"reason": "全部了结"})
	if !strings.Contains(out, "acknowledged") || !tsDone.GoalMet {
		t.Fatalf("全部 met/abandoned 应放行：%s GoalMet=%v", out, tsDone.GoalMet)
	}

	// t.ts == nil：显式报错，不得 nil 解引用。
	tsNil := NewToolSet(nil, "planner")
	out = callDomainTool(t, tsNil, "goal_met", map[string]any{"reason": "无上下文"})
	if !strings.Contains(out, "不可用") || !strings.Contains(out, "任务上下文") {
		t.Fatalf("t.ts==nil 应返回明确错误：%s", out)
	}
	if tsNil.GoalMet {
		t.Fatal("t.ts==nil 时不得置 GoalMet")
	}
}
