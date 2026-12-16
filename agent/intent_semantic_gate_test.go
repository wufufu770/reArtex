package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 0.18.57 planner add_intent 同语义硬闸（闸 A 去重 + 闸 B 重派上限）测试。
// 全部使用派生测试库（ARTEX_PG_DSN 指向 artex_test*），零真实 LLM 请求。

func newIntentGateFix(t *testing.T, worker string) (*db.DB, *db.ExplorationStore, *ToolSet, int64) {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTaskWithOptions(
		fmt.Sprintf("intent-gate-%s-%d", worker, time.Now().UnixNano()), "同语义闸测试", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	es := d.Exploration(task.ExplorationID)
	ts := NewToolSet(es, worker)
	ts.SetTaskID(task.ID)
	return d, es, ts, task.ExplorationID
}

func callAddIntentJSON(t *testing.T, tools *ToolSet, ctx context.Context, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tools.addIntent().Call(ctx, raw, nil)
	if err != nil {
		t.Fatalf("add_intent 调用失败: %v", err)
	}
	return res.Flatten()
}

func countIntents(t *testing.T, d *db.DB, expID int64) int {
	t.Helper()
	var n int
	if err := d.QueryRow("SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent'", expID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 非 planner 调用者（worker 非 planner 或 ctx agent key 非 planner）零新增查询、
// 行为与改动前一致：同摘要仍可直投（闸不生效）。
func TestPlannerIntentGateNonPlannerUntouched(t *testing.T) {
	plannerCtx := WithAgentKey(context.Background(), "planner")
	cases := []struct {
		name   string
		worker string
		ctx    context.Context
	}{
		{"worker非planner+ctx为planner", "work#1", plannerCtx},
		{"worker为planner+ctx非planner", "planner", WithAgentKey(context.Background(), "mainagent")},
		{"worker为planner+ctx无key", "planner", context.Background()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, es, tools, expID := newIntentGateFix(t, tc.worker)
			existingID, err := es.AddIntent(map[string]any{"summary": "Test  SQL Injection  in /api/user"}, 5, nil, "planner")
			if err != nil {
				t.Fatal(err)
			}
			orig := activeIntentSummariesForGate
			calls := 0
			activeIntentSummariesForGate = func(ts *db.ExplorationStore) ([]db.ActiveIntentSummary, error) {
				calls++
				return orig(ts)
			}
			defer func() { activeIntentSummariesForGate = orig }()

			out := callAddIntentJSON(t, tools, tc.ctx, map[string]any{"summary": "test sql injection in /api/user"})
			if calls != 0 {
				t.Fatalf("非 planner 路径不得触发候选查询，实际调用 %d 次", calls)
			}
			if strings.Contains(out, "同语义") || strings.Contains(out, "拒绝") {
				t.Fatalf("非 planner 不应被同语义闸拒绝：%s", out)
			}
			if !strings.Contains(out, "intent created:") {
				t.Fatalf("非 planner 行为应与改动前一致（成功创建）：%s", out)
			}
			if got := countIntents(t, d, expID); got != 2 {
				t.Fatalf("非 planner 应留下 2 条意图（既有 #%d + 新建），得到 %d", existingID, got)
			}
		})
	}
}

// planner 提交与在途 open 意图同归一化摘要 ⇒ 被拒并点名既有 intent id；
// 摘要写清差异 ⇒ 放行。同批内重复同样被拦。
func TestPlannerIntentGateDedupAndEscape(t *testing.T) {
	d, es, tools, expID := newIntentGateFix(t, "planner")
	ctx := WithAgentKey(context.Background(), "planner")
	existingID, err := es.AddIntent(map[string]any{"summary": "Test  SQL Injection  in /api/user"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	orig := activeIntentSummariesForGate
	calls := 0
	activeIntentSummariesForGate = func(ts *db.ExplorationStore) ([]db.ActiveIntentSummary, error) {
		calls++
		return orig(ts)
	}
	defer func() { activeIntentSummariesForGate = orig }()

	// 同归一化摘要（大小写+空白不同）→ 拒，点名既有 id，带逃生口文案与 paused 口径说明。
	out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "test sql injection in /api/user"})
	if calls != 1 {
		t.Fatalf("planner 一次 add_intent 应只查一次候选，实际 %d", calls)
	}
	for _, want := range []string{
		fmt.Sprintf("#%d", existingID),
		"同语义去重",
		"若确实是不同资产或入口，请把差异写进 summary",
		"paused 不算在途",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("拒绝文案缺少 %q：%s", want, out)
		}
	}
	if got := countIntents(t, d, expID); got != 1 {
		t.Fatalf("被拒后意图数应保持 1，得到 %d", got)
	}

	// 把差异写进 summary（不同入口）→ 放行。
	diff := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "test sql injection in /api/admin/login"})
	if !strings.Contains(diff, "intent created:") {
		t.Fatalf("不同入口的 summary 应放行：%s", diff)
	}
	if got := countIntents(t, d, expID); got != 2 {
		t.Fatalf("放行后意图数应为 2，得到 %d", got)
	}

	// 同批两条同语义：第一条放行、第二条（批内重复）被拒，id 同长同序。
	outBatch := callAddIntentJSON(t, tools, ctx, map[string]any{"intents": []any{
		map[string]any{"summary": "batch duplicated direction"},
		map[string]any{"summary": "Batch  Duplicated  Direction"},
	}})
	var parsed struct {
		IDs    []int64           `json:"ids"`
		Errors map[string]string `json:"errors"`
	}
	if err := json.Unmarshal([]byte(outBatch), &parsed); err != nil {
		t.Fatalf("decode batch: %v raw=%s", err, outBatch)
	}
	if len(parsed.IDs) != 2 || parsed.IDs[0] == 0 || parsed.IDs[1] != 0 {
		t.Fatalf("同批重复应仅第一条落库，ids=%v raw=%s", parsed.IDs, outBatch)
	}
	if !strings.Contains(parsed.Errors["1"], "同语义去重") {
		t.Fatalf("批内第二条应按同语义去重拒绝：%v", parsed.Errors)
	}
	if got := countIntents(t, d, expID); got != 3 {
		t.Fatalf("同批重复后意图数应为 3，得到 %d", got)
	}
}

// 全角空格 U+3000 差异：按当前 NormalizeIntentSummary 折叠为相同摘要 ⇒ 判重命中
// （证明比对在 Go 侧，不依赖 PG locale）。
func TestPlannerIntentGateFullWidthSpaceNormalizedInGo(t *testing.T) {
	d, es, tools, expID := newIntentGateFix(t, "planner")
	ctx := WithAgentKey(context.Background(), "planner")
	existingID, err := es.AddIntent(map[string]any{"summary": "Test  SQL Injection  in /api/user"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "TEST\u3000SQL\u3000INJECTION\u3000in\u3000/api/user"})
	if !strings.Contains(out, fmt.Sprintf("#%d", existingID)) || !strings.Contains(out, "同语义去重") {
		t.Fatalf("全角空格差异应被 Go 侧归一化判为相同并拒绝：%s", out)
	}
	if got := countIntents(t, d, expID); got != 1 {
		t.Fatalf("全角空格判重拒绝后意图数应保持 1，得到 %d", got)
	}
}

// running / paused 参与判重；done / stopped / deleted 不参与。
func TestPlannerIntentGateStateScope(t *testing.T) {
	d, es, tools, expID := newIntentGateFix(t, "planner")
	ctx := WithAgentKey(context.Background(), "planner")

	seed := func(summary, state string) int64 {
		t.Helper()
		id, err := es.AddIntent(map[string]any{"summary": summary}, 5, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		if err := es.SetNodeState(id, state); err != nil {
			t.Fatalf("set state %s: %v", state, err)
		}
		return id
	}
	runningID := seed("lead-running", "running")
	pausedID := seed("lead-paused", "paused")
	seed("lead-done", "done")
	seed("lead-stopped", "stopped")
	seed("lead-deleted", "deleted")

	for _, tc := range []struct {
		summary string
		id      int64
		want    string
	}{
		{"Lead-Running", runningID, "state=running"},
		{"Lead-Paused", pausedID, "state=paused"},
	} {
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": tc.summary})
		if !strings.Contains(out, fmt.Sprintf("#%d", tc.id)) || !strings.Contains(out, tc.want) {
			t.Fatalf("在途状态 %s 应参与判重并点名 #%d：%s", tc.want, tc.id, out)
		}
	}

	before := countIntents(t, d, expID)
	for _, summary := range []string{"lead-done", "lead-stopped", "lead-deleted"} {
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": summary})
		if !strings.Contains(out, "intent created:") {
			t.Fatalf("终态 %q 不应参与判重，应放行：%s", summary, out)
		}
	}
	if got := countIntents(t, d, expID); got != before+3 {
		t.Fatalf("终态摘要各应新建 1 条，期望 %d 得到 %d", before+3, got)
	}
}

// cap 设置读取：默认 2；0【关闭上限闸 B】；越界夹取到 0..10；坏值回落默认 2。
func TestPlannerIntentGateCapSettingParse(t *testing.T) {
	d, _, _, _ := newIntentGateFix(t, "planner")
	t.Cleanup(func() { _, _ = d.Exec("DELETE FROM settings WHERE key=$1", PlannerSemanticRedispatchCapSettingKey) })
	_, _ = d.Exec("DELETE FROM settings WHERE key=$1", PlannerSemanticRedispatchCapSettingKey)

	if got := readPlannerSemanticRedispatchCap(d); got != 2 {
		t.Fatalf("未配置应默认 2，得到 %d", got)
	}
	cases := []struct {
		raw  string
		want int
	}{
		{"0", 0},
		{"1", 1},
		{"10", 10},
		{"99", 10},
		{"-3", 0},
		{"abc", 2},
		{"", 2},
		{"  7  ", 7},
	}
	for _, tc := range cases {
		if tc.raw == "" {
			_, _ = d.Exec("DELETE FROM settings WHERE key=$1", PlannerSemanticRedispatchCapSettingKey)
		} else if err := d.SetSetting(PlannerSemanticRedispatchCapSettingKey, tc.raw); err != nil {
			t.Fatal(err)
		}
		if got := readPlannerSemanticRedispatchCap(d); got != tc.want {
			t.Fatalf("cap raw=%q => %d, want %d", tc.raw, got, tc.want)
		}
	}
}

// 默认 cap=2：已有 2 条同语义在途时第 3 条被闸 B 拒绝；cap=0 关闭闸 B 只留闸 A；
// 越界 99→10、-3→0、坏值 abc→默认 2 均在真实 add_intent 路径生效。
func TestPlannerIntentGateRedispatchCap(t *testing.T) {
	ctx := WithAgentKey(context.Background(), "planner")
	setCap := func(t *testing.T, d *db.DB, raw string) {
		t.Helper()
		if err := d.SetSetting(PlannerSemanticRedispatchCapSettingKey, raw); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = d.Exec("DELETE FROM settings WHERE key=$1", PlannerSemanticRedispatchCapSettingKey) })
	}
	seedSame := func(t *testing.T, es *db.ExplorationStore, summary string, n int) []int64 {
		t.Helper()
		ids := make([]int64, 0, n)
		for i := 0; i < n; i++ {
			id, err := es.AddIntent(map[string]any{"summary": summary}, 5, nil, "planner")
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}

	t.Run("默认cap2第三条被拒", func(t *testing.T) {
		d, es, tools, expID := newIntentGateFix(t, "planner")
		ids := seedSame(t, es, "重复方向", 2)
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "重复方向"})
		if !strings.Contains(out, "同语义意图重派达上限") || !strings.Contains(out, "planner_semantic_redispatch_cap=2") {
			t.Fatalf("默认 cap=2 下第 3 条同语义应被闸 B 拒绝：%s", out)
		}
		for _, id := range ids {
			if !strings.Contains(out, fmt.Sprintf("#%d", id)) {
				t.Fatalf("上限拒绝文案应点名既有意图 #%d：%s", id, out)
			}
		}
		if got := countIntents(t, d, expID); got != 2 {
			t.Fatalf("被拒后意图数应保持 2，得到 %d", got)
		}
	})

	t.Run("cap0关闭闸B只留闸A", func(t *testing.T) {
		d, es, tools, expID := newIntentGateFix(t, "planner")
		setCap(t, d, "0")
		existingID, err := es.AddIntent(map[string]any{"summary": "cap0 方向"}, 5, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "CAP0  方向"})
		if !strings.Contains(out, "同语义去重") || strings.Contains(out, "planner_semantic_redispatch_cap=") {
			t.Fatalf("cap=0 应只保留闸 A（去重）且不报上限：%s", out)
		}
		if !strings.Contains(out, fmt.Sprintf("#%d", existingID)) {
			t.Fatalf("闸 A 应点名既有意图 #%d：%s", existingID, out)
		}
		if got := countIntents(t, d, expID); got != 1 {
			t.Fatalf("被拒后意图数应保持 1，得到 %d", got)
		}
		fresh := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "完全不同语义的方向"})
		if !strings.Contains(fresh, "intent created:") {
			t.Fatalf("cap=0 不应拦首次新语义方向：%s", fresh)
		}
	})

	t.Run("cap99夹取到10", func(t *testing.T) {
		d, es, tools, expID := newIntentGateFix(t, "planner")
		setCap(t, d, "99")
		seedSame(t, es, "夹取方向", 10)
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "夹取方向"})
		if !strings.Contains(out, "planner_semantic_redispatch_cap=10") {
			t.Fatalf("cap=99 应夹取到 10 并在上限文案体现：%s", out)
		}
		if got := countIntents(t, d, expID); got != 10 {
			t.Fatalf("被拒后意图数应保持 10，得到 %d", got)
		}
	})

	t.Run("cap负值夹取到0关闭闸B", func(t *testing.T) {
		d, es, tools, _ := newIntentGateFix(t, "planner")
		setCap(t, d, "-3")
		seedSame(t, es, "负值方向", 1)
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "负值方向"})
		if !strings.Contains(out, "同语义去重") || strings.Contains(out, "planner_semantic_redispatch_cap=") {
			t.Fatalf("cap=-3 应夹取到 0（关闭闸 B，只留闸 A）：%s", out)
		}
	})

	t.Run("cap坏值回落默认2", func(t *testing.T) {
		d, es, tools, _ := newIntentGateFix(t, "planner")
		setCap(t, d, "abc")
		seedSame(t, es, "坏值方向", 2)
		out := callAddIntentJSON(t, tools, ctx, map[string]any{"summary": "坏值方向"})
		if !strings.Contains(out, "planner_semantic_redispatch_cap=2") {
			t.Fatalf("cap=abc 应回落默认 2：%s", out)
		}
	})
}
