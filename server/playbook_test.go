package server

// I-02 测试（server 层）：沉淀资格门（confirmed+severity+oracle pass 缺一不可）、
// 攻击链回溯、注入块（≤3 条、playbook_id 引用、远簇不进）。

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// pbFixture：任务 + 意图--yields-->finding 节点 + confirmed finding（可选 oracle pass）。
func pbFixture(t *testing.T, pg *db.DB, severity, vulnClass string, oraclePass bool) (*db.Task, int64, int64) {
	t.Helper()
	task, err := pg.CreateTask("playbook 沉淀夹具", "验证", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	store := pg.Exploration(task.ExplorationID)
	intentID, err := store.AddIntent(map[string]any{"summary": "Probe RCE via command injection"}, 0, nil, "pb-test")
	if err != nil {
		t.Fatal(err)
	}
	nodeID, err := store.AddNode("finding", map[string]any{"vulnclass": vulnClass}, 0, "confirmed", "pb-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Link(intentID, "yields", nodeID); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(task.ID, nodeID, vulnClass, "RCE 漏洞", severity,
		"验证用 RCE finding", "evidence", "pb-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.SetFindingStatus(fid, db.FindingConfirmed); err != nil {
		t.Fatal(err)
	}
	if oraclePass {
		if _, err := pg.InsertFindingOracleRun(context.Background(), db.FindingOracleRun{
			FindingID: fid, Kind: "rce", Token: "pb-token-1", Verdict: "pass", Assertion: "echo marker",
		}); err != nil {
			t.Fatal(err)
		}
	}
	return task, fid, nodeID
}

func TestPlaybookSnapshotQualification(t *testing.T) {
	_, pg := taskHallTestServer(t)
	pb := NewPlaybook(pg)

	// ① 全资格：confirmed + critical + oracle pass ⇒ 沉淀成功、chain 可追溯。
	_, fid, _ := pbFixture(t, pg, "critical", "RCE", true)
	entry, created, err := pb.SnapshotFromFinding(context.Background(), fid)
	if err != nil {
		t.Fatal(err)
	}
	if !created || entry.ID <= 0 || entry.Severity != "critical" {
		t.Fatalf("沉淀应成功: created=%v %+v", created, entry)
	}
	if len(entry.ChainSteps) == 0 || !strings.Contains(entry.ChainSteps[0], "command injection") {
		t.Fatalf("chain_steps 应回溯到意图链: %v", entry.ChainSteps)
	}
	if entry.ValidateMark != "validate:pb-token-1:pass" {
		t.Fatalf("validate_mark 应含 oracle token: %s", entry.ValidateMark)
	}
	if entry.SourceFindingID != fid {
		t.Fatalf("来源 finding 应回填: %d", entry.SourceFindingID)
	}

	// ② 未过验证（无 oracle pass）⇒ 拒。
	_, fid2, _ := pbFixture(t, pg, "critical", "RCE", false)
	if _, _, err := pb.SnapshotFromFinding(context.Background(), fid2); err != ErrNotValidated {
		t.Fatalf("无 oracle pass 应拒: %v", err)
	}
	// ③ severity 不够（medium）⇒ 拒。
	_, fid3, _ := pbFixture(t, pg, "medium", "InfoLeak", true)
	if _, _, err := pb.SnapshotFromFinding(context.Background(), fid3); err != ErrNotValidated {
		t.Fatalf("medium 应拒: %v", err)
	}
	// ④ 未确认（pending）⇒ 拒。
	_, fid4, _ := pbFixture(t, pg, "critical", "RCE", true)
	if _, err := pg.SetFindingStatus(fid4, db.FindingPending); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pb.SnapshotFromFinding(context.Background(), fid4); err != ErrNotValidated {
		t.Fatalf("pending 应拒: %v", err)
	}
}

func TestPlaybookTopPrecedentsInjectionBlock(t *testing.T) {
	_, pg := taskHallTestServer(t)
	// 造任务 + 一条同栈资产（先建资产，取其真实特征集作同簇指纹基准）。
	task, err := pg.CreateTask("playbook 注入夹具", "验证", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	var aid int64
	if err := pg.QueryRow(`
INSERT INTO assets(type, task_ids, url, service_type, page_title, technologies)
VALUES('service', ARRAY[$1::BIGINT], 'http://x/api/login', 'http', 'Login Portal', ARRAY['nginx']::TEXT[])
RETURNING id`, task.ID).Scan(&aid); err != nil {
		t.Fatalf("造资产失败: %v", err)
	}
	pb := NewPlaybook(pg)
	feats := pb.assetFeatures(aid)
	if len(feats) == 0 {
		t.Fatal("资产特征集不应为空")
	}
	if err := pg.UpsertAssetFingerprint(aid, db.ComputeAssetSimHash(feats), feats); err != nil {
		t.Fatal(err)
	}
	assetFP := db.ComputeAssetSimHash(feats)
	// 3 条同簇 playbook（指纹=资产特征集本身，距离 0）+ 1 条远簇。
	for i, key := range []string{"pb-inj-1", "pb-inj-2", "pb-inj-3", "pb-inj-far"} {
		fp := assetFP
		if i == 3 {
			fp = ^assetFP // 逐位取反=必然远簇
			_ = i
			_ = key
		}
		if _, _, err := pg.UpsertPlaybook(&db.PlaybookEntry{
			PlaybookKey: key, Severity: "high", VulnClass: "RCE",
			ChainSteps: []string{"step-" + key}, Fingerprint: fp, SuccessCount: int64(5 - i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	e := &Engine{m: &Manager{pg: pg}}
	block := e.playbookContextBlock(task.ID)
	if block == "" {
		t.Fatal("同簇命中时应注入非空块")
	}
	if n := strings.Count(block, "playbook_id="); n > 3 {
		t.Fatalf("注入不应超过 3 条: %d", n)
	}
	if !strings.Contains(block, "playbook_id=") || !strings.Contains(block, "propose_intent") {
		t.Fatalf("块应带 playbook_id 引用与变体派发指引: %s", block)
	}
	if strings.Contains(block, "pb-inj-far") {
		t.Fatal("远簇条目不应注入")
	}
	// 无簇资产的任务 → 空块（不注入）。
	task2, err := pg.CreateTask("playbook 空簇夹具", "验证", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task2.ID) })
	if got := e.playbookContextBlock(task2.ID); got != "" {
		t.Fatalf("无资产无指纹应不注入: %s", got)
	}
}
