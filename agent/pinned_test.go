package agent

// arch/1.5 任务 1.5：PinnedConstraints 红断言（先钉后改）。
// 覆盖：≤2,000 tokens 硬上限、Top-5 活跃目标/未关闭假设、其余只放数量与图查询指针、
// DB 读失败 fail-closed 显式「约束不可用」、pre_compact 快照锚点与保真仅告警、
// 速查表仍留稳定段而钉死约束进动态尾块。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/blobstore"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// pin15Reader 是可注入故障的 PinnedConstraints 数据源（与生产 DB reader 同接口）。
type pin15Reader struct {
	constraints    []db.Constraint
	constraintsErr error
	scope          []db.TaskScope
	scopeErr       error
	goals          []db.UnmetGoal
	goalsErr       error
	intents        []db.ActiveIntentSummary
	intentsErr     error
	hypotheses     []*db.Hypothesis
	hypothesesErr  error
	budget         *db.TokenBudgetUsage
	budgetErr      error
}

func (r *pin15Reader) Constraints() ([]db.Constraint, error) { return r.constraints, r.constraintsErr }
func (r *pin15Reader) TaskScope() ([]db.TaskScope, error)    { return r.scope, r.scopeErr }
func (r *pin15Reader) UnmetGoals() ([]db.UnmetGoal, error)   { return r.goals, r.goalsErr }
func (r *pin15Reader) ActiveIntents() ([]db.ActiveIntentSummary, error) {
	return r.intents, r.intentsErr
}
func (r *pin15Reader) OpenHypotheses() ([]*db.Hypothesis, error) {
	return r.hypotheses, r.hypothesesErr
}
func (r *pin15Reader) Budget() (*db.TokenBudgetUsage, error) { return r.budget, r.budgetErr }

func pin15LargeReader() *pin15Reader {
	r := &pin15Reader{
		budget: &db.TokenBudgetUsage{TokenLimit: int64Ptr(100000), TokensUsed: 42000},
	}
	for i := 0; i < 30; i++ {
		r.constraints = append(r.constraints, db.Constraint{
			Kind: "allow", Text: fmt.Sprintf("允许域 %02d：%s.example.com", i, strings.Repeat("a", 20)),
		})
		if i < 12 {
			r.constraints = append(r.constraints, db.Constraint{
				Kind: "deny", Text: fmt.Sprintf("禁区 %02d：不得触碰 %s.internal", i, strings.Repeat("b", 20)),
			})
		}
	}
	for i := 0; i < 40; i++ {
		r.goals = append(r.goals, db.UnmetGoal{NodeID: int64(i + 1), Text: fmt.Sprintf("活跃目标-%02d：验证入口 %s", i, strings.Repeat("g", 16))})
		r.intents = append(r.intents, db.ActiveIntentSummary{ID: int64(i + 1), Summary: fmt.Sprintf("在途意图-%02d", i), State: "open"})
		r.hypotheses = append(r.hypotheses, &db.Hypothesis{
			ID: int64(i + 1), Statement: fmt.Sprintf("未关闭假设-%02d：疑似 %s", i, strings.Repeat("h", 16)),
			Status: db.HypothesisProposed,
		})
	}
	r.hypotheses = append(r.hypotheses, &db.Hypothesis{ID: 999, Statement: "已证伪假设不应钉死", Status: db.HypothesisRefuted})
	r.scope = []db.TaskScope{{Kind: "root_domain", Domain: "example.com", Source: "human"}}
	return r
}

func int64Ptr(v int64) *int64 { return &v }

func TestPinnedConstraintsDeterministicCapAndTop5(t *testing.T) {
	r := pin15LargeReader()
	pc := RebuildPinnedConstraints(r)
	if pc.Unavailable {
		t.Fatalf("正常 DB 不应标记约束不可用: %s", pc.UnavailableReason)
	}
	rendered := pc.Render()
	tokens := compactEstimateTokens([]llm.Message{llm.UserText(rendered)})
	if tokens > PinnedMaxTokens {
		t.Fatalf("PinnedConstraints 硬上限 %d tokens，实际 %d", PinnedMaxTokens, tokens)
	}
	// 必留四要素：目标 Allowlist、禁区/out_of_scope、审批策略、剩余硬预算。
	for _, must := range []string{"允许域", "example.com", "禁区", "out-of-scope", "Tier 3", "剩余硬预算", "58000"} {
		if !strings.Contains(rendered, must) {
			t.Fatalf("PinnedConstraints 缺必留要素 %q:\n%s", must, rendered)
		}
	}
	// Top-5 目标/假设，其余只放数量与图查询指针。
	for i := 0; i < 5; i++ {
		if !strings.Contains(rendered, fmt.Sprintf("活跃目标-%02d", i)) {
			t.Fatalf("缺 Top-5 活跃目标-%02d", i)
		}
		if !strings.Contains(rendered, fmt.Sprintf("未关闭假设-%02d", i)) {
			t.Fatalf("缺 Top-5 未关闭假设-%02d", i)
		}
	}
	if strings.Contains(rendered, "活跃目标-05") || strings.Contains(rendered, "未关闭假设-05") || strings.Contains(rendered, "已证伪假设不应钉死") {
		t.Fatalf("Top-5 之外与已关闭假设不得钉入正文:\n%s", rendered)
	}
	if !strings.Contains(rendered, "40") || !strings.Contains(rendered, "其余") || !strings.Contains(rendered, "exploration_nodes") {
		t.Fatalf("其余条目必须只放数量与图查询指针:\n%s", rendered)
	}
	// 确定性：同输入两次重建逐字节一致。
	if again := RebuildPinnedConstraints(r).Render(); again != rendered {
		t.Fatal("PinnedConstraints 重建必须确定性（不经 LLM 摘要）")
	}
}

func TestPinnedConstraintsFailClosedOnDBReadError(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*pin15Reader)
	}{
		{"constraints", func(r *pin15Reader) { r.constraintsErr = errors.New("pg down") }},
		{"scope", func(r *pin15Reader) { r.scopeErr = errors.New("pg down") }},
		{"budget", func(r *pin15Reader) { r.budgetErr = errors.New("pg down") }},
		{"goals", func(r *pin15Reader) { r.goalsErr = errors.New("pg down") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pin15LargeReader()
			tc.mut(r)
			pc := RebuildPinnedConstraints(r)
			if !pc.Unavailable {
				t.Fatal("关键数据源读失败必须 fail-closed 标记约束不可用")
			}
			rendered := pc.Render()
			if !strings.Contains(rendered, "约束不可用") {
				t.Fatalf("读失败不得静默返回空串或正常约束块: %q", rendered)
			}
			if compactEstimateTokens([]llm.Message{llm.UserText(rendered)}) > PinnedMaxTokens {
				t.Fatal("fail-closed 块同样必须受硬上限约束")
			}
		})
	}
}

// TestConstraintBlockFailClosedOnReadError 钉死 Tier-0 agent/constraints.go:18-21：
// DB 读失败不得静默返回空串（等于静默丢约束），必须显式 fail-closed 标记。
func TestConstraintBlockFailClosedOnReadError(t *testing.T) {
	d := testDB(t)
	ts := d.Exploration(1)
	_ = d.Close() // 故意让 ListConstraints 读失败
	got := constraintBlock(ts)
	if !strings.Contains(got, "约束不可用") {
		t.Fatalf("constraintBlock 读失败必须显式 fail-closed，不得静默空串: %q", got)
	}
}

func TestPreCompactAnchorsAndFidelityWarnOnly(t *testing.T) {
	snap := &db.ContextSnapshot{
		Kind:     "pre_compact",
		Messages: []byte(`[{"role":"user","content":[{"type":"text","text":"【操作约束】\n- 只测 example.com 域内\n- 禁止扫描 10.0.0.0/8\n锚点：SQL注入已确认"}]}]`),
	}
	anchors := ExtractPreCompactAnchors(snap)
	for _, want := range []string{"只测 example.com 域内", "禁止扫描 10.0.0.0/8", "SQL注入已确认"} {
		found := false
		for _, a := range anchors {
			if strings.Contains(a, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("pre_compact 快照锚点集合缺 %q: %v", want, anchors)
		}
	}
	// 保真校验仅返回告警（不参与拦截），且锚点取自快照而非已压缩文本。
	warnings := CheckCompactFidelity(anchors, "摘要把约束改写成「测别的域」且丢掉发现")
	if len(warnings) == 0 {
		t.Fatal("字面量丢失必须产生保真告警")
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "只测 example.com 域内") {
		t.Fatalf("告警必须点名丢失的快照锚点: %v", warnings)
	}
}

func TestPinnedConstraintsDynamicTailWiring(t *testing.T) {
	ctx := WithPinnedReader(context.Background(), pin15LargeReader())
	tail := newDynamicTailFor(ctx, "chat", "看看目标")
	joined := strings.Join(tail.Segments(), "\n")
	if !strings.Contains(joined, pinnedConstraintsMarker) || !strings.Contains(joined, remainingBudgetMarker) {
		t.Fatalf("DynamicTailEnrich 必须把 PinnedConstraints 与剩余预算填进动态尾块: %q", joined)
	}
	if !strings.Contains(joined, "约束不可用") && !strings.Contains(joined, "剩余硬预算") {
		t.Fatalf("动态尾块缺钉死约束内容: %q", joined)
	}
	cheat := "[Skill 速查表（按需加载）]\n- sqli：SQL 注入专项\n"
	sys, boundary, rep := systemWithCachePrefixTail("稳定系统主体"+cheat, DeferredInfo{}, tail, "\n\n当前时间：2026-01-01")
	stablePrefix := strings.Join(sys[:boundary], "\n\n")
	dynamicTail := strings.Join(sys[boundary:], "\n\n")
	if !strings.Contains(stablePrefix, "Skill 速查表") || strings.Contains(stablePrefix, pinnedConstraintsMarker) {
		t.Fatalf("速查表必须留稳定段、钉死约束不得进稳定段: stable=%q", stablePrefix)
	}
	if !strings.Contains(dynamicTail, pinnedConstraintsMarker) || !strings.Contains(dynamicTail, remainingBudgetMarker) {
		t.Fatalf("钉死约束与剩余预算必须在动态尾块: tail=%q", dynamicTail)
	}
	if !rep.Stable || len(rep.Leaks) > 0 {
		t.Fatalf("钉死约束进动态尾块不得泄漏进稳定前缀: leaks=%v", rep.Leaks)
	}
}

// TestPinnedConstraintsRealDBAndFailClosed 钉死生产 pinnedDBReader 路径：
// 从真实 PG 确定性重建（含 ExplorationIDForTask 解析、Top-5 截断、剩余硬预算），
// 并在真实 DB 读失败时 fail-closed，绝不静默空串。
func TestPinnedConstraintsRealDBAndFailClosed(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	task, err := d.CreateTaskWithOptions("arch15-pinned-"+t.Name(), "验证钉死约束", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	es := d.Exploration(task.ExplorationID)
	for i := 0; i < 7; i++ {
		if _, err := es.AddConstraint("allow", fmt.Sprintf("允许测试 example%d.com", i), "human"); err != nil {
			t.Fatal(err)
		}
		if _, err := es.AddConstraint("deny", fmt.Sprintf("禁止触碰 private%d.internal", i), "human"); err != nil {
			t.Fatal(err)
		}
		if _, err := es.AddGoal(map[string]any{"text": fmt.Sprintf("DB活跃目标-%d", i)}, "human"); err != nil {
			t.Fatal(err)
		}
	}
	limit := int64(50000)
	if err := d.SetTokenBudget(db.TokenBudget{Scope: db.BudgetScopeTask, TaskID: fmt.Sprintf("%d", task.ID), TokenLimit: &limit}); err != nil {
		t.Fatal(err)
	}
	// explorationID 传 0：验证 pinnedDBReader 自行解析任务→探索图。
	ctx := WithPinnedConstraintsSource(context.Background(), d, task.ID, 0)
	pc := pinnedConstraintsForContext(ctx)
	if pc.Unavailable {
		t.Fatalf("真实 DB 可读时不得标记不可用: %s", pc.UnavailableReason)
	}
	rendered := pc.Render()
	if !strings.Contains(rendered, "允许测试 example0.com") || !strings.Contains(rendered, "禁止触碰 private0.internal") ||
		!strings.Contains(rendered, "剩余硬预算") || !strings.Contains(rendered, "50000") {
		t.Fatalf("真实 DB 重建缺必留要素:\n%s", rendered)
	}
	if !strings.Contains(rendered, "DB活跃目标-0") || strings.Contains(rendered, "DB活跃目标-5") || pc.TotalGoals != 7 {
		t.Fatalf("真实 DB Top-5 截断不符: total=%d\n%s", pc.TotalGoals, rendered)
	}
	tail := newDynamicTailFor(ctx, "chat", "继续")
	if !strings.Contains(strings.Join(tail.Segments(), "\n"), pinnedConstraintsMarker) {
		t.Fatal("生产上下文接线后动态尾块缺 PinnedConstraints")
	}
	// 真实 DB 断开 ⇒ fail-closed 显式标记。
	_ = d.Close()
	broken := pinnedConstraintsForContext(ctx)
	if !broken.Unavailable || !strings.Contains(broken.Render(), "约束不可用") {
		t.Fatalf("真实 DB 读失败必须 fail-closed: unavailable=%v render=%q", broken.Unavailable, broken.Render())
	}
}

// pin15BlobStore 用于验证确定性回退的大输出确实落到统一 BlobStore。
type pin15BlobStore struct {
	puts []string
}

func (s *pin15BlobStore) Put(_ int64, data []byte) (blobstore.BlobRef, error) {
	s.puts = append(s.puts, string(data))
	return blobstore.BlobRef{Hash: strings.Repeat("a", 64), Size: int64(len(data))}, nil
}
func (s *pin15BlobStore) ReadSlice(_ int64, _ blobstore.BlobRef, _, _ int) ([]byte, error) {
	return nil, nil
}
func (s *pin15BlobStore) Search(_ int64, _ blobstore.BlobRef, _ string, _ int) ([]blobstore.Match, error) {
	return nil, nil
}
func (s *pin15BlobStore) GC(context.Context) error { return nil }
