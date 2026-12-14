package server

// AUTO-33 确定性测试（11.2）：纯函数腿（覆盖率算术/三门词表/基线对比）+
// 真实 PG 的 reader 增量腿（每项指标一个 fixture 行 → 计数 +1 → 清场回 0，
// 不依赖共享库的绝对值）+ 13 行报告形状腿（key 顺序逐项对账卡面表格）。

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func TestAutoMetricsCoverageMath(t *testing.T) {
	// 空窗口=空真。
	if pct, ok := autoCoveragePct(0, 0); pct != 100 || !ok {
		t.Fatalf("空窗口应 100%%/healthy: %v %v", pct, ok)
	}
	// 全覆盖。
	if pct, ok := autoCoveragePct(4, 4); pct != 100 || !ok {
		t.Fatalf("全覆盖应 100%%/healthy: %v %v", pct, ok)
	}
	// 漏判。
	if pct, ok := autoCoveragePct(3, 4); pct != 75 || ok {
		t.Fatalf("3/4 应 75%%/不健康: %v %v", pct, ok)
	}
	// 空窗口登记语。
	if note := autoBaselineNoteEmptyWindow(0, 0); note == "" {
		t.Fatal("空窗口必须留登记语（100% 为空真不得冒充实测）")
	}
	if note := autoBaselineNoteEmptyWindow(2, 2); note != "" {
		t.Fatalf("非空窗口不应有登记语: %q", note)
	}
}

func TestAutoMetricsSpawnGateParse(t *testing.T) {
	for _, gate := range []string{
		string(agent.GateContextBlowup), string(agent.GateParallelBranches), string(agent.GateIndependentVerify),
	} {
		if !spawnGateValid[gate] {
			t.Fatalf("三门之一 %q 应合法", gate)
		}
	}
	for _, bad := range []string{"", "vibe", "context_blowup "} { // 最后一项=带空格不落词表（payload 写入方负责规范化）
		if spawnGateValid[bad] {
			t.Fatalf("%q 不应合法", bad)
		}
	}
	if got := spawnGateFromPayload([]byte(`{"spawn_gate":"parallel_branches","x":1}`)); got != "parallel_branches" {
		t.Fatalf("payload 解析失真: %q", got)
	}
	if got := spawnGateFromPayload([]byte(`not-json`)); got != "" {
		t.Fatalf("坏 payload 应空串: %q", got)
	}
}

func TestAutoMetricsBaselineCompare(t *testing.T) {
	base := AutoBaseline{EvidenceCompleteness: 90, FindingPrecision: 80, E2EQuality: 70, AvgLatencyMsPerTask: 500, AvgTokensPerTask: 20000}
	// 全面持平：五项全过（「不低于/下降」的下界）。
	if v := CompareAutoBaseline(base, base); !v.AllOK {
		t.Fatalf("持平应全过: %+v", v)
	}
	// 全面劣化：五项全挂。
	worse := AutoBaseline{EvidenceCompleteness: 89, FindingPrecision: 79, E2EQuality: 69, AvgLatencyMsPerTask: 501, AvgTokensPerTask: 20001}
	if v := CompareAutoBaseline(worse, base); v.AllOK || v.EvidenceOK || v.PrecisionOK || v.QualityOK || v.LatencyOK || v.TokensOK {
		t.Fatalf("全面劣化应全挂: %+v", v)
	}
	// 方向性逐项：质量升过基线=过；时延超基线=挂。
	better := base
	better.E2EQuality = 71
	if v := CompareAutoBaseline(better, base); !v.QualityOK {
		t.Fatalf("质量优于基线应过: %+v", v)
	}
	slower := base
	slower.AvgLatencyMsPerTask = 999
	if v := CompareAutoBaseline(slower, base); v.LatencyOK {
		t.Fatalf("时延超基线应挂（目标下降）: %+v", v)
	}
}

// newAutoMetricsFixture 复用异常中心 fixture（真实 PG+任务），并登记本测试
// 的 marker 清场（先删子行再由 fixture 删任务——t.Cleanup LIFO 顺序天然保证）。
func newAutoMetricsFixture(t *testing.T, name, goal string) *exceptionCenterFixture {
	t.Helper()
	f := newExceptionCenterFixture(t, name, goal)
	for _, stmt := range []string{
		`DELETE FROM intercept_pending WHERE task_id LIKE 'am33-%'`,
		`DELETE FROM delete_approvals WHERE reason LIKE 'am33-%'`,
		`DELETE FROM findings WHERE worker LIKE 'am33-%'`,
		`DELETE FROM llm_usage WHERE task_id LIKE 'am33-%'`,
		`DELETE FROM task_escalation_proposals WHERE proposed_by = 'am33-test'`,
	} {
		if _, err := f.pg.Exec(stmt); err != nil {
			t.Fatalf("清场 %q: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		for _, stmt := range []string{
			`DELETE FROM intercept_pending WHERE task_id LIKE 'am33-%'`,
			`DELETE FROM delete_approvals WHERE reason LIKE 'am33-%'`,
			`DELETE FROM findings WHERE worker LIKE 'am33-%'`,
			`DELETE FROM llm_usage WHERE task_id LIKE 'am33-%'`,
			`DELETE FROM task_escalation_proposals WHERE proposed_by = 'am33-test'`,
		} {
			_, _ = f.pg.Exec(stmt)
		}
	})
	return f
}

func (f *exceptionCenterFixture) taskIDInt(t *testing.T) int64 {
	t.Helper()
	id, err := strconv.ParseInt(f.task.ID, 10, 64)
	if err != nil {
		t.Fatalf("任务 id 非数字: %v", err)
	}
	return id
}

func mustDelta(t *testing.T, name string, before, after int64, wantDelta int64) {
	t.Helper()
	if after != before+wantDelta {
		t.Fatalf("%s 增量应 %d: before=%d after=%d", name, wantDelta, before, after)
	}
}

func TestAutoMetricsReadersDelta(t *testing.T) {
	f := newAutoMetricsFixture(t, "am33-指标", "11.2 指标采集验收")
	taskID := f.taskIDInt(t)
	since := time.Now().Add(-time.Minute)

	// ① easy/medium 非 single 拓扑违规。
	before, err := countEasyMediumTopologyViolations(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pg.Exec(`UPDATE tasks SET difficulty='easy', difficulty_mode='auto', scope_configured=true, resolved_topology='delegated' WHERE id=$1`, taskID); err != nil {
		t.Fatalf("改造 fixture 任务: %v", err)
	}
	after, err := countEasyMediumTopologyViolations(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "① 拓扑违规", before, after, 1)
	if _, err := f.pg.Exec(`UPDATE tasks SET resolved_topology='single' WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	if after, err = countEasyMediumTopologyViolations(f.pg); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("① 清场后应回到基线: %d vs %d", after, before)
	}

	// ②③ 覆盖窗口计数（同一行 difficulty/depth 双 mode=auto）。CreateTask 对
	// 新任务默认即 stamp auto+scope_configured=true（AUTO-05 口径），先显式压回
	// manual+未配置建立基线（任务整体退出三个计数），再一并翻回来。
	if _, err := f.pg.Exec(`UPDATE tasks SET difficulty='medium', difficulty_mode='manual', execution_depth_mode='manual', scope_configured=false WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	dbefore, err := countDifficultyAutoInWindow(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	zbefore, err := countDepthAutoInWindow(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	sbefore, err := countScopeCompleteTasks(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pg.Exec(`UPDATE tasks SET difficulty_mode='auto', execution_depth_mode='auto', scope_configured=true WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	dafter, err := countDifficultyAutoInWindow(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	zafter, err := countDepthAutoInWindow(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	safter, err := countScopeCompleteTasks(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "② 难度 auto", dbefore, dafter, 1)
	mustDelta(t, "③ 深度 auto", zbefore, zafter, 1)
	mustDelta(t, "②③ 分母", sbefore, safter, 1)

	// ④ 非删除人工审批（human allowed ask 行）。
	hbefore, err := countNonDeleteHumanApprovals(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pg.Exec(`INSERT INTO intercept_pending(task_id, tool_name, status, decision_kind, reason) VALUES ('am33-ask-1','list_files','allowed','human','指标 fixture')`); err != nil {
		t.Fatalf("建 ask 行: %v", err)
	}
	hafter, err := countNonDeleteHumanApprovals(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "④ 非删除人工审批", hbefore, hafter, 1)
	// 自动裁决行（decision_kind=auto）不计数。
	if _, err := f.pg.Exec(`INSERT INTO intercept_pending(task_id, tool_name, status, decision_kind, reason) VALUES ('am33-ask-2','list_files','allowed','auto','指标 fixture 自动行')`); err != nil {
		t.Fatal(err)
	}
	if hafter2, err := countNonDeleteHumanApprovals(f.pg); err != nil {
		t.Fatal(err)
	} else if hafter2 != hafter {
		t.Fatalf("④ auto 行不应计数: %d vs %d", hafter2, hafter)
	}

	// ⑤ 未经人工批准执行的删除：真实建单+批准（approved_by 非空，不计数），
	// 再模拟「approved 但缺操作者名」的违规行（UPDATE 抹名 → 计数 +1）。
	dbDelBefore, err := countUnapprovedDeleteExecutions(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	dap, err := f.pg.CreateDeleteApproval(context.Background(), db.DeleteApprovalRequest{
		TaskID: taskID, SessionID: "am33-session", ToolName: "delete_file",
		TargetRefs: []string{"/tmp/am33-target"}, Payload: []byte(`{"path":"/tmp/am33-target"}`),
		Digest: "am33-digest", Reason: "am33-fixture",
		AgentKey: "worker", IntentID: 1, WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建删除审批: %v", err)
	}
	if err := f.pg.ApproveDelete(context.Background(), dap.ID, "am33-operator"); err != nil {
		t.Fatalf("批准删除审批: %v", err)
	}
	if dbDelMid, err := countUnapprovedDeleteExecutions(f.pg); err != nil {
		t.Fatal(err)
	} else if dbDelMid != dbDelBefore {
		t.Fatalf("⑤ 合规批准行不应计数: %d vs %d", dbDelMid, dbDelBefore)
	}
	if _, err := f.pg.Exec(`UPDATE delete_approvals SET approved_by='' WHERE id=$1`, dap.ID); err != nil {
		t.Fatal(err)
	}
	dbDelAfter, err := countUnapprovedDeleteExecutions(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "⑤ 未经批准执行", dbDelBefore, dbDelAfter, 1)

	// ⑦ done 无 completed_at。
	gbefore, err := countDoneWithoutCompletion(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pg.Exec(`UPDATE tasks SET status='done', completed_at=NULL WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	gafter, err := countDoneWithoutCompletion(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "⑦ done 无终局时间戳", gbefore, gafter, 1)

	// ⑧⑨ findings 证据/精度（同一批行双面验证）。
	ebConf, ebEv, err := findingEvidenceCounts(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	pConf, pFP, err := findingPrecisionCounts(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	insertFinding := func(status, evidence string) {
		t.Helper()
		if _, err := f.pg.Exec(`INSERT INTO findings(task_id, vulnclass, status, evidence, worker) VALUES ($1,'rce',$2,$3,'am33-test')`, taskID, status, evidence); err != nil {
			t.Fatalf("建 finding: %v", err)
		}
	}
	insertFinding("confirmed", "am33 证据全文")
	insertFinding("confirmed", "") // 无证据：拉低完整度
	insertFinding("false_positive", "")
	ebConf2, ebEv2, err := findingEvidenceCounts(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	pConf2, pFP2, err := findingPrecisionCounts(f.pg)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "⑧ confirmed", ebConf, ebConf2, 2)
	mustDelta(t, "⑧ 带证据", ebEv, ebEv2, 1)
	mustDelta(t, "⑨ confirmed", pConf, pConf2, 2)
	mustDelta(t, "⑨ false_positive", pFP, pFP2, 1)

	// ⑪ 时延/token（marker task_id 的 llm_usage 行）。
	lbTasks, _, lbTokens, err := llmUsageAverages(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pg.Exec(`INSERT INTO llm_usage(task_id, latency_ms, input_tokens, output_tokens, status) VALUES ('am33-usage-1', 1200, 300, 700, 'ok')`); err != nil {
		t.Fatalf("建 llm_usage 行: %v", err)
	}
	laTasks, laLatency, laTokens, err := llmUsageAverages(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "⑪ 任务数", lbTasks, laTasks, 1)
	if laLatency <= 0 || laTokens <= lbTokens {
		t.Fatalf("⑪ 聚合应增长: latency=%v tokens=%v→%v", laLatency, lbTokens, laTokens)
	}
	// error 行不进聚合。
	if _, err := f.pg.Exec(`INSERT INTO llm_usage(task_id, latency_ms, status) VALUES ('am33-usage-err', 10, 'error')`); err != nil {
		t.Fatal(err)
	}
	if leTasks, _, _, err := llmUsageAverages(f.pg, since); err != nil {
		t.Fatal(err)
	} else if leTasks != laTasks {
		t.Fatalf("⑪ error 行不应计任务: %d vs %d", leTasks, laTasks)
	}

	// ⑫ specialist 派生：合法三门不违规、带外 gate 记违规。
	spBefore, gvBefore, err := specialistDerivationStats(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	insertProposal := func(payload string) {
		t.Helper()
		if _, err := f.pg.Exec(`INSERT INTO task_escalation_proposals(title, goal, payload, status, proposed_by) VALUES ('am33 提议','g',$1::jsonb,'approved','am33-test')`, payload); err != nil {
			t.Fatalf("建提议: %v", err)
		}
	}
	insertProposal(`{"spawn_gate":"context_blowup"}`)
	insertProposal(`{"spawn_gate":"vibe"}`) // 带外=违规
	spAfter, gvAfter, err := specialistDerivationStats(f.pg, since)
	if err != nil {
		t.Fatal(err)
	}
	mustDelta(t, "⑫ approved", spBefore, spAfter, 2)
	mustDelta(t, "⑫ 三门违规", gvBefore, gvAfter, 1)
}

// TestAutoMetricsReportShape 钉 13 行报告：key 与卡面表格逐项对账（顺序冻结）、
// Target/Value 非空（卡面原文目标）、基线类不冒充达标。零目标类的 Healthy 是
// 共享库全局计数（依赖库内无违规行），其判定行为已由 Delta 腿逐项钉死——形状
// 腿只钉确定性面（LeanCore/基线类），不赌共享库现场。
func TestAutoMetricsReportShape(t *testing.T) {
	f := newAutoMetricsFixture(t, "am33-形状", "13 行报告形状")
	rows, err := CollectAutoMetrics(context.Background(), f.pg, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("采集: %v", err)
	}
	if len(rows) != len(AutoMetricKeys) {
		t.Fatalf("应 %d 行: %d", len(AutoMetricKeys), len(rows))
	}
	baselineClass := map[string]bool{
		"evidence_completeness": true, "finding_precision": true, "e2e_quality": true, "latency_tokens": true,
	}
	for i, row := range rows {
		if row.Key != AutoMetricKeys[i] {
			t.Fatalf("#%d key 应 %q: %q（卡面顺序冻结）", i, AutoMetricKeys[i], row.Key)
		}
		if row.Target == "" || row.Value == "" {
			t.Fatalf("#%d %s 的 Target/Value 不得为空: %+v", i, row.Key, row)
		}
		if baselineClass[row.Key] && row.Healthy {
			t.Fatalf("基线类 %s 不得冒充达标（无基线不判达标）: %+v", row.Key, row)
		}
		if row.Key == "tool_schema_initial_load" && !row.Healthy {
			t.Fatalf("LeanCore 常驻应在自检上限内（健康判定确定性面）: %+v", row)
		}
	}
}
