package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"sort"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// arch14Tool 是用于钉「schema 并入 prefixHash」的最小 CoreTool 夹具：
// 名称相同但 Description/InputSchema 可变，用来证明仅按工具名哈希会漏判漂移。
type arch14Tool struct {
	name   string
	desc   string
	schema map[string]any
}

func (t arch14Tool) Name() string                           { return t.name }
func (t arch14Tool) Description() string                    { return t.desc }
func (t arch14Tool) Prompt() string                         { return "" }
func (t arch14Tool) InputSchema() map[string]any            { return t.schema }
func (t arch14Tool) IsReadOnly(json.RawMessage) bool        { return true }
func (t arch14Tool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (t arch14Tool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Decision{}
}
func (t arch14Tool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	return actool.Result{}, nil
}

func arch14ToolNames(tools []actool.CoreTool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name())
	}
	return out
}

// TestArch14CoreToolsCanonicalLexicographic 钉死任务 1.4 ①：
// 同任务内工具数组顺序固定（字典序核心工具 + deferred 名单固定），
// promoteEdgeTools 不再按本轮消息把 edge_* 前置重排。
func TestArch14CoreToolsCanonicalLexicographic(t *testing.T) {
	tools := []actool.CoreTool{
		arch14Tool{name: "Write"},
		arch14Tool{name: "edge_probe"},
		arch14Tool{name: "Bash"},
		arch14Tool{name: "Read"},
		arch14Tool{name: "edge_scan"},
	}
	a := promoteEdgeTools(tools)
	b := promoteEdgeTools([]actool.CoreTool{tools[4], tools[1], tools[3], tools[2], tools[0]})
	want := []string{"Bash", "Read", "Write", "edge_probe", "edge_scan"}
	gotA, gotB := arch14ToolNames(a), arch14ToolNames(b)
	for i, w := range want {
		if gotA[i] != w || gotB[i] != w {
			t.Fatalf("promoteEdgeTools 顺序漂移: gotA=%v gotB=%v want=%v", gotA, gotB, want)
		}
	}
	if names := arch14ToolNames(canonicalCoreTools(tools)); strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("canonicalCoreTools 非字典序: %v", names)
	}
	// 输入切片不被原地改写。
	if tools[0].Name() != "Write" {
		t.Fatal("canonical 排序不得原地改动调用方切片")
	}
}

// TestArch14PrefixHashIncludesCanonicalSchema 钉死任务 1.4 ②/③：
// prefixHash = sha256(system_prompt + canonical_core_tools_schema)，
// 同工具名但 schema 变化必改变 prefixHash；动态尾块变化不得影响 prefixHash。
func TestArch14PrefixHashIncludesCanonicalSchema(t *testing.T) {
	stable := []string{"稳定系统主体", "全局 MCP 块"}
	deferred := []string{"mcp__x__b", "mcp__x__a"}
	v1 := []actool.CoreTool{
		arch14Tool{name: "Read", desc: "读文件", schema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}},
		arch14Tool{name: "Bash", desc: "执行命令", schema: map[string]any{"type": "object"}},
	}
	v2 := []actool.CoreTool{
		arch14Tool{name: "Read", desc: "读文件", schema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}}}},
		arch14Tool{name: "Bash", desc: "执行命令", schema: map[string]any{"type": "object"}},
	}
	v1Shuffled := []actool.CoreTool{v1[1], v1[0]}

	h1 := prefixHashWithSchema(stable, v1, deferred)
	if h1 == "" || h1 != prefixHashWithSchema(stable, v1Shuffled, []string{"mcp__x__a", "mcp__x__b"}) {
		t.Fatal("同 schema 集合任意输入顺序/名单升序必须得到同一 prefixHash")
	}
	h2 := prefixHashWithSchema(stable, v2, deferred)
	if h1 == h2 {
		t.Fatal("仅改 InputSchema（工具名完全相同）必须改变 prefixHash，不得只按工具名哈希")
	}
	h3 := prefixHashWithSchema(stable, v1, []string{"mcp__x__a"})
	if h1 == h3 {
		t.Fatal("deferred 名单变化必须反映到 prefixHash")
	}
	// 动态尾块不影响稳定前缀 hash。
	repA := cachePrefixStability(stable, []string{"当前时间：2026-01-01 00:00:00 CST"})
	repB := cachePrefixStability(stable, []string{"【skills/kb Top-3 命中正文】不同轮命中"})
	sigA := prefixObservationFor(transcript.WithSessionID(context.Background(), "arch14-schema-"+t.Name()), "chat", repA, &agentcore.Options{Tools: v1, DeferredTools: deferred}, "")
	sigB := prefixObservationFor(context.Background(), "chat", repB, &agentcore.Options{Tools: v1, DeferredTools: deferred}, "")
	if sigA.PrefixFingerprint != h1 || sigB.PrefixFingerprint != h1 {
		t.Fatalf("观测的 PrefixFingerprint 必须为含 schema 的 prefixHash: A=%s B=%s want=%s", sigA.PrefixFingerprint, sigB.PrefixFingerprint, h1)
	}
}

// TestArch14SchemaDriftWarnAndCount 钉死任务 1.4 ③（漂移阈值 ≥1 即 WARN + 计数）：
// 同任务/会话内仅改 schema（工具名与 system 均不变）⇒ 立即 WARN、
// 归因 toolset_change、可通过 llmrec 白名单并记进漂移计数（供 llm_prefix_usage 旁写）。
func TestArch14SchemaDriftWarnAndCount(t *testing.T) {
	key := "arch14-drift-" + t.Name()
	resetPrefixDriftTracker()
	defer resetPrefixDriftTracker()
	stable := []string{"稳定系统主体"}
	deferred := []string{"mcp__x__a"}
	v1 := []actool.CoreTool{arch14Tool{name: "Read", desc: "v1", schema: map[string]any{"type": "object"}}}
	v2 := []actool.CoreTool{arch14Tool{name: "Read", desc: "v1", schema: map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}}}}

	var buf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(origOut)

	ctx := transcript.WithSessionID(context.Background(), key)
	rep := cachePrefixStability(stable, nil)
	obs1 := prefixObservationFor(ctx, "worker", rep, &agentcore.Options{Tools: v1, DeferredTools: deferred}, "")
	obs2 := prefixObservationFor(ctx, "worker", rep, &agentcore.Options{Tools: v2, DeferredTools: deferred}, "")

	if obs1.InvalidationReason != db.PrefixInvalidationUnobserved {
		t.Fatalf("首轮应无归因，得到 %q", obs1.InvalidationReason)
	}
	if obs2.InvalidationReason != llmrec.PrefixInvalidationToolset {
		t.Fatalf("schema 漂移必须归因 toolset_change，得到 %q", obs2.InvalidationReason)
	}
	if obs1.PrefixFingerprint == obs2.PrefixFingerprint {
		t.Fatal("schema 漂移未改变 PrefixFingerprint")
	}
	if normalized := llmrec.NormalizeInvalidationReason(obs2.InvalidationReason); normalized != llmrec.PrefixInvalidationToolset {
		t.Fatalf("漂移原因码不在 llmrec 白名单: %q", normalized)
	}
	if got := prefixDriftCount(key); got < prefixDriftWarnThreshold || got != 1 {
		t.Fatalf("同任务内漂移计数=%d，阈值=%d，want 1", got, prefixDriftWarnThreshold)
	}
	logs := buf.String()
	if !strings.Contains(logs, "WARN") || !strings.Contains(logs, llmrec.PrefixInvalidationToolset) {
		t.Fatalf("漂移未触发 WARN 日志: %s", logs)
	}
	// 基线稳定时既不新增计数、也不再打 WARN。
	buf.Reset()
	obs3 := prefixObservationFor(ctx, "worker", rep, &agentcore.Options{Tools: v2, DeferredTools: deferred}, "")
	if obs3.InvalidationReason != db.PrefixInvalidationUnobserved || prefixDriftCount(key) != 1 || strings.Contains(buf.String(), "WARN") {
		t.Fatalf("稳定轮不应再告警或累加: reason=%q count=%d log=%q", obs3.InvalidationReason, prefixDriftCount(key), buf.String())
	}
}

// TestArch14DynamicTailSlotsAndSkillTopHits 钉死任务 1.4 ④/⑤：
// 速查表仍在稳定段；skills/kb Top-3 命中正文（过匹配分阈值）只在动态尾块；
// 1.5 的 PinnedConstraints / 剩余预算 / search_tools 临时 Schema 槽位就绪。
func TestArch14DynamicTailSlotsAndSkillTopHits(t *testing.T) {
	sheet := "[Skill 速查表（按需加载）]\n- sqli：SQL 注入专项\n"
	hits := []SkillHit{
		{Name: "sqli", Score: 0.9, Body: "命中正文A：UNION 注入判定要点"},
		{Name: "xss", Score: 0.5, Body: "命中正文B：反射型 XSS 验证要点"},
		{Name: "ssrf", Score: 0.7, Body: "命中正文C：SSRF 出网判定要点"},
		{Name: "weak", Score: 0.05, Body: "命中正文D：低分不应注入"},
		{Name: "rce", Score: 0.8, Body: "命中正文E：命令注入检查表"},
		{Name: "lfi", Score: 0.65, Body: "命中正文F：文件包含检查表"},
	}
	selected := SelectSkillTopHits(hits, SkillHitMinScore, SkillTopHitsMax)
	if len(selected) != SkillTopHitsMax {
		t.Fatalf("Top-3 命中数=%d，want %d", len(selected), SkillTopHitsMax)
	}
	wantOrder := []string{"sqli", "rce", "ssrf"}
	for i, name := range wantOrder {
		if selected[i].Name != name {
			t.Fatalf("Top-3 排序=%v，want %v", arch14SkillNames(selected), wantOrder)
		}
	}
	topBody := BuildSkillTopHits(selected)
	if topBody == "" || strings.Contains(topBody, "命中正文D") || strings.Contains(topBody, "命中正文B") {
		t.Fatalf("未过阈值正文不得注入: %q", topBody)
	}

	tail := NewDynamicTail()
	tail.SkillTopHits = topBody
	tail.PinnedConstraints = "【PinnedConstraints 槽位】"
	tail.RemainingBudget = "【剩余预算槽位】"
	tail.SearchToolsSchema = "【search_tools 临时 Schema 槽位】"
	segs := tail.Segments()
	if len(segs) != 4 || segs[0] != topBody {
		t.Fatalf("动态尾块槽位/顺序不符: %v", segs)
	}
	joinedTail := strings.Join(segs, "\n\n")
	for _, slot := range []string{"PinnedConstraints", "剩余预算", "search_tools"} {
		if !strings.Contains(joinedTail, slot) {
			t.Fatalf("动态尾块缺 1.5 槽位 %q", slot)
		}
	}

	system, boundary, rep := systemWithCachePrefixTail("稳定系统主体"+sheet, DeferredInfo{}, tail, "\n\n当前时间：2026-01-01 00:00:00 CST")
	stablePrefix := strings.Join(system[:boundary], "\n\n")
	dynamicTail := strings.Join(system[boundary:], "\n\n")
	if !strings.Contains(stablePrefix, "[Skill 速查表") {
		t.Fatal("速查表必须保留在稳定段")
	}
	if strings.Contains(stablePrefix, "命中正文A") || !strings.Contains(dynamicTail, "命中正文A") {
		t.Fatalf("Top-3 命中正文只能在动态尾块: stable=%q tail=%q", stablePrefix, dynamicTail)
	}
	if !rep.Stable {
		t.Fatalf("动态尾块槽位不得泄漏进稳定前缀: leaks=%v", rep.Leaks)
	}
	// 命中正文若被误塞进稳定段，必须被断点泄漏检测捕获。
	leaked := cachePrefixStability([]string{"稳定段" + topBody}, nil)
	if leaked.Stable || len(leaked.Leaks) == 0 {
		t.Fatal("skills/kb Top-3 命中正文进入稳定段必须触发泄漏告警")
	}
}

func arch14SkillNames(hits []SkillHit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Name)
	}
	return out
}

// TestArch14CanonicalCoreToolsSchemaDeterministic 钉死规范 schema 序列化：
// map key 顺序/工具顺序无关，脱敏/描述变化即在指纹内体现。
func TestArch14CanonicalCoreToolsSchemaDeterministic(t *testing.T) {
	a := []actool.CoreTool{
		arch14Tool{name: "B", desc: "b", schema: map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}},
		arch14Tool{name: "A", desc: "a", schema: map[string]any{"type": "object"}},
	}
	b := []actool.CoreTool{a[1], a[0]}
	s1, err := canonicalCoreToolsSchema(a, []string{"z", "a"})
	if err != nil || s1 == "" {
		t.Fatalf("canonicalCoreToolsSchema 失败: %v", err)
	}
	s2, err := canonicalCoreToolsSchema(b, []string{"a", "z"})
	if err != nil || s1 != s2 {
		t.Fatalf("规范 schema 应与顺序无关: %q vs %q err=%v", s1, s2, err)
	}
	names := []string{}
	for _, n := range arch14ToolNames(canonicalCoreTools(a)) {
		names = append(names, n)
	}
	sort.Strings(names)
	if names[0] != "A" || names[1] != "B" {
		t.Fatalf("canonicalCoreTools 未字典序: %v", names)
	}
	// 同名工具按单工具 schema 摘要定序，输入顺序颠倒仍完全一致。
	dupA := []actool.CoreTool{arch14Tool{name: "X", desc: "alpha"}, arch14Tool{name: "X", desc: "beta"}}
	dupB := []actool.CoreTool{dupA[1], dupA[0]}
	sA, _ := canonicalCoreToolsSchema(dupA, nil)
	sB, _ := canonicalCoreToolsSchema(dupB, nil)
	if sA != sB {
		t.Fatalf("同名工具的规范 schema 顺序依赖输入: %q vs %q", sA, sB)
	}
}
