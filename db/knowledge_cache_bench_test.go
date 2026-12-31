package db

import (
	"testing"
)

// knowledge_cache 键计算基线（优化#12）：KnowledgeCacheKey 在每次检索前都要
// 归一化查询文本 + 排序过滤条件 + SHA-256；带租户维度时还要多拼四个保留字段。
// 这些是纯函数，不碰数据库，因此本文件在任何环境（含无 PG 的本机）都能跑。
//
// 纪律：只给对比基准，不内置阈值断言。

var knowledgeCacheBenchFilters = map[string]string{
	"kind":     "goal",
	"status":   "active",
	"category": "recon",
	"severity": "high",
}

func BenchmarkNormalizeKnowledgeQuery(b *testing.B) {
	q := "  目标：/api/v1/items  存在未授权读取？  "
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = normalizeKnowledgeQuery(q)
	}
}

func BenchmarkSortedFilters(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = sortedFilters(knowledgeCacheBenchFilters)
	}
}

func BenchmarkKnowledgeCacheKey(b *testing.B) {
	q := "目标：/api/v1/items 存在未授权读取"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = KnowledgeCacheKey(KnowledgeScopeStrategy, q, 20, knowledgeCacheBenchFilters)
	}
}

func BenchmarkKnowledgeTenantFilters(b *testing.B) {
	tenant := KnowledgeTenant{
		CompanyIDs: []int64{7, 3, 11, 3},
		TaskID:     42,
		AgentKey:   "worker",
		ScopeKey:   "skills-fp-9c1a",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = KnowledgeTenantFilters(tenant, knowledgeCacheBenchFilters)
	}
}

func BenchmarkKnowledgeTenantCacheKey(b *testing.B) {
	tenant := KnowledgeTenant{
		CompanyIDs: []int64{7, 3, 11, 3},
		TaskID:     42,
		AgentKey:   "worker",
		ScopeKey:   "skills-fp-9c1a",
	}
	q := "目标：/api/v1/items 存在未授权读取"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = KnowledgeTenantCacheKey(KnowledgeScopeKB, q, 20, tenant, knowledgeCacheBenchFilters)
	}
}
