package db_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
)

// DEDUP-1 重复上报硬闸的确定性用例：闸落在 RecordFindingTx（任务锁之后），
// key 由调用方前置算好传入，INSERT 同事务写 root_cause_key/evidence_status。

// gateBaseDSN 在包初始化时记住入口连接串：db.DSN() 读入后会把 ARTEX_PG_DSN
// 从进程环境抹掉，若同包其他用例先调了 DSN()，gateSetup 再读环境变量就会拿到
// 空串而静默跳过。派生库名与 internal/testdb.Setup("db") 一致。
var gateBaseDSN = os.Getenv("ARTEX_PG_DSN")

const gateDerivedDB = "artex_test_db"

func gateDSN(t *testing.T) string {
	t.Helper()
	if dsn := os.Getenv("ARTEX_PG_DSN"); dsn != "" {
		return dsn
	}
	if gateBaseDSN == "" {
		t.Skip("无测试库（ARTEX_PG_DSN 未设置）")
	}
	u, err := url.Parse(gateBaseDSN)
	if err != nil {
		t.Skipf("数据库配置无法解析（%v）", err)
	}
	u.Path = "/" + gateDerivedDB
	return u.String()
}

func gateSetup(t *testing.T) (*db.DB, *db.Task) {
	t.Helper()
	d, err := db.Open(gateDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	task, err := d.CreateTask("dedup gate fixture", "goal", nil, 0, 0)
	if err != nil {
		d.Close()
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() {
		_ = d.DeleteTask(task.ID)
		d.Close()
	})
	return d, task
}

func gateInput(task *db.Task, key, evidenceText string) db.RecordFindingInput {
	return db.RecordFindingInput{
		TaskID:        task.ID,
		ExplorationID: task.ExplorationID,
		IntentID:      0,
		VulnClass:     "sqli",
		Name:          "SQL 注入",
		Severity:      "high",
		Summary:       "摘要",
		Evidence:      evidenceText,
		Worker:        "worker-a",
		RootCauseKey:  key,
	}
}

func recordGate(t *testing.T, d *db.DB, task *db.Task, key, evidenceText string) (*db.RecordedFinding, error) {
	t.Helper()
	return d.Exploration(task.ExplorationID).RecordFinding(context.Background(), gateInput(task, key, evidenceText))
}

func countFindingsByKey(t *testing.T, d *db.DB, taskID int64, key string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM findings WHERE task_id=$1 AND root_cause_key=$2`, taskID, key).Scan(&n); err != nil {
		t.Fatalf("统计 finding: %v", err)
	}
	return n
}

// 1. 同任务同 key 二次上报被拒，返回已有 finding_id；库内只有一行。
func TestFindingDedupGateRejectsSameTaskSameKey(t *testing.T) {
	d, task := gateSetup(t)
	key := "rc_gate_case1"
	first, err := recordGate(t, d, task, key, "证据一：同一根因")
	if err != nil {
		t.Fatalf("首次上报应成功: %v", err)
	}
	_, err = recordGate(t, d, task, key, "证据二：同根因重复上报")
	if err == nil {
		t.Fatal("同任务同 key 第二次上报必须被拒")
	}
	if !errors.Is(err, db.ErrFindingDuplicateRootCause) {
		t.Fatalf("应命中 ErrFindingDuplicateRootCause: %v", err)
	}
	var dup *db.FindingDedupConflictError
	if !errors.As(err, &dup) {
		t.Fatalf("应返回 FindingDedupConflictError: %v", err)
	}
	if dup.ExistingFindingID != first.FindingID {
		t.Fatalf("返回的已有 finding_id=%d want %d", dup.ExistingFindingID, first.FindingID)
	}
	if n := countFindingsByKey(t, d, task.ID, key); n != 1 {
		t.Fatalf("库内应只有一行: got %d", n)
	}
}

// 2. 旧行处于死亡态（ignored / false_positive / duplicate）时放行。
func TestFindingDedupGateExemptsDeadStatuses(t *testing.T) {
	for _, status := range []string{db.FindingIgnored, db.FindingFalsePositive, db.FindingDuplicate} {
		t.Run(status, func(t *testing.T) {
			d, task := gateSetup(t)
			key := "rc_gate_dead_" + status
			first, err := recordGate(t, d, task, key, "旧 finding")
			if err != nil {
				t.Fatalf("首次上报: %v", err)
			}
			if _, err := d.Exec(`UPDATE findings SET status=$1 WHERE id=$2`, status, first.FindingID); err != nil {
				t.Fatalf("置死亡态: %v", err)
			}
			second, err := recordGate(t, d, task, key, "复核判死后重新上报")
			if err != nil {
				t.Fatalf("死亡态豁免应放行: %v", err)
			}
			if second.FindingID == first.FindingID {
				t.Fatal("应落新行")
			}
			if n := countFindingsByKey(t, d, task.ID, key); n != 2 {
				t.Fatalf("死亡态放行后应有两行: got %d", n)
			}
		})
	}
}

// 3. 不同 task_id 同 key 不拦（各落一行）。
func TestFindingDedupGateScopedToTask(t *testing.T) {
	d, taskA := gateSetup(t)
	taskB, err := d.CreateTask("dedup gate fixture B", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务 B: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(taskB.ID) })
	key := "rc_gate_cross_task"
	if _, err := recordGate(t, d, taskA, key, "任务 A 的漏洞"); err != nil {
		t.Fatalf("任务 A 上报应成功: %v", err)
	}
	if _, err := recordGate(t, d, taskB, key, "任务 B 同 key 漏洞"); err != nil {
		t.Fatalf("跨任务同 key 不应被拦: %v", err)
	}
	if n := countFindingsByKey(t, d, taskA.ID, key); n != 1 {
		t.Fatalf("任务 A 应一行: got %d", n)
	}
	if n := countFindingsByKey(t, d, taskB.ID, key); n != 1 {
		t.Fatalf("任务 B 应一行: got %d", n)
	}
}

// 4. key 为空时放行且不互相拦。
func TestFindingDedupGateEmptyKeyAllowed(t *testing.T) {
	d, task := gateSetup(t)
	if _, err := recordGate(t, d, task, "", "自由文本证据，无 URL A"); err != nil {
		t.Fatalf("空 key 首次上报应放行: %v", err)
	}
	if _, err := recordGate(t, d, task, "", "自由文本证据，无 URL B"); err != nil {
		t.Fatalf("空 key 二次上报应放行（空键不互相拦）: %v", err)
	}
	if n := countFindingsByKey(t, d, task.ID, ""); n != 2 {
		t.Fatalf("空 key 应落两行: got %d", n)
	}
}

// 5. 并发：两个 goroutine 同任务同 key 同时上报 ⇒ 只落一条，另一条被拒。
func TestFindingDedupGateConcurrentSameTaskSameKey(t *testing.T) {
	d, task := gateSetup(t)
	key := "rc_gate_concurrent"
	start := make(chan struct{})
	type result struct {
		rec *db.RecordedFinding
		err error
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rec, err := d.Exploration(task.ExplorationID).RecordFinding(context.Background(),
				gateInput(task, key, "并发上报"))
			results <- result{rec: rec, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var okCount, rejectCount int
	var firstID int64
	for res := range results {
		if res.err == nil {
			okCount++
			firstID = res.rec.FindingID
			continue
		}
		var dup *db.FindingDedupConflictError
		if !errors.As(res.err, &dup) || !errors.Is(res.err, db.ErrFindingDuplicateRootCause) {
			t.Fatalf("被拒一方的错误应为重复根因冲突: %v", res.err)
		}
		if dup.ExistingFindingID <= 0 {
			t.Fatalf("被拒一方应拿到已有 finding_id: %+v", dup)
		}
		rejectCount++
	}
	if okCount != 1 || rejectCount != 1 {
		t.Fatalf("并发同 key 应一成一拒: ok=%d reject=%d", okCount, rejectCount)
	}
	if n := countFindingsByKey(t, d, task.ID, key); n != 1 {
		t.Fatalf("并发后库内应只有一行: got %d", n)
	}
	_ = firstID
}

// 6. 委派路径（无 recorder，走 ExplorationStore.RecordFinding）同样被拦、同样写 key。
func TestFindingDedupGateDelegatedFallbackPath(t *testing.T) {
	d, task := gateSetup(t)
	url := "https://delegated.example/api/v1/item/123?sort=1"
	key := evidence.RootCauseKeyFromEvidence("sqli", "curl "+url)
	if key == "" {
		t.Fatal("URL 证据应算出非空 key")
	}
	first, err := recordGate(t, d, task, key, "curl "+url)
	if err != nil {
		t.Fatalf("委派路径首次上报: %v", err)
	}
	var storedKey string
	if err := d.QueryRow(`SELECT COALESCE(root_cause_key,'') FROM findings WHERE id=$1`, first.FindingID).Scan(&storedKey); err != nil {
		t.Fatalf("读 key: %v", err)
	}
	if storedKey != key {
		t.Fatalf("委派路径落库 key=%q want %q", storedKey, key)
	}
	// 同 key（query/变体不同）再次上报仍被挡。
	url2 := "https://delegated.example/api/v1/item/456?sort=2"
	key2 := evidence.RootCauseKeyFromEvidence("sqli", "curl "+url2)
	if key2 != key {
		t.Fatalf("变体路径应同 key: %q vs %q", key2, key)
	}
	if _, err := recordGate(t, d, task, key2, "curl "+url2); err == nil {
		t.Fatal("委派路径重复上报必须被拦")
	} else if !errors.Is(err, db.ErrFindingDuplicateRootCause) {
		t.Fatalf("应为重复根因冲突: %v", err)
	}
	if n := countFindingsByKey(t, d, task.ID, key); n != 1 {
		t.Fatalf("委派路径应只有一行: got %d", n)
	}
}

// 7. key 前置写入：证据路径（evidence.Store.Record）有 URL 证据时
// root_cause_key 非空且 evidence_status 随 INSERT 一并落库。
func TestFindingDedupGateKeyWrittenInInsert(t *testing.T) {
	d, task := gateSetup(t)
	store := evidence.New(d, nil, t.TempDir())
	url := "https://prewrite.example/api/v1/orders/9"
	evText := "curl " + url
	in := gateInput(task, "", evText)
	out, err := store.Record(context.Background(), in, nil)
	if err != nil {
		t.Fatalf("evidence.Store.Record: %v", err)
	}
	wantKey := evidence.RootCauseKeyFromEvidence("sqli", evText)
	if wantKey == "" {
		t.Fatal("URL 证据应算出非空 key")
	}
	var gotKey, gotStatus string
	if err := d.QueryRow(`SELECT COALESCE(root_cause_key,''), COALESCE(evidence_status,'') FROM findings WHERE id=$1`, out.FindingID).Scan(&gotKey, &gotStatus); err != nil {
		t.Fatalf("读落库列: %v", err)
	}
	if gotKey != wantKey {
		t.Fatalf("root_cause_key=%q want %q", gotKey, wantKey)
	}
	if gotStatus != "na" {
		t.Fatalf("无活动流时 evidence_status 应为 na: got %q", gotStatus)
	}
	// 直接调用 RecordFindingTx 验证 INSERT 内同事务写入：提交前事务内就能读到两列。
	task2, err := d.CreateTask("dedup key prewrite tx", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task2.ID) })
	tx, err := d.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	rec, err := d.RecordFindingTx(context.Background(), tx, db.RecordFindingInput{
		TaskID: task2.ID, ExplorationID: task2.ExplorationID, VulnClass: "sqli",
		Name: "n", Severity: "high", Summary: "s", Evidence: evText, Worker: "worker-a",
		RootCauseKey: wantKey, EvidenceStatus: "verified",
	}, nil)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("RecordFindingTx: %v", err)
	}
	var preKey, preStatus string
	if err := tx.QueryRow(`SELECT COALESCE(root_cause_key,''), COALESCE(evidence_status,'') FROM findings WHERE id=$1`, rec.FindingID).Scan(&preKey, &preStatus); err != nil {
		_ = tx.Rollback()
		t.Fatalf("事务内读列: %v", err)
	}
	if preKey != wantKey || preStatus != "verified" {
		_ = tx.Rollback()
		t.Fatalf("INSERT 内应写入 key/status: got %q/%q", preKey, preStatus)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// 8. 开关纪律：默认开；仅写 finding_dedup_gate=off 未确认仍拦；off+confirmed=1
// 才旁路并留审计。
func TestFindingDedupGateSwitchRequiresConfirmationAndAudits(t *testing.T) {
	d, task := gateSetup(t)
	cleanup := func() {
		_, _ = d.Exec(`DELETE FROM settings WHERE key IN ($1,$2)`,
			db.FindingDedupGateSetting, db.FindingDedupGateOffConfirmedSetting)
	}
	cleanup()
	t.Cleanup(cleanup)
	key := "rc_gate_switch"
	first, err := recordGate(t, d, task, key, "首次上报")
	if err != nil {
		t.Fatalf("首次上报: %v", err)
	}
	if err := d.SetSetting(db.FindingDedupGateSetting, "off"); err != nil {
		t.Fatalf("写开关: %v", err)
	}
	if _, err := recordGate(t, d, task, key, "未确认 off 仍应拦住"); !errors.Is(err, db.ErrFindingDuplicateRootCause) {
		t.Fatalf("未确认的 off 不得关闭闸: %v", err)
	}
	if err := d.SetSetting(db.FindingDedupGateOffConfirmedSetting, "1"); err != nil {
		t.Fatalf("写确认标记: %v", err)
	}
	if _, err := recordGate(t, d, task, key, "显式确认后旁路放行"); err != nil {
		t.Fatalf("off+confirmed 应放行: %v", err)
	}
	if n := countFindingsByKey(t, d, task.ID, key); n != 2 {
		t.Fatalf("旁路放行后应两行: got %d", n)
	}
	var auditCount int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events WHERE action='finding_dedup_gate_bypassed' AND (payload::jsonb->>'task_id')::bigint=$1`, task.ID).Scan(&auditCount); err != nil {
		t.Fatalf("读旁路审计: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("旁路放行应留 1 条审计: got %d", auditCount)
	}
	var payloadExists bool
	if err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM audit_events WHERE action='finding_dedup_gate_bypassed' AND (payload::jsonb->>'existing_finding_id')::bigint=$1)`, first.FindingID).Scan(&payloadExists); err != nil {
		t.Fatalf("读审计 payload: %v", err)
	}
	if !payloadExists {
		t.Fatal("旁路审计应带已有 finding_id")
	}
}

// 9. 旧 finding 节点验证态已 dismissed（findings.status 仍为 pending）⇒ 同根因
// 新上报必须放行。这是本卡核心缺陷：dismissed 是终局裁决，但 ValidateFinding
// 只改 exploration_nodes.state，不改 findings.status，旧硬闸只查 findings.status。
func TestFindingDedupGateExemptsDismissedNode(t *testing.T) {
	d, task := gateSetup(t)
	key := "rc_gate_dismissed_node"
	first, err := recordGate(t, d, task, key, "被验证驳回的旧 finding")
	if err != nil {
		t.Fatalf("首次上报: %v", err)
	}
	if first.NodeID <= 0 {
		t.Fatalf("finding 应带节点 id: %+v", first)
	}
	var kind, state, status string
	if err := d.QueryRow(`SELECT n.kind, n.state, f.status
FROM findings f JOIN exploration_nodes n ON n.id=f.node_id WHERE f.id=$1`, first.FindingID).
		Scan(&kind, &state, &status); err != nil {
		t.Fatalf("读旧记录状态: %v", err)
	}
	if kind != db.KindFinding || state != "pending" || status != "pending" {
		t.Fatalf("夹具应为 finding 节点 pending + findings.status=pending: kind=%s state=%s status=%s", kind, state, status)
	}
	if _, err := d.Exec(`UPDATE exploration_nodes SET state='dismissed' WHERE id=$1`, first.NodeID); err != nil {
		t.Fatalf("置节点 dismissed: %v", err)
	}
	if err := d.QueryRow(`SELECT f.status FROM findings f WHERE f.id=$1`, first.FindingID).Scan(&status); err != nil {
		t.Fatalf("读 findings.status: %v", err)
	}
	if status != "pending" {
		t.Fatalf("findings.status 应保持 pending（模拟 ValidateFinding 只改节点态）: got %s", status)
	}
	second, err := recordGate(t, d, task, key, "驳回后重新上报同根因")
	if err != nil {
		t.Fatalf("节点 dismissed 的同根因旧记录不得再拦截新上报: %v", err)
	}
	if second.FindingID == first.FindingID {
		t.Fatal("应落新行")
	}
	if n := countFindingsByKey(t, d, task.ID, key); n != 2 {
		t.Fatalf("dismissed 豁免后应有两行: got %d", n)
	}
}

// 10. 字面量 findings.status='dismissed' 同样豁免（防御性：该列无 DB CHECK）。
func TestFindingDedupGateExemptsDismissedStatusLiteral(t *testing.T) {
	d, task := gateSetup(t)
	key := "rc_gate_dismissed_status"
	first, err := recordGate(t, d, task, key, "历史/手写 status=dismissed 旧 finding")
	if err != nil {
		t.Fatalf("首次上报: %v", err)
	}
	if _, err := d.Exec(`UPDATE findings SET status='dismissed' WHERE id=$1`, first.FindingID); err != nil {
		t.Fatalf("置 status=dismissed: %v", err)
	}
	second, err := recordGate(t, d, task, key, "status=dismissed 后重新上报")
	if err != nil {
		t.Fatalf("status=dismissed 应豁免: %v", err)
	}
	if second.FindingID == first.FindingID {
		t.Fatal("应落新行")
	}
}

// 11. 旧节点仍 pending/confirmed ⇒ 同根因新上报仍被拒，且冲突错误带上旧记录的
// findings.status 与节点验证态（供拒绝文案区分活记录/豁免记录）。
func TestFindingDedupGateConflictErrorCarriesExistingState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		nodeState string
	}{
		{name: "pending", nodeState: "pending"},
		{name: "confirmed", nodeState: "confirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, task := gateSetup(t)
			key := "rc_gate_state_" + tc.name
			first, err := recordGate(t, d, task, key, "仍有效的旧 finding")
			if err != nil {
				t.Fatalf("首次上报: %v", err)
			}
			if tc.nodeState != "pending" {
				if _, err := d.Exec(`UPDATE exploration_nodes SET state=$1 WHERE id=$2`, tc.nodeState, first.NodeID); err != nil {
					t.Fatalf("置节点状态 %s: %v", tc.nodeState, err)
				}
			}
			_, err = recordGate(t, d, task, key, "同根因重复上报")
			if err == nil {
				t.Fatalf("旧记录节点 %s 时必须仍被拒", tc.nodeState)
			}
			if !errors.Is(err, db.ErrFindingDuplicateRootCause) {
				t.Fatalf("应命中 ErrFindingDuplicateRootCause: %v", err)
			}
			var dup *db.FindingDedupConflictError
			if !errors.As(err, &dup) {
				t.Fatalf("应返回 FindingDedupConflictError: %v", err)
			}
			if dup.ExistingFindingID != first.FindingID {
				t.Fatalf("ExistingFindingID=%d want %d", dup.ExistingFindingID, first.FindingID)
			}
			if dup.ExistingStatus != "pending" {
				t.Fatalf("ExistingStatus=%q want pending", dup.ExistingStatus)
			}
			if dup.ExistingNodeState != tc.nodeState {
				t.Fatalf("ExistingNodeState=%q want %q", dup.ExistingNodeState, tc.nodeState)
			}
		})
	}
}

// 12. node_id IS NULL 的旧行（AddFinding(..., nodeID=0, ...) 形态）：NOT EXISTS
// 不得把 NULL node_id 误当成缺席/豁免——仍按活行拦截，行为与改动前一致。
func TestFindingDedupGateNullNodeIDStillBlocks(t *testing.T) {
	d, task := gateSetup(t)
	key := "rc_gate_null_node"
	id, err := d.AddFinding(task.ID, 0, "sqli", "NULL 节点旧 finding", "high",
		"摘要", "证据", "worker-a", nil)
	if err != nil {
		t.Fatalf("AddFinding: %v", err)
	}
	if _, err := d.Exec(`UPDATE findings SET root_cause_key=$1 WHERE id=$2`, key, id); err != nil {
		t.Fatalf("写 root_cause_key: %v", err)
	}
	_, err = recordGate(t, d, task, key, "同根因重复上报")
	if err == nil {
		t.Fatal("node_id IS NULL 的活旧行仍必须拦截")
	}
	if !errors.Is(err, db.ErrFindingDuplicateRootCause) {
		t.Fatalf("应命中 ErrFindingDuplicateRootCause: %v", err)
	}
	var dup *db.FindingDedupConflictError
	if !errors.As(err, &dup) {
		t.Fatalf("应返回 FindingDedupConflictError: %v", err)
	}
	if dup.ExistingFindingID != id {
		t.Fatalf("ExistingFindingID=%d want %d", dup.ExistingFindingID, id)
	}
	if dup.ExistingStatus != "pending" || dup.ExistingNodeState != "" {
		t.Fatalf("NULL 节点旧行应报 status=pending/nodeState=\"\": got %q/%q", dup.ExistingStatus, dup.ExistingNodeState)
	}
}

// 13. 不同 key 不误杀（同任务同 host 不同 vulnclass/路径归类不同 key）。
func TestFindingDedupGateDifferentKeysAllowed(t *testing.T) {
	d, task := gateSetup(t)
	k1 := evidence.RootCauseKey("sqli", "https://k.example/api/a")
	k2 := evidence.RootCauseKey("xss", "https://k.example/api/a")
	if k1 == k2 || strings.EqualFold(k1, k2) {
		t.Fatal("夹具要求不同 vulnclass 产生不同 key")
	}
	if _, err := recordGate(t, d, task, k1, "sqli 证据"); err != nil {
		t.Fatalf("key1 上报: %v", err)
	}
	if _, err := recordGate(t, d, task, k2, "xss 证据"); err != nil {
		t.Fatalf("不同 key 不应被拦: %v", err)
	}
}
