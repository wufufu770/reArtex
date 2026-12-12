package db

import "testing"

// B2（0.18.9）：带归属的结算 CAS——「谁认领谁结算」。
//
// 复用 intent_lease_test.go 的 newLeaseTestStore / leaseTestIntent（真库，无库自动跳过）。

// TestCompareAndSetIntentStateOwnedRejectsStaleWorker：意图被回收回 open、再被另一个
// worker 认领后，旧 worker 的「running → done」必须被拒——state 又是 running，无归属
// CAS 会命中并改写新主人的意图。
func TestCompareAndSetIntentStateOwnedRejectsStaleWorker(t *testing.T) {
	st := newLeaseTestStore(t)
	id := leaseTestIntent(t, st, "归属 CAS 意图")
	t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })

	if ok, err := st.ClaimIntent(id, "work#1"); err != nil || !ok {
		t.Fatalf("work#1 认领: ok=%v err=%v", ok, err)
	}
	// 回收器把过期的意图 CAS 回 open（调度器路径，走无归属 CAS）。
	if changed, err := st.CompareAndSetIntentState(id, "running", "open"); err != nil || !changed {
		t.Fatalf("回收回 open: changed=%v err=%v", changed, err)
	}
	// 另一个 worker 认领同一条意图：state 又是 running，claimed_by 换人。
	if ok, err := st.ClaimIntent(id, "work#2"); err != nil || !ok {
		t.Fatalf("work#2 认领: ok=%v err=%v", ok, err)
	}
	// 旧 worker 结算：必须被归属校验拒绝。
	if changed, err := st.CompareAndSetIntentStateOwned(id, "running", "done", "work#1"); err != nil || changed {
		t.Fatalf("旧 worker 的结算必须被归属校验拒绝: changed=%v err=%v", changed, err)
	}
	if got, err := st.IntentState(id); err != nil || got != "running" {
		t.Fatalf("被拒后意图必须仍是 running（新主人的），实际 %q err=%v", got, err)
	}
	// 新主人照常结算。
	if changed, err := st.CompareAndSetIntentStateOwned(id, "running", "done", "work#2"); err != nil || !changed {
		t.Fatalf("新主人结算应成功: changed=%v err=%v", changed, err)
	}
	if got, err := st.IntentState(id); err != nil || got != "done" {
		t.Fatalf("新主人结算后应为 done，实际 %q err=%v", got, err)
	}
}

// TestCompareAndSetIntentStateOwnedEmptyOwnerIsNotWildcard：空 owner 不是「不校验」——
// 它只匹配 claimed_by IS NULL 的行；有主行对空 owner 必须拒绝。
func TestCompareAndSetIntentStateOwnedEmptyOwnerIsNotWildcard(t *testing.T) {
	st := newLeaseTestStore(t)
	id := leaseTestIntent(t, st, "空 owner 意图")
	t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })

	if ok, err := st.ClaimIntent(id, "work#1"); err != nil || !ok {
		t.Fatalf("认领: ok=%v err=%v", ok, err)
	}
	if changed, err := st.CompareAndSetIntentStateOwned(id, "running", "done", ""); err != nil || changed {
		t.Fatalf("有主行对空 owner 必须拒绝: changed=%v err=%v", changed, err)
	}
	// 清掉归属（存量/未认领形态）→ 非空 owner 不命中、空 owner 命中。
	if _, err := st.db.Exec(`UPDATE exploration_nodes SET claimed_by=NULL WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.CompareAndSetIntentStateOwned(id, "running", "done", "work#1"); err != nil || changed {
		t.Fatalf("claimed_by 为 NULL 的行对非空 owner 必须拒绝: changed=%v err=%v", changed, err)
	}
	if changed, err := st.CompareAndSetIntentStateOwned(id, "running", "done", ""); err != nil || !changed {
		t.Fatalf("claimed_by 为 NULL 的行对空 owner 应命中: changed=%v err=%v", changed, err)
	}
}

// TestCompareAndSetIntentStateOwnedStillEnforcesState：归属对了但状态不对，照旧拒绝——
// 归属条件是【追加】的边界，不替代 state CAS。
func TestCompareAndSetIntentStateOwnedStillEnforcesState(t *testing.T) {
	st := newLeaseTestStore(t)
	id := leaseTestIntent(t, st, "状态边界意图")
	t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })

	if ok, err := st.ClaimIntent(id, "work#1"); err != nil || !ok {
		t.Fatalf("认领: ok=%v err=%v", ok, err)
	}
	if changed, err := st.CompareAndSetIntentStateOwned(id, "open", "done", "work#1"); err != nil || changed {
		t.Fatalf("state 不匹配必须拒绝: changed=%v err=%v", changed, err)
	}
	if got, err := st.IntentState(id); err != nil || got != "running" {
		t.Fatalf("被拒后仍应是 running，实际 %q err=%v", got, err)
	}
}
