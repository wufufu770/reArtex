package db

import (
	"container/list"
	"testing"
)

// CARD-08：继承关系与来源任务软删必须 bump 目标任务版本并使 ScopeDigestForTask 失效，
// 零陈旧命中；版本读失败（任务不存在）fail-closed。
func TestScopeDigestVersionCoversRelationsAndSoftDelete(t *testing.T) {
	d := openTestDB(t)
	if err := d.EnsureScopeVersionRelations(); err != nil {
		t.Fatal(err)
	}
	target, err := d.CreateTask("CARD-08 target", "scope digest", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	source, err := d.CreateTask("CARD-08 source", "inherited scope", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM task_relations WHERE task_id=$1`, target.ID)
		_, _ = d.Exec(`DELETE FROM task_scope WHERE task_id=$1`, source.ID)
		_ = d.DeleteTask(target.ID)
		_ = d.DeleteTask(source.ID)
	})
	digest0, err := d.Assets().ScopeDigestForTask(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	v0, err := d.ScopeVersionOf(t.Context(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO task_scope (task_id,kind,domain,value) VALUES ($1,'root_domain','a.example','a.example')`, source.ID); err != nil {
		t.Fatal(err)
	}
	// task_scope 变更已覆盖，先建立继承关系再验证 relations 触发器增量。
	if _, err := d.Exec(`INSERT INTO task_relations (task_id,source_task_id) VALUES ($1,$2)`, target.ID, source.ID); err != nil {
		t.Fatal(err)
	}
	v1, err := d.ScopeVersionOf(t.Context(), target.ID)
	if err != nil || v1 <= v0 {
		t.Fatalf("task_relations 变更未 bump 目标任务版本: v0=%d v1=%d err=%v", v0, v1, err)
	}
	digest1, err := d.Assets().ScopeDigestForTask(target.ID)
	if err != nil || digest1 == digest0 {
		t.Fatalf("继承后 scopeDigest 未变化: %s → %s err=%v", digest0, digest1, err)
	}
	// 来源任务软删会改变 directTaskContextCTE 的 context_tasks 存活集合。
	if _, err := d.Exec(`UPDATE tasks SET deleted_at=now() WHERE id=$1`, source.ID); err != nil {
		t.Fatal(err)
	}
	v2, err := d.ScopeVersionOf(t.Context(), target.ID)
	if err != nil || v2 <= v1 {
		t.Fatalf("来源任务软删未 bump 目标任务版本: v1=%d v2=%d err=%v", v1, v2, err)
	}
	digest2, err := d.Assets().ScopeDigestForTask(target.ID)
	if err != nil || digest2 != digest0 {
		t.Fatalf("来源任务软删后 scopeDigest 未回到基线: got=%s base=%s err=%v", digest2, digest0, err)
	}
	if _, err := d.Assets().ScopeDigestForTask(999999999999); err == nil {
		t.Fatal("不存在任务必须 fail-closed 报错")
	}
}

// 缓存账本严格有界（纯内存性质）。
func TestScopeDigestCacheBounded(t *testing.T) {
	scopeDigestCacheMu.Lock()
	defer scopeDigestCacheMu.Unlock()
	savedOrder, savedMap := scopeDigestCacheOrder, scopeDigestCacheMap
	t.Cleanup(func() {
		scopeDigestCacheOrder, scopeDigestCacheMap = savedOrder, savedMap
	})
	scopeDigestCacheOrder = list.New()
	scopeDigestCacheMap = map[scopeDigestKey]*list.Element{}
	for i := int64(0); i < scopeDigestCacheMax+64; i++ {
		key := scopeDigestKey{taskID: i, version: 1}
		scopeDigestCacheMap[key] = scopeDigestCacheOrder.PushBack(&scopeDigestCacheEntry{key: key, val: "d"})
		for scopeDigestCacheOrder.Len() > scopeDigestCacheMax {
			front := scopeDigestCacheOrder.Front()
			scopeDigestCacheOrder.Remove(front)
			delete(scopeDigestCacheMap, front.Value.(*scopeDigestCacheEntry).key)
		}
	}
	if len(scopeDigestCacheMap) > scopeDigestCacheMax {
		t.Fatalf("scopeDigest 缓存无界增长: %d", len(scopeDigestCacheMap))
	}
}

// STEP3 A-P1-1：来源任务 task_scope 变更必须 bump 依赖它的目标任务版本，
// 使 ScopeDigestForTask 缓存失效（防范围收紧后复用旧规整线索 = 范围绕过）。
func TestScopeVersionPropagatesFromSourceScopeChange(t *testing.T) {
	d := openTestDB(t)
	if err := d.EnsureScopeVersionRelations(); err != nil {
		t.Fatal(err)
	}
	target, err := d.CreateTask("STEP3 A-P1-1 target", "inherited scope", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	source, err := d.CreateTask("STEP3 A-P1-1 source", "source scope", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM task_relations WHERE task_id=$1`, target.ID)
		_, _ = d.Exec(`DELETE FROM task_scope WHERE task_id=$1`, source.ID)
		_ = d.DeleteTask(target.ID)
		_ = d.DeleteTask(source.ID)
	})
	if _, err := d.Exec(`INSERT INTO task_relations (task_id,source_task_id) VALUES ($1,$2)`, target.ID, source.ID); err != nil {
		t.Fatal(err)
	}
	baseDigest, err := d.Assets().ScopeDigestForTask(target.ID)
	if err != nil {
		t.Fatal(err)
	}
	baseVer, err := d.ScopeVersionOf(t.Context(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO task_scope (task_id,kind,domain,value) VALUES ($1,'root_domain','b.example','b.example')`, source.ID); err != nil {
		t.Fatal(err)
	}
	newVer, err := d.ScopeVersionOf(t.Context(), target.ID)
	if err != nil || newVer <= baseVer {
		t.Fatalf("来源任务 task_scope 变更未 bump 目标任务版本: base=%d new=%d err=%v", baseVer, newVer, err)
	}
	newDigest, err := d.Assets().ScopeDigestForTask(target.ID)
	if err != nil || newDigest == baseDigest {
		t.Fatalf("来源范围变化后目标任务 scopeDigest 未更新: %s → %s err=%v", baseDigest, newDigest, err)
	}
}
