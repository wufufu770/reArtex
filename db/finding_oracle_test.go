package db

import (
	"context"
	"testing"
)

// E-02 oracle 台账单测：落行 + 历史读出 + FK 兜底（幽灵 finding 记不进）。
func TestFindingOracleRunsLedger(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	task, err := d.CreateTask("E-02 oracle 台账", "验证 finding_oracle_runs", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	tsx := d.Exploration(task.ExplorationID)
	nodeID, err := tsx.AddNode(KindFinding, map[string]any{"summary": "RCE 候选"}, 9, "pending", "worker-a", nil)
	if err != nil {
		t.Fatalf("建节点: %v", err)
	}
	var findingID int64
	if err := d.QueryRow(
		`INSERT INTO findings (task_id, node_id, vulnclass, name, severity, summary, evidence, worker, status)
		 VALUES ($1,$2,'rce','测试-接口-命令执行','critical','命令注入可执行任意命令','完整回显证据在案超过二十字',$3,'pending')
		 RETURNING id`, task.ID, nodeID, "worker-a").Scan(&findingID); err != nil {
		t.Fatalf("建 finding: %v", err)
	}
	id1, err := d.InsertFindingOracleRun(context.Background(), FindingOracleRun{
		FindingID: findingID, Kind: "rce", Token: "tok-1", Verdict: "pass", Assertion: "rce_echo_token", Detail: "回显命中", ElapsedMs: 120,
	})
	if err != nil || id1 <= 0 {
		t.Fatalf("落 pass 行: id=%d err=%v", id1, err)
	}
	if _, err := d.InsertFindingOracleRun(context.Background(), FindingOracleRun{
		FindingID: findingID, Kind: "rce", Token: "tok-2", Verdict: "fail", Assertion: "rce_timing",
		Detail: "计时未过", EffectPreExisted: true, ElapsedMs: 900,
	}); err != nil {
		t.Fatalf("落 fail 行: %v", err)
	}
	// 非法 verdict 被 CHECK 拒。
	if _, err := d.InsertFindingOracleRun(context.Background(), FindingOracleRun{
		FindingID: findingID, Kind: "rce", Token: "tok-3", Verdict: "maybe",
	}); err == nil {
		t.Fatal("非法 verdict 必须被 CHECK 拒绝")
	}
	// 幽灵 finding 被 FK 拒。
	if _, err := d.InsertFindingOracleRun(context.Background(), FindingOracleRun{
		FindingID: findingID + 99999, Kind: "rce", Token: "tok-4", Verdict: "pass",
	}); err == nil {
		t.Fatal("幽灵 finding 必须被 FK 拒绝")
	}
	// 历史读出：最新在前。
	runs, err := d.ListFindingOracleRuns(context.Background(), findingID, 10)
	if err != nil || len(runs) != 2 {
		t.Fatalf("应读出 2 行: %d err=%v", len(runs), err)
	}
	if runs[0].Verdict != "fail" || !runs[0].EffectPreExisted {
		t.Fatalf("最新在前且字段完整: %+v", runs[0])
	}
	if runs[1].Token != "tok-1" || runs[1].Assertion != "rce_echo_token" {
		t.Fatalf("首行字段: %+v", runs[1])
	}
}
