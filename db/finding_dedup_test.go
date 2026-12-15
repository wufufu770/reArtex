package db

import (
	"context"
	"errors"
	"testing"
)

// E-04 人工合并原语测试：0.15.35「自动标记，不自动合并」的执行面——合并只经
// 操作者显式调用，守卫 fail-closed，台账/审计完整。
func dedupSetup(t *testing.T) (*DB, int64) {
	t.Helper()
	d, _, _ := testSetup(t)
	task, err := d.CreateTask("dedup fixture", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	return d, task.ID
}

func seedDedupFinding(t *testing.T, d *DB, taskID int64, key, severity string) int64 {
	t.Helper()
	id, err := d.AddFinding(taskID, 0, "SQL注入", "测试-"+severity, severity,
		"去重夹具 finding", "夹具证据：请求与响应全文已捕获于流量证据", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 finding: %v", err)
	}
	if key != "" {
		if _, err := d.Exec(`UPDATE findings SET root_cause_key=$1 WHERE id=$2`, key, id); err != nil {
			t.Fatalf("标记 root_cause_key: %v", err)
		}
	}
	return id
}

func TestMergeFindingIntoParentHappyPath(t *testing.T) {
	d, taskID := dedupSetup(t)
	ctx := context.Background()
	key := "rc_fixture"
	p := seedDedupFinding(t, d, taskID, key, "high")
	c1 := seedDedupFinding(t, d, taskID, key, "high")
	c2 := seedDedupFinding(t, d, taskID, key, "high")

	locs, count, err := d.MergeFindingIntoParent(ctx, c1, p, "operator-a", "https://h/a?id=1", "https://h/a", false)
	if err != nil {
		t.Fatalf("合并 c1: %v", err)
	}
	if count != 1 || len(locs) != 2 {
		t.Fatalf("首次合并后应有父+子两条位置、merge_count=1: got %d/%d", len(locs), count)
	}
	if _, _, err := d.MergeFindingIntoParent(ctx, c2, p, "operator-a", "https://h/a?id=2", "", false); err != nil {
		t.Fatalf("合并 c2: %v", err)
	}

	view, err := d.GetFindingMergeView(ctx, p)
	if err != nil {
		t.Fatalf("读合并视图: %v", err)
	}
	// 卡面验收：3 条同根因上报合并后 affected_locations 长度 3（父自己+两个子）、
	// merge_count=2，子状态 duplicate 且指回父。
	if view.MergeCount != 2 || len(view.AffectedLocations) != 3 {
		t.Fatalf("父账本应为 3 位置/2 次: got %d/%d", len(view.AffectedLocations), view.MergeCount)
	}
	if len(view.Children) != 2 {
		t.Fatalf("父应有 2 条子记录: got %d", len(view.Children))
	}
	for _, cid := range []int64{c1, c2} {
		var status string
		var parentID int64
		if err := d.QueryRow(`SELECT status, COALESCE(parent_finding_id,0) FROM findings WHERE id=$1`, cid).
			Scan(&status, &parentID); err != nil {
			t.Fatalf("读子 %d: %v", cid, err)
		}
		if status != FindingDuplicate || parentID != p {
			t.Fatalf("子 %d 应为 duplicate→%d: got %s→%d", cid, p, status, parentID)
		}
	}
	// 跨任务来源标注：位置行带 task_id。
	if view.AffectedLocations[0].TaskID == nil || *view.AffectedLocations[0].TaskID != taskID {
		t.Fatal("位置行应带来源任务 id")
	}
	// 重复合并幂等拒绝。
	if _, _, err := d.MergeFindingIntoParent(ctx, c1, p, "operator-a", "", "", false); !errors.Is(err, ErrDedupAlreadyMerged) {
		t.Fatalf("重复合并应 ErrDedupAlreadyMerged: %v", err)
	}
	// 审计：两次合并两条 finding_merged 痕。
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events WHERE action='finding_merged'`).Scan(&n); err != nil {
		t.Fatalf("读审计: %v", err)
	}
	if n != 2 {
		t.Fatalf("应有 2 条 finding_merged 审计: got %d", n)
	}
}

func TestMergeFindingGuardsFailClosed(t *testing.T) {
	d, taskID := dedupSetup(t)
	ctx := context.Background()

	p := seedDedupFinding(t, d, taskID, "rc_guard", "critical")
	other := seedDedupFinding(t, d, taskID, "rc_other", "critical")
	nokey := seedDedupFinding(t, d, taskID, "", "high")
	low := seedDedupFinding(t, d, taskID, "rc_guard", "low")
	mergeC1 := seedDedupFinding(t, d, taskID, "rc_guard", "critical")
	if _, _, err := d.MergeFindingIntoParent(ctx, mergeC1, p, "op", "", "", false); err != nil {
		t.Fatalf("前置合并: %v", err)
	}

	if _, _, err := d.MergeFindingIntoParent(ctx, p, p, "op", "", "", false); !errors.Is(err, ErrDedupSelfMerge) {
		t.Fatalf("自并应拒绝: %v", err)
	}
	if _, _, err := d.MergeFindingIntoParent(ctx, other, p, "op", "", "", false); !errors.Is(err, ErrDedupKeyMismatch) {
		t.Fatalf("key 不一致应拒绝: %v", err)
	}
	if _, _, err := d.MergeFindingIntoParent(ctx, nokey, p, "op", "", "", false); !errors.Is(err, ErrDedupEmptyKey) {
		t.Fatalf("空 key 应拒绝: %v", err)
	}
	if _, _, err := d.MergeFindingIntoParent(ctx, low, p, "op", "", "", false); !errors.Is(err, ErrDedupSeverityConflict) {
		t.Fatalf("严重度冲突应拒绝: %v", err)
	}
	// 显式 override（卡面「转人工」的落点：人确认同根因才许并，override 留审计）。
	if _, _, err := d.MergeFindingIntoParent(ctx, low, p, "op", "", "", true); err != nil {
		t.Fatalf("override 合并应成功: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events WHERE action='finding_merged'
	 AND (payload::jsonb->>'severity_conflict_override')::boolean`).Scan(&n); err != nil {
		t.Fatalf("读 override 审计: %v", err)
	}
	if n != 1 {
		t.Fatalf("override 应留审计痕: got %d", n)
	}
	// 链式合并拒绝：把已是 duplicate 的父当子。
	if _, _, err := d.MergeFindingIntoParent(ctx, p, mergeC1, "op", "", "", false); !errors.Is(err, ErrDedupParentIsChild) {
		t.Fatalf("父自身是 duplicate 应拒绝链式: %v", err)
	}
	// 子视角的合并视图。
	view, err := d.GetFindingMergeView(ctx, mergeC1)
	if err != nil {
		t.Fatalf("读子视图: %v", err)
	}
	if !view.IsDuplicate || view.ParentFindingID != p {
		t.Fatalf("子视图应 is_duplicate + 父指针: %+v", view)
	}
}

func TestListDedupCandidates(t *testing.T) {
	d, taskA := dedupSetup(t)
	ctx := context.Background()
	taskBrow, err := d.CreateTask("dedup fixture B", "goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务 B: %v", err)
	}
	taskB := taskBrow.ID
	// 组 1：任务 A 内同 key 三条（严重度混合 → 冲突标志）。
	seedDedupFinding(t, d, taskA, "rc_g1", "high")
	seedDedupFinding(t, d, taskA, "rc_g1", "high")
	seedDedupFinding(t, d, taskA, "rc_g1", "low")
	// 组 2：跨任务同 key（A+B → cross_task 标志）。
	seedDedupFinding(t, d, taskA, "rc_g2", "medium")
	seedDedupFinding(t, d, taskB, "rc_g2", "medium")
	// 噪声：无标记/孤立 key/死亡状态不进候选。
	seedDedupFinding(t, d, taskA, "", "high")
	seedDedupFinding(t, d, taskA, "rc_solo", "high")
	dead := seedDedupFinding(t, d, taskA, "rc_dead", "high")
	if _, err := d.Exec(`UPDATE findings SET status='ignored' WHERE id=$1`, dead); err != nil {
		t.Fatalf("置 ignored: %v", err)
	}

	groups, err := d.ListDedupCandidates(ctx, 0, 0)
	if err != nil {
		t.Fatalf("列候选: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("应恰有 2 组候选: got %d: %+v", len(groups), groups)
	}
	byKey := map[string]DedupCandidateGroup{}
	for _, g := range groups {
		byKey[g.RootCauseKey] = g
	}
	g1 := byKey["rc_g1"]
	if g1.Count != 3 || !g1.SeverityConflict || g1.CrossTask {
		t.Fatalf("rc_g1 应 3 条/冲突/非跨任务: %+v", g1)
	}
	g2 := byKey["rc_g2"]
	if g2.Count != 2 || g2.SeverityConflict || !g2.CrossTask {
		t.Fatalf("rc_g2 应 2 条/非冲突/跨任务: %+v", g2)
	}
	// 任务过滤：只看任务 B → 只剩 rc_g2。
	onlyB, err := d.ListDedupCandidates(ctx, taskB, 0)
	if err != nil {
		t.Fatalf("按任务列候选: %v", err)
	}
	if len(onlyB) != 1 || onlyB[0].RootCauseKey != "rc_g2" {
		t.Fatalf("任务 B 应只看到 rc_g2: %+v", onlyB)
	}
	// 合并后组消失（子退出候选、父单条不成组）。
	p := byKey["rc_g2"].Members[0].FindingID
	c := byKey["rc_g2"].Members[1].FindingID
	if _, _, err := d.MergeFindingIntoParent(ctx, c, p, "op", "", "", false); err != nil {
		t.Fatalf("合并: %v", err)
	}
	after, err := d.ListDedupCandidates(ctx, 0, 0)
	if err != nil {
		t.Fatalf("再列候选: %v", err)
	}
	if len(after) != 1 || after[0].RootCauseKey != "rc_g1" {
		t.Fatalf("合并后 rc_g2 组应消失: %+v", after)
	}
}

func TestListDedupCandidatesExcludesDismissedNode(t *testing.T) {
	d, taskID := dedupSetup(t)
	ctx := context.Background()
	if err := d.EnsureFindingValidationSchema(); err != nil {
		t.Fatalf("应用 finding 验证 schema: %v", err)
	}
	var expID int64
	if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, taskID).Scan(&expID); err != nil {
		t.Fatalf("读 exploration_id: %v", err)
	}
	key := "rc_dismissed_candidate"
	// 旧记录带真实 finding 节点，随后置节点 dismissed（findings.status 保持 pending）。
	rec, err := d.Exploration(expID).RecordFinding(ctx, RecordFindingInput{
		TaskID: taskID, ExplorationID: expID, VulnClass: "sqli", Name: "已驳回 finding",
		Severity: "high", Summary: "摘要", Evidence: "证据", Worker: "worker-a",
		RootCauseKey: key,
	})
	if err != nil {
		t.Fatalf("登记带节点 finding: %v", err)
	}
	if _, err := d.Exec(`UPDATE exploration_nodes SET state='dismissed' WHERE id=$1`, rec.NodeID); err != nil {
		t.Fatalf("置节点 dismissed: %v", err)
	}
	// 一条 NULL node_id 的活记录：dismissed 行不算数，单条不成组。
	seedDedupFinding(t, d, taskID, key, "high")
	groups, err := d.ListDedupCandidates(ctx, 0, 0)
	if err != nil {
		t.Fatalf("列候选: %v", err)
	}
	for _, g := range groups {
		if g.RootCauseKey == key {
			t.Fatalf("节点 dismissed 的行不应凑成候选组: %+v", g)
		}
	}
	// 再补一条 NULL node_id 活记录 ⇒ 组出现，成员只含两条活记录（NULL node_id 不被误杀）。
	active2 := seedDedupFinding(t, d, taskID, key, "high")
	groups, err = d.ListDedupCandidates(ctx, 0, 0)
	if err != nil {
		t.Fatalf("再列候选: %v", err)
	}
	var got *DedupCandidateGroup
	for i := range groups {
		if groups[i].RootCauseKey == key {
			got = &groups[i]
			break
		}
	}
	if got == nil {
		t.Fatal("两条 NULL node_id 活记录应组成候选组")
	}
	if got.Count != 2 || len(got.Members) != 2 {
		t.Fatalf("候选组应只含 2 条活记录: count=%d members=%d", got.Count, len(got.Members))
	}
	for _, m := range got.Members {
		if m.FindingID == rec.FindingID {
			t.Fatalf("dismissed 节点行 %d 不得出现在候选成员里: %+v", rec.FindingID, got.Members)
		}
	}
	foundActive2 := false
	for _, m := range got.Members {
		if m.FindingID == active2 {
			foundActive2 = true
		}
	}
	if !foundActive2 {
		t.Fatalf("NULL node_id 活记录 %d 不应被 NOT EXISTS 误杀: %+v", active2, got.Members)
	}
}
