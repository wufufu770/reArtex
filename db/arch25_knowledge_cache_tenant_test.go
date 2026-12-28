package db

import (
	"testing"
)

// arch/2.5：knowledge_cache 的确定性键必须含租户/任务/agent 维度，
// 否则 skills/kb 命中正文会跨租户共享（卡面风险：隔离只依赖敏感复核单点防线）。
func TestArch25KnowledgeTenantCacheKeyIsolation(t *testing.T) {
	q := "  SQL 注入  判定！ "
	base := KnowledgeTenant{CompanyIDs: []int64{7, 3}, TaskID: 42, AgentKey: "worker", ScopeKey: "visible-v1"}
	extra := map[string]string{"min_score": "0.20"}
	k1 := KnowledgeTenantCacheKey(KnowledgeScopeKB, q, 3, base, extra)
	k2 := KnowledgeTenantCacheKey(KnowledgeScopeKB, "sql 注入 判定", 3, base, map[string]string{"min_score": "0.20", "z": "1", "a": "2"})
	if k1 == "" || k1 != KnowledgeCacheKey(KnowledgeScopeKB, "sql 注入 判定", 3, KnowledgeTenantFilters(base, map[string]string{"min_score": "0.20"})) {
		t.Fatalf("租户键应确定性且归一化查询: %q", k1)
	}
	if k1 == k2 {
		t.Fatal("额外过滤条件不同必须不同键")
	}
	// 仅变更一个租户维度 ⇒ 必须换键（company / task / agent / scope 任一不同）。
	variants := map[string]KnowledgeTenant{
		"company":   {CompanyIDs: []int64{7, 8}, TaskID: 42, AgentKey: "worker", ScopeKey: "visible-v1"},
		"task":      {CompanyIDs: []int64{7, 3}, TaskID: 43, AgentKey: "worker", ScopeKey: "visible-v1"},
		"agent":     {CompanyIDs: []int64{7, 3}, TaskID: 42, AgentKey: "planner", ScopeKey: "visible-v1"},
		"scope":     {CompanyIDs: []int64{7, 3}, TaskID: 42, AgentKey: "worker", ScopeKey: "visible-v2"},
		"no-tenant": {},
	}
	for name, v := range variants {
		if got := KnowledgeTenantCacheKey(KnowledgeScopeKB, q, 3, v, extra); got == k1 {
			t.Fatalf("租户维度 %s 变更未改变缓存键: %q", name, got)
		}
	}
	// company 列表顺序不影响键（集合语义）。
	reordered := KnowledgeTenant{CompanyIDs: []int64{3, 7}, TaskID: 42, AgentKey: "worker", ScopeKey: "visible-v1"}
	if got := KnowledgeTenantCacheKey(KnowledgeScopeKB, q, 3, reordered, extra); got != k1 {
		t.Fatalf("company 集合顺序不应影响键: %q vs %q", got, k1)
	}
	// 调用方 filters 不得覆盖租户保留键。
	spoof := map[string]string{"min_score": "0.20", "tenant_task": "999", "tenant_agent": "other"}
	if got := KnowledgeTenantCacheKey(KnowledgeScopeKB, q, 3, base, spoof); got != k1 {
		t.Fatal("调用方 filters 不得覆盖租户保留字段")
	}
}
