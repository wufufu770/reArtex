package db

import (
	"context"
	"testing"
)

// E-03（0.15.170）增量层单测：环读出（ListActivityToolResults）+ 重验回写
// （SetFindingEvidenceStatus）。环本身（activity kind='tool_result'）与比对核心
// 是 0.15.35 交付，由 evidence 包测试钉死；这里钉的是 E-05 要消费的生命周期原语。

func TestListActivityToolResults(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	task, err := d.CreateTask("E-03 环读出", "验证 ListActivityToolResults", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	if _, err := d.Exec(`
INSERT INTO activity(exploration_id, node_id, worker, kind, tool, detail)
VALUES ($1, NULL, 'worker-a', 'tool_result', 'traffic_get', 'HTTP/1.1 200 OK 第一条工具输出'),
       ($1, NULL, 'worker-a', 'tool_result', 'traffic_get', 'HTTP/1.1 404 NOT 第二条工具输出'),
       ($1, NULL, 'worker-a', 'text', '', '非 tool_result 不进环')`, task.ExplorationID); err != nil {
		t.Fatalf("造 activity: %v", err)
	}
	outs, err := d.ListActivityToolResults(context.Background(), task.ExplorationID, 10)
	if err != nil {
		t.Fatalf("读环: %v", err)
	}
	if len(outs) != 2 {
		t.Fatalf("应只读出 2 条 tool_result: %d", len(outs))
	}
	// 最新的在前（DESC）：第二条工具输出先返回。
	if outs[0] != "HTTP/1.1 404 NOT 第二条工具输出" {
		t.Fatalf("应最新在前: %q", outs[0])
	}
	// 无任务上下文：空而非错（E-05 调度前的守卫按 fail-closed 处理）。
	empty, err := d.ListActivityToolResults(context.Background(), 0, 10)
	if err != nil || len(empty) != 0 {
		t.Fatalf("explorationID<=0 应空: %v %v", empty, err)
	}
}

func TestSetFindingEvidenceStatusLifecycle(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()
	task, err := d.CreateTask("E-03 重验回写", "验证 SetFindingEvidenceStatus", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	tsx := d.Exploration(task.ExplorationID)
	nodeID, err := tsx.AddNode(KindFinding, map[string]any{"summary": "待重验漏洞"}, 9, "pending", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 finding 节点: %v", err)
	}
	var findingID int64
	if err := d.QueryRow(
		`INSERT INTO findings (task_id, node_id, vulnclass, name, severity, summary, evidence, worker, status, evidence_status)
		 VALUES ($1,$2,'idor','测试-接口-越权','high','越权读取他人订单','完整复现证据在案',$3,'pending','na')
		 RETURNING id`, task.ID, nodeID, "worker-a").Scan(&findingID); err != nil {
		t.Fatalf("建 finding 行: %v", err)
	}
	// na → unverified → verified 全程可逆（重验生命周期）。
	for _, st := range []string{"unverified", "verified", "na", "verified"} {
		if n, err := d.SetFindingEvidenceStatus(findingID, st); err != nil || n != 1 {
			t.Fatalf("回写 %s: n=%d err=%v", st, n, err)
		}
		var got string
		if err := d.QueryRow(`SELECT evidence_status FROM findings WHERE id=$1`, findingID).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != st {
			t.Fatalf("列值应为 %s: %s", st, got)
		}
	}
	// 节点 payload 镜像同步（setFindingCol 纪律：发现 Tab 读 payload）。
	var payloadStatus string
	if err := d.QueryRow(
		`SELECT payload->>'evidence_status' FROM exploration_nodes WHERE id=$1`, nodeID).Scan(&payloadStatus); err != nil {
		t.Fatal(err)
	}
	if payloadStatus != "verified" {
		t.Fatalf("payload 镜像应为 verified: %q", payloadStatus)
	}
	// 非法值拒绝（fail-closed：未知状态会让 E-05 的门失去对照面）。
	if _, err := d.SetFindingEvidenceStatus(findingID, "maybe"); err == nil {
		t.Fatal("非法状态必须报错")
	}
	// 不存在的 finding：0 行无错（幂等回写）。
	if n, err := d.SetFindingEvidenceStatus(findingID+99999, "verified"); err != nil || n != 0 {
		t.Fatalf("不存在应 (0,nil): n=%d err=%v", n, err)
	}
}
