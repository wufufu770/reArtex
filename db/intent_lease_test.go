package db

import (
	"errors"
	"testing"
	"time"
)

// 意图租约（D-05）。PG 用例：无库自动跳过。

func newLeaseTestStore(t *testing.T) *ExplorationStore {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	// 走 CreateTaskWithOptions（任务+探索成对建）：ExpiredLeases 的 JOIN 需要
	// tasks 行（回收器要按任务 id 唤醒 worker），纯探索行的意图会被 JOIN 滤掉。
	pt, err := d.CreateTask("lease-test", "验证意图租约", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(pt.ID) })
	return d.Exploration(pt.ExplorationID)
}

func leaseTestIntent(t *testing.T, st *ExplorationStore, text string) int64 {
	t.Helper()
	id, err := st.AddNode(KindIntent, map[string]any{"summary": text}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图失败: %v", err)
	}
	return id
}

// TestClaimIntentSetsLease：认领发租约——lease_expires_at 非空且约等于 now()+TTL。
func TestClaimIntentSetsLease(t *testing.T) {
	st := newLeaseTestStore(t)
	id := leaseTestIntent(t, st, "租约意图")
	t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })

	ok, err := st.ClaimIntent(id, "work#1")
	if err != nil || !ok {
		t.Fatalf("认领: %v %v", ok, err)
	}
	at, valid, err := st.LeaseExpiresAt(id)
	if err != nil || !valid {
		t.Fatalf("认领后应有租约: %v valid=%v err=%v", at, valid, err)
	}
	// TTL 默认 5 分钟；断言窗口 [now+4m, now+7m]（时钟偏差容忍）。
	low := time.Now().Add(4 * time.Minute)
	high := time.Now().Add(7 * time.Minute)
	if at.Before(low) || at.After(high) {
		t.Fatalf("租约应约等于 now()+5m: %v（窗口 %v~%v）", at, low, high)
	}
}

// TestRenewLeaseOwnership：持有者能续；他人不能；过期后不能。
func TestRenewLeaseOwnership(t *testing.T) {
	st := newLeaseTestStore(t)
	id := leaseTestIntent(t, st, "续租意图")
	t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })

	if _, err := st.ClaimIntent(id, "work#1"); err != nil {
		t.Fatal(err)
	}
	before, _, _ := st.LeaseExpiresAt(id)

	// 他人续租 → ErrLeaseNotHeld。
	if err := st.RenewLease(id, "work#2", time.Minute); !errors.Is(err, ErrLeaseNotHeld) {
		t.Fatalf("非持有者续租应拒绝，得到 %v", err)
	}
	// 持有者续租 → 到期时间后移。
	if err := st.RenewLease(id, "work#1", time.Minute); err != nil {
		t.Fatalf("持有者续租: %v", err)
	}
	after, _, _ := st.LeaseExpiresAt(id)
	if !after.Before(before) {
		t.Fatalf("续 1 分钟应早于原 5 分钟到期: %v → %v", before, after)
	}
}

// TestRenewLeaseLegacyNull：存量无租约行（NULL）心跳照常放行——续上即纳入管理。
func TestRenewLeaseLegacyNull(t *testing.T) {
	st := newLeaseTestStore(t)
	id := leaseTestIntent(t, st, "无租约旧行")
	t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })

	if _, err := st.ClaimIntent(id, "work#1"); err != nil {
		t.Fatal(err)
	}
	// 模拟旧行：清掉租约。
	if _, err := st.db.Exec(`UPDATE exploration_nodes SET lease_expires_at = NULL WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := st.RenewLease(id, "work#1", time.Minute); err != nil {
		t.Fatalf("NULL 租约行心跳应放行: %v", err)
	}
	if _, valid, _ := st.LeaseExpiresAt(id); !valid {
		t.Fatal("续租后应有租约")
	}
}

// TestExpiredLeasesListing：过期 running 行被列出；open 行与 NULL 租约行不参与。
func TestExpiredLeasesListing(t *testing.T) {
	st := newLeaseTestStore(t)
	expired := leaseTestIntent(t, st, "已过期在跑")
	healthy := leaseTestIntent(t, st, "健康在跑")
	clean := leaseTestIntent(t, st, "未认领")
	for _, id := range []int64{expired, healthy, clean} {
		t.Cleanup(func() { _ = st.SetNodeState(id, "deleted") })
	}

	// 健康行：认领 + 续长租约。
	if _, err := st.ClaimIntent(healthy, "work#1"); err != nil {
		t.Fatal(err)
	}
	if err := st.RenewLease(healthy, "work#1", 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	// 过期行：认领后把租约拨到过去。
	if _, err := st.ClaimIntent(expired, "work#9"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE exploration_nodes SET lease_expires_at = now() - interval '1 minute' WHERE id=$1`, expired); err != nil {
		t.Fatal(err)
	}

	list, err := st.db.ExpiredLeases(100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, lx := range list {
		if lx.IntentID == expired {
			found = true
			if lx.ExplorationID != st.expID {
				t.Fatalf("探索 id 应匹配: %+v", lx)
			}
		}
		if lx.IntentID == healthy || lx.IntentID == clean {
			t.Fatalf("健康/未认领行不应列出: %+v", lx)
		}
	}
	if !found {
		t.Fatalf("过期行未被列出（共 %d 条）", len(list))
	}
}
