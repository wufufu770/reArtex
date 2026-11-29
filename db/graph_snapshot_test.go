package db

// 图读快照（D-07-W1，0.15.145）。PG 用例：无库自动跳过（仓库通用模式）。
//
// 卡面四用例：命中 / 失效 / 单调覆盖 / 增量。权威纪律：exploration_nodes 是图
// 权威，快照只是读加速——失效语义由写驱动派生版本（SnapshotVersion =
// Σcontent_version + COUNT(*)）承载：任何写使其严格前进，planner 轮进（BumpRound）
// 不动它（无写轮次 0 查询命中的口径）。

import (
	"encoding/json"
	"testing"
)

func newGraphSnapshotTest(t *testing.T, desc, goal string) (*DB, *ExplorationStore, int64) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureGraphSnapshotSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	// 幂等：连续应用第二次不报错。
	if err := d.EnsureGraphSnapshotSchema(); err != nil {
		t.Fatalf("schema 第二次应用应幂等: %v", err)
	}
	expID, err := d.CreateExploration(desc, goal)
	if err != nil {
		t.Fatalf("建探索: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exploration(expID).StopNonTerminalIntents("test-cleanup") })
	return d, d.Exploration(expID), expID
}

// TestGraphSnapshotLoadHit：按 (task_id, version) 命中——version 未变返回正文，
// version 变了 / 无行 / 跨任务 → (nil, nil) 让调用方重算（不是错误）。
func TestGraphSnapshotLoadHit(t *testing.T) {
	_, ts, expID := newGraphSnapshotTest(t, "快照命中", "命中语义")
	body := map[string]any{"goals": []any{map[string]any{"id": 1}}, "facts": 3}
	raw, _ := json.Marshal(body)
	if err := ts.SaveSnapshot(expID, 7, raw); err != nil {
		t.Fatalf("落快照: %v", err)
	}
	got, err := ts.LoadSnapshot(expID, 7)
	if err != nil || got == nil {
		t.Fatalf("同版本应命中: %+v err=%v", got, err)
	}
	var out map[string]any
	if err := json.Unmarshal(got.Snapshot, &out); err != nil {
		t.Fatalf("快照正文应是合法 JSON: %v", err)
	}
	if out["facts"] != float64(3) {
		t.Fatalf("快照正文应原样往返，实际 %v", out)
	}
	// version 变了 → 未命中（失效语义的读取面）。
	if got, err := ts.LoadSnapshot(expID, 8); err != nil || got != nil {
		t.Fatalf("版本前进后应未命中: %+v err=%v", got, err)
	}
	// 无行任务 → 未命中。
	other, err := ts.db.CreateExploration("快照命中-他任务", "别的任务")
	if err != nil {
		t.Fatalf("建他任务探索: %v", err)
	}
	if got, err := ts.LoadSnapshot(other, 7); err != nil || got != nil {
		t.Fatalf("无行任务应未命中: %+v err=%v", got, err)
	}
	// 跨任务护栏：store 绑定 expID，传别的任务 id → 未命中（不跨任务读）。
	if got, err := ts.LoadSnapshot(other, 7); err != nil || got != nil {
		t.Fatalf("跨任务读应未命中: %+v err=%v", got, err)
	}
}

// TestGraphSnapshotInvalidation：失效语义——任何写推版本。落快照后写一条
// finding：SnapshotVersion 严格前进，旧版本命中、新版本未命中（= 必须重算）。
// planner 轮进（BumpRound）不推版本：无写轮次仍命中（0 查询口径）。
func TestGraphSnapshotInvalidation(t *testing.T) {
	_, ts, expID := newGraphSnapshotTest(t, "快照失效", "写时失效")
	v0, err := ts.SnapshotVersion()
	if err != nil {
		t.Fatalf("初版本: %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"round": 1})
	if err := ts.SaveSnapshot(expID, v0, raw); err != nil {
		t.Fatalf("落快照: %v", err)
	}
	// planner 轮进：BumpRound 不动派生版本 → 无写轮次命中。
	if _, err := ts.BumpRound(); err != nil {
		t.Fatalf("轮进: %v", err)
	}
	v0b, err := ts.SnapshotVersion()
	if err != nil {
		t.Fatalf("轮进后版本: %v", err)
	}
	if v0b != v0 {
		t.Fatalf("BumpRound 不应推派生版本（无写轮次命中口径），实际 %d → %d", v0, v0b)
	}
	if got, err := ts.LoadSnapshot(expID, v0b); err != nil || got == nil {
		t.Fatalf("无写轮进后同版本应命中: %+v err=%v", got, err)
	}
	// 写一条 finding：版本严格前进，新版本未命中（必须重算）。
	if _, err := ts.AddNode(KindFinding, map[string]any{"summary": "SQL 注入"}, 5, "confirmed", "test", nil); err != nil {
		t.Fatalf("写 finding: %v", err)
	}
	v1, err := ts.SnapshotVersion()
	if err != nil {
		t.Fatalf("写后版本: %v", err)
	}
	if v1 <= v0 {
		t.Fatalf("写必须推版本（写时失效），实际 %d → %d", v0, v1)
	}
	if got, err := ts.LoadSnapshot(expID, v1); err != nil || got != nil {
		t.Fatalf("写后新版本应未命中（触发重算）: %+v err=%v", got, err)
	}
	if got, err := ts.LoadSnapshot(expID, v0); err != nil || got == nil {
		t.Fatalf("旧版本行仍在（不删历史语义由覆盖路径定）: %+v err=%v", got, err)
	}
}

// TestGraphSnapshotSaveMonotonic：单调覆盖——version 严格更大才覆盖；同版本或
// 更旧版本写回不生效（并发重算的旧结果不回灌）。空正文拒绝；跨任务写拒绝。
func TestGraphSnapshotSaveMonotonic(t *testing.T) {
	_, ts, expID := newGraphSnapshotTest(t, "快照单调覆盖", "单调覆盖语义")
	b1, _ := json.Marshal(map[string]any{"gen": 1})
	if err := ts.SaveSnapshot(expID, 5, b1); err != nil {
		t.Fatalf("首写 v5: %v", err)
	}
	// 旧版本（3）与同版本（5）写回都不覆盖。
	b0, _ := json.Marshal(map[string]any{"gen": 0})
	if err := ts.SaveSnapshot(expID, 3, b0); err != nil {
		t.Fatalf("旧版本写回应无错（no-op 而非报错）: %v", err)
	}
	if err := ts.SaveSnapshot(expID, 5, b0); err != nil {
		t.Fatalf("同版本写回应无错（no-op）: %v", err)
	}
	got, err := ts.LoadSnapshot(expID, 5)
	if err != nil || got == nil {
		t.Fatalf("读回 v5: %+v err=%v", got, err)
	}
	var out map[string]any
	_ = json.Unmarshal(got.Snapshot, &out)
	if out["gen"] != float64(1) {
		t.Fatalf("旧/同版本写回不得覆盖，正文应仍是 gen=1，实际 %v", out)
	}
	// 更新版本（6）才覆盖。
	b2, _ := json.Marshal(map[string]any{"gen": 2})
	if err := ts.SaveSnapshot(expID, 6, b2); err != nil {
		t.Fatalf("覆盖 v6: %v", err)
	}
	got, err = ts.LoadSnapshot(expID, 6)
	if err != nil || got == nil {
		t.Fatalf("读回 v6: %+v err=%v", got, err)
	}
	_ = json.Unmarshal(got.Snapshot, &out)
	if out["gen"] != float64(2) {
		t.Fatalf("v6 应覆盖为 gen=2，实际 %v", out)
	}
	// 空正文拒绝（不写无效快照）。
	if err := ts.SaveSnapshot(expID, 7, nil); err == nil {
		t.Fatal("空快照正文应报错")
	}
	// 跨任务护栏：传别的任务 id → 报错，不落行。
	other, err := ts.db.CreateExploration("快照单调-他任务", "别的任务")
	if err != nil {
		t.Fatalf("建他任务探索: %v", err)
	}
	if err := ts.SaveSnapshot(other, 9, b2); err == nil {
		t.Fatal("跨任务写应报错")
	}
	if got, err := ts.LoadSnapshot(other, 9); err != nil || got != nil {
		t.Fatalf("跨任务写不得落行: %+v err=%v", got, err)
	}
}

// TestGraphSnapshotChangedSince：增量行——双游标（cv, id）：旧节点被 bump 走
// cv 游标、新建节点走 id 游标（AddNode 权威写路径不 bump cv——单 cv 游标会永久
// 漏新节点，故 W1 定为双游标，卡面差异说明见实现注释）。按 id 降序（与分页
// 同序）。跨任务读报错。
func TestGraphSnapshotChangedSince(t *testing.T) {
	_, ts, expID := newGraphSnapshotTest(t, "快照增量", "增量拉取语义")
	// 初始两条 finding（content_version 默认 0，AddNode 不 bump）。
	idA, err := ts.AddNode(KindFinding, map[string]any{"summary": "A"}, 5, "confirmed", "test", nil)
	if err != nil {
		t.Fatalf("写 finding A: %v", err)
	}
	idB, err := ts.AddNode(KindFinding, map[string]any{"summary": "B"}, 5, "confirmed", "test", nil)
	if err != nil {
		t.Fatalf("写 finding B: %v", err)
	}
	changed, err := ts.ChangedSince(expID, KindFinding, 0, 0)
	if err != nil {
		t.Fatalf("全量基线读: %v", err)
	}
	if len(changed) != 2 {
		t.Fatalf("基线（游标归零）应含 A/B 两条，实际 %d 条", len(changed))
	}
	// 游标顶到当前（cv=0，id=idB——id 降序第一条是 B）：无增量。
	changed, err = ts.ChangedSince(expID, KindFinding, 0, idB)
	if err != nil {
		t.Fatalf("游标顶到最新: %v", err)
	}
	if len(changed) != 0 {
		t.Fatalf("双游标顶到最新后应无增量，实际 %d 条", len(changed))
	}
	// bump A（状态迁移 content_version+1）：cv 游标 0 拉出恰 A，不含未动的 B。
	if err := ts.SetNodeState(idA, "dismissed"); err != nil {
		t.Fatalf("bump A: %v", err)
	}
	changed, err = ts.ChangedSince(expID, KindFinding, 0, idB)
	if err != nil {
		t.Fatalf("bump 后增量读: %v", err)
	}
	if len(changed) != 1 || changed[0].ID != idA {
		t.Fatalf("bump 后增量应恰含 A(#%d)，实际 %+v", idA, changed)
	}
	// 新建节点：id 游标拉出新 fact F（cv 仍 0——单 cv 游标会永久漏掉它）。
	idF, err := ts.AddNode(KindFact, map[string]any{"summary": "F"}, 5, "confirmed", "test", nil)
	if err != nil {
		t.Fatalf("写 fact F: %v", err)
	}
	changed, err = ts.ChangedSince(expID, KindFact, 0, 0)
	if err != nil {
		t.Fatalf("fact 基线读: %v", err)
	}
	if len(changed) != 1 || changed[0].ID != idF {
		t.Fatalf("fact 桶增量应恰含 F(#%d)，实际 %+v", idF, changed)
	}
	// kind 隔离：fact 的新建不影响 finding 游标的增量。
	changed, err = ts.ChangedSince(expID, KindFinding, 0, idB)
	if err != nil {
		t.Fatalf("finding 游标复检: %v", err)
	}
	if len(changed) != 1 || changed[0].ID != idA {
		t.Fatalf("finding 桶增量应仍恰含 bump 过的 A，实际 %+v", changed)
	}
	// 跨任务护栏：传别的任务 id → 报错。
	other, err := ts.db.CreateExploration("快照增量-他任务", "别的任务")
	if err != nil {
		t.Fatalf("建他任务探索: %v", err)
	}
	if _, err := ts.ChangedSince(other, KindFinding, 0, 0); err == nil {
		t.Fatal("跨任务增量读应报错")
	}
}
