package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// ApplyRetestVerdict 的 DB 级单测（E-01 §4）：复测结论 → findings 状态 + 节点
// 验证态的映射与幂等纪律。验证者固定取 db.FindingRetestAgentKey="retester"，
// 与提出者（worker-a）不同人——自证断言天然满足。

func newGateVerdictFixture(t *testing.T, worker string) (*db.DB, int64, int64, int64) {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTask("E-01 复测结论回写", "验证 ApplyRetestVerdict", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	nodeID, err := d.Exploration(task.ExplorationID).AddNode(db.KindFinding,
		map[string]any{"summary": "越权读取他人订单", "confidence": "observed"}, 9, "pending", worker, nil)
	if err != nil {
		t.Fatalf("建 finding 节点: %v", err)
	}
	var findingID int64
	if err := d.QueryRow(
		`INSERT INTO findings (task_id, node_id, vulnclass, name, severity, summary, evidence, worker, status)
		 VALUES ($1,$2,'idor','测试-接口-越权','high','越权读取他人订单','完整复现证据在案（超过 20 rune 的扎实证据文本）',$3,'pending')
		 RETURNING id`, task.ID, nodeID, worker).Scan(&findingID); err != nil {
		t.Fatalf("建 finding 行: %v", err)
	}
	return d, task.ExplorationID, findingID, nodeID
}

func gateVerdictState(t *testing.T, d *db.DB, findingID, nodeID int64) (findingStatus, nodeState string) {
	t.Helper()
	if err := d.QueryRow(`SELECT status FROM findings WHERE id=$1`, findingID).Scan(&findingStatus); err != nil {
		t.Fatalf("查 finding 状态: %v", err)
	}
	if err := d.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, nodeID).Scan(&nodeState); err != nil {
		t.Fatalf("查节点状态: %v", err)
	}
	return
}

func TestApplyRetestVerdictReproducedConfirmsPair(t *testing.T) {
	d, _, findingID, nodeID := newGateVerdictFixture(t, "worker-a")
	if err := ApplyRetestVerdict(d, findingID, nodeID, "reproduced"); err != nil {
		t.Fatalf("reproduced 回写: %v", err)
	}
	status, state := gateVerdictState(t, d, findingID, nodeID)
	if status != db.FindingConfirmed || state != "confirmed" {
		t.Fatalf("reproduced 应双升 confirmed: finding=%s node=%s", status, state)
	}
	// 重放幂等：节点已结案，二次回写不报错也不改状态面。
	if err := ApplyRetestVerdict(d, findingID, nodeID, "reproduced"); err != nil {
		t.Fatalf("重放应幂等: %v", err)
	}
	if status2, state2 := gateVerdictState(t, d, findingID, nodeID); status2 != db.FindingConfirmed || state2 != "confirmed" {
		t.Fatalf("重放后状态应保持: finding=%s node=%s", status2, state2)
	}
}

func TestApplyRetestVerdictFixedMapsToFixedStatus(t *testing.T) {
	d, _, findingID, nodeID := newGateVerdictFixture(t, "worker-a")
	if err := ApplyRetestVerdict(d, findingID, nodeID, "fixed"); err != nil {
		t.Fatalf("fixed 回写: %v", err)
	}
	status, state := gateVerdictState(t, d, findingID, nodeID)
	// 仓库裁决：已修复≠误报（与 FinishFindingRetest 同口径）；节点验证态 dismissed。
	if status != db.FindingFixed || state != "dismissed" {
		t.Fatalf("fixed 应 status=fixed + node=dismissed: finding=%s node=%s", status, state)
	}
	var reason string
	if err := d.QueryRow(`SELECT COALESCE(blocked_reason,'') FROM exploration_nodes WHERE id=$1`, nodeID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason == "" {
		t.Fatal("dismissed 节点应带理由（复测判定已修复）")
	}
}

func TestApplyRetestVerdictInconclusiveNoOp(t *testing.T) {
	d, _, findingID, nodeID := newGateVerdictFixture(t, "worker-a")
	if err := ApplyRetestVerdict(d, findingID, nodeID, "inconclusive"); err != nil {
		t.Fatalf("inconclusive 应幂等 no-op: %v", err)
	}
	status, state := gateVerdictState(t, d, findingID, nodeID)
	// 仓库裁决：没法确认保持 pending 交人工，不自动降级误报。
	if status != db.FindingPending || state != "pending" {
		t.Fatalf("inconclusive 不得改状态: finding=%s node=%s", status, state)
	}
}

func TestApplyRetestVerdictRejectsBadVerdict(t *testing.T) {
	d, _, findingID, nodeID := newGateVerdictFixture(t, "worker-a")
	if err := ApplyRetestVerdict(d, findingID, nodeID, "maybe"); err == nil {
		t.Fatal("非法 verdict 必须报错")
	}
	if status, _ := gateVerdictState(t, d, findingID, nodeID); status != db.FindingPending {
		t.Fatalf("非法 verdict 不得动状态: %s", status)
	}
}
