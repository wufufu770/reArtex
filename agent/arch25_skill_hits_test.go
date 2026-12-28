package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// arch/2.5 任务 2.5 的红→绿钉：skills/kb 匹配分阈值注入动态尾块 + 速查表稳定段零改动 +
// knowledge_cache 确定性键与租户/scope 隔离 + 失效/TTL。
//
// 决策③：速查表保留稳定段（agent/assembly.go:26、agent/skillcheatsheet.go:37），
// 只把 Top-3 命中正文放动态尾块；不得把速查表挪走打掉前缀缓存。

func arch25Corpus() []SkillCorpusDocument {
	return []SkillCorpusDocument{
		{
			Name:    "sqli",
			Title:   "sqli SQL 注入判定",
			Summary: "SQL 注入 UNION 判定要点与报错注入核验",
			Body:    "命中正文A：UNION 注入判定要点",
		},
		{
			Name:    "rce",
			Title:   "rce 命令注入检查表",
			Summary: "命令注入与反序列化验证要点",
			Body:    "命中正文E：命令注入检查表",
		},
		{
			Name:    "ssrf",
			Title:   "ssrf 出网判定要点",
			Summary: "SSRF 出网判定与内网探测检查表",
			Body:    "命中正文C：SSRF 出网判定要点",
		},
		{
			Name:    "xss",
			Title:   "xss 反射型 XSS 验证要点",
			Summary: "反射型 XSS 与 CSP 绕过核验",
			Body:    "命中正文B：反射型 XSS 验证要点",
		},
		{
			Name:    "weak",
			Title:   "weak 弱口令基线",
			Summary: "弱口令与默认凭据核查",
			Body:    "命中正文D：低分不应注入",
		},
		{
			Name:    "report",
			Title:   "report 报告骨架",
			Summary: "漏洞报告骨架与证据整理",
			Body:    "命中正文F：报告骨架",
		},
	}
}

// TestArch25SkillTopHitsThresholdInjection 钉住：真实检索/打分过阈值才注入 Top-3
// 正文进动态尾块；未过阈值为空；速查表稳定段逐字节不变。
func TestArch25SkillTopHitsThresholdInjection(t *testing.T) {
	prev := SkillTopHitsProvider
	t.Cleanup(func() { SkillTopHitsProvider = prev })

	sheet := "[Skill 速查表（按需加载：需要某专项时调 Skill 工具载入全文，不要预载）]\n- sqli：SQL 注入专项\n"
	stableSystem := "稳定系统主体" + sheet
	// 基线：无 provider 时的稳定前缀。
	SkillTopHitsProvider = nil
	baseSystem, baseBoundary, _ := systemWithCachePrefixTail(stableSystem, DeferredInfo{}, NewDynamicTail(), "\n\n当前时间：2026-01-01 00:00:00")
	baseStable := strings.Join(baseSystem[:baseBoundary], "\n\n")

	pg := openKnowledgePG(t)
	calls := 0
	loader := func(context.Context, string) []SkillCorpusDocument {
		calls++
		return arch25Corpus()
	}
	r := NewSkillKnowledgeRetriever(pg, loader)
	SkillTopHitsProvider = r.TopHits

	// 未过阈值：动态尾块应为空，稳定前缀逐字节一致。
	missTail := newDynamicTailFor(context.Background(), "worker", "完全无关的随机语句")
	if strings.TrimSpace(missTail.SkillTopHits) != "" {
		t.Fatalf("未过阈值时 Skills Top-3 动态尾块必须为空: %q", missTail.SkillTopHits)
	}
	missSystem, missBoundary, _ := systemWithCachePrefixTail(stableSystem, DeferredInfo{}, missTail, "\n\n当前时间：2026-01-01 00:00:00")
	if got := strings.Join(missSystem[:missBoundary], "\n\n"); got != baseStable {
		t.Fatalf("未过阈值时稳定前缀不得漂移:\n%s\nvs\n%s", got, baseStable)
	}
	if strings.Contains(strings.Join(missSystem[missBoundary:], "\n\n"), skillTopHitsMarker) {
		t.Fatal("未过阈值时动态尾块不应出现 Top-3 块头")
	}

	// 过阈值：Top-3 命中正文按分数降序进动态尾块；速查表仍在稳定段且逐字节不变。
	q := fmt.Sprintf("SQL 注入 UNION 判定要点 %d", time.Now().UnixNano())
	hitTail := newDynamicTailFor(context.Background(), "worker", q)
	body := hitTail.SkillTopHits
	if !strings.Contains(body, skillTopHitsMarker) || !strings.Contains(body, "命中正文A") {
		t.Fatalf("过阈值时 Top-3 命中正文应注入动态尾块: %q", body)
	}
	if strings.Contains(body, "命中正文D") || strings.Count(body, "\n- ") > SkillTopHitsMax {
		t.Fatalf("低分正文不得注入且最多 Top-3: %q", body)
	}
	hitSystem, hitBoundary, rep := systemWithCachePrefixTail(stableSystem, DeferredInfo{}, hitTail, "\n\n当前时间：2026-01-01 00:00:00")
	hitStable := strings.Join(hitSystem[:hitBoundary], "\n\n")
	hitDynamic := strings.Join(hitSystem[hitBoundary:], "\n\n")
	if hitStable != baseStable {
		t.Fatalf("命中正文污染了稳定前缀（速查表段必须逐字节不变）:\n%s\nvs\n%s", hitStable, baseStable)
	}
	if !strings.Contains(hitStable, "[Skill 速查表") || !strings.Contains(hitDynamic, "命中正文A") {
		t.Fatalf("决策③违例：速查表留稳定段、命中正文只在动态尾块: stable=%q dynamic=%q", hitStable, hitDynamic)
	}
	if !rep.Stable || len(rep.Leaks) > 0 {
		t.Fatalf("Top-3 命中正文触发前缀泄漏探针: %v", rep.Leaks)
	}
	if calls == 0 {
		t.Fatal("真实 corpus loader 必须被调用")
	}
}

// TestArch25SkillKnowledgeCacheTenantIsolationTTL 钉住 knowledge_cache 的
// 确定性键 + 租户/scope 隔离 + 命中不重检索 + 失效与 TTL。
func TestArch25SkillKnowledgeCacheTenantIsolationTTL(t *testing.T) {
	pg := openKnowledgePG(t)
	q := fmt.Sprintf("sqli SQL 注入 UNION 判定要点与报错注入核验 %d", time.Now().UnixNano()%100000)
	calls := 0
	loader := func(context.Context, string) []SkillCorpusDocument {
		calls++
		return arch25Corpus()
	}
	r := NewSkillKnowledgeRetriever(pg, loader)
	_ = pg.KnowledgeCacheInvalidateScope(db.KnowledgeScopeKB)
	t.Cleanup(func() { _ = pg.KnowledgeCacheInvalidateScope(db.KnowledgeScopeKB) })

	ctxA := WithRunInfo(context.Background(), RunInfo{TaskID: 910001})
	ctxB := WithRunInfo(context.Background(), RunInfo{TaskID: 910002})

	// A 租户/任务首轮 miss，次轮命中缓存（loader 不再被调）。
	hitsA1 := r.TopHits(ctxA, "worker", q)
	if len(hitsA1) == 0 || calls != 1 {
		t.Fatalf("首轮应真实检索: hits=%d calls=%d", len(hitsA1), calls)
	}
	hitsA2 := r.TopHits(ctxA, "worker", q)
	if calls != 1 || len(hitsA2) != len(hitsA1) || hitsA2[0].Body != hitsA1[0].Body {
		t.Fatalf("同租户同查询应命中缓存且不重检索: calls=%d a1=%v a2=%v", calls, hitsA1, hitsA2)
	}
	// B 任务 / 不同 agentKey 必须隔离，不得复用 A 的缓存。
	_ = r.TopHits(ctxB, "worker", q)
	if calls != 2 {
		t.Fatalf("不同 task 不得命中同键: calls=%d", calls)
	}
	_ = r.TopHits(ctxA, "planner", q)
	if calls != 3 {
		t.Fatalf("不同 agentKey 不得命中同键: calls=%d", calls)
	}
	// 失效走既有 KnowledgeCacheInvalidateScope：失效后 A 重新检索。
	if err := pg.KnowledgeCacheInvalidateScope(db.KnowledgeScopeKB); err != nil {
		t.Fatal(err)
	}
	_ = r.TopHits(ctxA, "worker", q)
	if calls != 4 {
		t.Fatalf("scope 失效后必须重新检索: calls=%d", calls)
	}
	// TTL：短 TTL 过期后重新检索（复用 knowledge_cache 的 expires_at 判定）。
	r.TTL = time.Second
	if err := pg.KnowledgeCachePut(
		db.KnowledgeTenantCacheKey(db.KnowledgeScopeKB, q, SkillTopHitsMax,
			db.KnowledgeTenant{TaskID: 910001, AgentKey: "worker"},
			map[string]string{"min_score": strconv.FormatFloat(SkillHitMinScore, 'f', -1, 64)}),
		db.KnowledgeScopeKB, []byte(`[]`), -time.Second); err != nil {
		t.Fatal(err)
	}
	_ = r.TopHits(ctxA, "worker", q)
	if calls != 5 {
		t.Fatalf("TTL 过期后必须重新检索: calls=%d", calls)
	}
}

// TestArch25SkillMatchScoreDeterministic 钉住打分确定性与阈值复用 db.StrategyMinRelevance。
func TestArch25SkillMatchScoreDeterministic(t *testing.T) {
	if SkillHitMinScore != db.StrategyMinRelevance {
		t.Fatalf("阈值必须复用 db.StrategyMinRelevance: %v vs %v", SkillHitMinScore, db.StrategyMinRelevance)
	}
	doc := arch25Corpus()[0]
	s1 := SkillMatchScore("SQL 注入 UNION 判定要点", doc)
	s2 := SkillMatchScore("SQL 注入 UNION 判定要点", doc)
	if s1 != s2 || s1 < SkillHitMinScore {
		t.Fatalf("打分须确定性且过阈值: %v vs %v", s1, s2)
	}
	if low := SkillMatchScore("烘焙饼干配方", doc); low >= SkillHitMinScore {
		t.Fatalf("无关查询不得过阈值: %v", low)
	}
}
