package db

// G-06 Token 预算 db 层测试（卡面验收三条）：
//  1. 归因三维求和 == TotalTokensForTask；成本求和 == RunMetricsSnapshot.CostTotal
//     （单价齐全且每 lane 单模型时精确相等——priceOf 同函数同口径）；
//  2. 限额 1000 跑满 800 → warn、跑满 1000 → critical（告警发射在 server 层测，
//     这里测分档判定）；agent 无写预算工具（grep 断言在交付报告，非测试）；
//  3. 覆盖：无任务级预算取全局默认、限额 NULL 时 UsageRatio=0。

import (
	"math"
	"strconv"
	"sync/atomic"
	"testing"
)

var budgetTestSeq atomic.Int64

// budgetTestTaskID 是数字形唯一任务 id（RunMetricsSnapshot 收 int64，归因收
// 字符串——数字串让两者可互相对账）。
func budgetTestTaskID() string {
	return strconv.FormatInt(97_000_000_0000+budgetTestSeq.Add(1), 10)
}

func openBudgetTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		t.Fatalf("预算表 schema: %v", err)
	}
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatalf("llm_usage schema: %v", err)
	}
	if err := d.EnsureMetricsSchema(); err != nil {
		t.Fatalf("计价表 schema: %v", err)
	}
	return d
}

// clearGlobalBudgets 删全局默认行——全局行是所有任务的兜底，测试间必须隔离
// （留着会让别处的归因/评估意外挂上限额）。
func clearGlobalBudgets(t *testing.T, d *DB) {
	t.Helper()
	if _, err := d.Exec(`DELETE FROM token_budgets WHERE scope='global'`); err != nil {
		t.Fatalf("清全局预算: %v", err)
	}
}

func cleanupTaskBudgetFixture(t *testing.T, d *DB, taskID string) {
	t.Cleanup(func() {
		d.Exec(`DELETE FROM token_budgets WHERE task_id=$1`, taskID)
		d.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, taskID)
	})
}

func TestTokenBudgetSetGetDeleteAndValidation(t *testing.T) {
	d := openBudgetTestDB(t)
	clearGlobalBudgets(t, d)
	t.Cleanup(func() { d.Exec(`DELETE FROM token_budgets WHERE scope='global'`) })

	limit := int64(1000)
	cost := 2.5
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeGlobal, TaskID: "junk",
		TokenLimit: &limit, CostLimitCNY: &cost, WarnRatio: 0.8}); err != nil {
		t.Fatalf("set global: %v", err)
	}
	bs, err := d.TokenBudgets()
	if err != nil {
		t.Fatal(err)
	}
	var g *TokenBudget
	for i := range bs {
		if bs[i].Scope == BudgetScopeGlobal {
			g = &bs[i]
		}
	}
	if g == nil {
		t.Fatal("全局行应存在")
	}
	if g.TaskID != "" {
		t.Fatalf("global 行 task_id 应被强制为哨兵 ''（UNIQUE 去重前提）: %q", g.TaskID)
	}
	if g.TokenLimit == nil || *g.TokenLimit != 1000 || g.CostLimitCNY == nil || *g.CostLimitCNY != 2.5 {
		t.Fatalf("global 限额回读不符: %+v", g)
	}

	taskID := budgetTestTaskID()
	cleanupTaskBudgetFixture(t, d, taskID)
	half := int64(500)
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: taskID, TokenLimit: &half, WarnRatio: 0.5}); err != nil {
		t.Fatalf("set task: %v", err)
	}
	// upsert 同键：不新增行，只更新值。
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: taskID, TokenLimit: &limit, WarnRatio: 0.8}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM token_budgets WHERE task_id=$1`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("同键 upsert 后应仍 1 行: %d", n)
	}
	if err := d.DeleteTokenBudget(BudgetScopeTask, taskID, ""); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM token_budgets WHERE task_id=$1`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("删除后应 0 行: %d", n)
	}

	// 校验拒绝面（WarnRatio 0 = 缺省 0.8，是合法输入，不在拒绝面）。
	zero := int64(0)
	bad := 1.2
	neg := -1.0
	for i, tc := range []TokenBudget{
		{Scope: BudgetScopeTask, TaskID: ""},                      // task 无 id
		{Scope: "team", TaskID: "x"},                              // 非法 scope
		{Scope: BudgetScopeTask, TaskID: "x", Period: "hourly"},   // 非法 period
		{Scope: BudgetScopeTask, TaskID: "x", TokenLimit: &zero},  // 限额 0
		{Scope: BudgetScopeTask, TaskID: "x", WarnRatio: bad},     // 告警线 >1
		{Scope: BudgetScopeTask, TaskID: "x", WarnRatio: neg},     // 告警线 <0
		{Scope: BudgetScopeTask, TaskID: "x", CostLimitCNY: &neg}, // 负成本限额
	} {
		if err := d.SetTokenBudget(tc); err == nil {
			t.Fatalf("用例 %d 应被拒绝: %+v", i, tc)
		}
	}
	// WarnRatio 0 视为缺省 0.8（表 DEFAULT 同值）。
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: taskID, WarnRatio: 0}); err != nil {
		t.Fatalf("WarnRatio 0 应按缺省 0.8 落库: %v", err)
	}
	var wr float64
	if err := d.QueryRow(`SELECT warn_ratio FROM token_budgets WHERE task_id=$1`, taskID).Scan(&wr); err != nil {
		t.Fatal(err)
	}
	if wr != 0.8 {
		t.Fatalf("WarnRatio 0 应落库为 0.8: %v", wr)
	}
}

func TestAttributionByTaskSumsMatchTotals(t *testing.T) {
	d := openBudgetTestDB(t)
	clearGlobalBudgets(t, d)
	t.Cleanup(func() { d.Exec(`DELETE FROM token_budgets WHERE scope='global'`) })

	// 单价：唯一模型名（profile_prices 键 = 模型名，测试间互不污染）。
	seq := budgetTestSeq.Add(1)
	ma := "tb-m-a-" + strconv.FormatInt(seq, 10)
	mb := "tb-m-b-" + strconv.FormatInt(seq, 10)
	t.Cleanup(func() {
		d.Exec(`DELETE FROM llm_profile_prices WHERE profile_name IN ($1,$2)`, ma, mb)
	})
	if err := d.SaveProfilePrice(ProfilePrice{ProfileName: ma, PerMInput: 1, PerMOutput: 2}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveProfilePrice(ProfilePrice{ProfileName: mb, PerMInput: 3, PerMOutput: 1}); err != nil {
		t.Fatal(err)
	}

	taskID := budgetTestTaskID()
	cleanupTaskBudgetFixture(t, d, taskID)
	// 三 lane（每个 worker lane 单模型——精确对账前提）：
	//   planner  × p-main × m-a：(100,50)+(60,30)
	//   worker   × p-fast × m-b：(200,100)
	//   mainagent× p-main × m-a：(40,20)
	for _, u := range []LLMUsage{
		{TaskID: taskID, Worker: "planner", Model: ma, ProfileName: "p-main", InputTokens: 100, OutputTokens: 50, Status: "ok"},
		{TaskID: taskID, Worker: "planner", Model: ma, ProfileName: "p-main", InputTokens: 60, OutputTokens: 30, Status: "ok"},
		{TaskID: taskID, Worker: "worker", Model: mb, ProfileName: "p-fast", InputTokens: 200, OutputTokens: 100, Status: "ok"},
		{TaskID: taskID, Worker: "mainagent", Model: ma, ProfileName: "p-main", InputTokens: 40, OutputTokens: 20, Status: "ok"},
	} {
		if err := d.InsertLLMUsage(&u); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := d.AttributionByTask(taskID)
	if err != nil {
		t.Fatalf("归因: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("应 3 个通道×角色分组: %d (%+v)", len(rows), rows)
	}
	// ① token 三维求和 == TotalTokensForTask（精确）。
	var sumTokens int64
	var sumCost float64
	for _, a := range rows {
		sumTokens += a.InputTokens + a.OutputTokens
		sumCost += a.CostCNY
	}
	total, err := d.TotalTokensForTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if sumTokens != total {
		t.Fatalf("归因 token 求和 %d != TotalTokensForTask %d", sumTokens, total)
	}
	// ② 成本求和 == RunMetricsSnapshot.CostTotal（单价齐全+单模型 lane ⇒ 精确；
	// 浮点累加序差异用 1e-9 容差）。
	tid, _ := strconv.ParseInt(taskID, 10, 64)
	snap, err := d.RunMetricsSnapshot(tid)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.PricesMissing) != 0 {
		t.Fatalf("单价齐全时 prices_missing 应为空: %v", snap.PricesMissing)
	}
	// 先断言成本非零——防止「两边都是 0」的假相等（models 数组解析失败的
	// 历史缺陷形态）。
	if sumCost <= 0 || snap.CostTotal <= 0 {
		t.Fatalf("单价齐全时成本应非零: 归因=%v 快照=%v", sumCost, snap.CostTotal)
	}
	if math.Abs(sumCost-snap.CostTotal) > 1e-9 {
		t.Fatalf("归因成本求和 %v != RunMetricsSnapshot.CostTotal %v", sumCost, snap.CostTotal)
	}
	// ③ 无预算 ⇒ 限额不挂、UsageRatio=0。
	for _, a := range rows {
		if a.TokenLimit != nil || a.CostLimit != nil || a.UsageRatio != 0 {
			t.Fatalf("无预算时不应挂限额: %+v", a)
		}
	}
	// ④ 分组数字抽查（planner 组 160/80，按 input_tokens+output 排序最大组在前）。
	if rows[0].InputTokens+rows[0].OutputTokens != 300 {
		t.Fatalf("最大分组应为 worker×p-fast 300: %+v", rows[0])
	}
}

func TestAttributionUsesGlobalBudgetFallback(t *testing.T) {
	d := openBudgetTestDB(t)
	clearGlobalBudgets(t, d)
	t.Cleanup(func() { d.Exec(`DELETE FROM token_budgets WHERE scope='global'`) })

	taskID := budgetTestTaskID()
	cleanupTaskBudgetFixture(t, d, taskID)
	if err := d.InsertLLMUsage(&LLMUsage{TaskID: taskID, Worker: "worker", Model: "m",
		ProfileName: "p", InputTokens: 200, OutputTokens: 100, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	// 全局默认：token 1000 / 成本 5。
	lim := int64(1000)
	cost := 5.0
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeGlobal, TokenLimit: &lim, CostLimitCNY: &cost}); err != nil {
		t.Fatal(err)
	}
	rows, err := d.AttributionByTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("应有归因行")
	}
	for _, a := range rows {
		if a.TokenLimit == nil || *a.TokenLimit != 1000 {
			t.Fatalf("无任务级预算应取全局默认 token 限额: %+v", a)
		}
		if a.CostLimit == nil || *a.CostLimit != 5 {
			t.Fatalf("无任务级预算应取全局默认成本限额: %+v", a)
		}
		if math.Abs(a.UsageRatio-0.3) > 1e-9 {
			t.Fatalf("UsageRatio 应 = 300/1000 = 0.3: %v", a.UsageRatio)
		}
	}
	// 任务级行存在 ⇒ 优先于全局（2000）。
	twice := int64(2000)
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: taskID, TokenLimit: &twice}); err != nil {
		t.Fatal(err)
	}
	rows, err = d.AttributionByTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range rows {
		if a.TokenLimit == nil || *a.TokenLimit != 2000 {
			t.Fatalf("任务级预算应优先: %+v", a)
		}
		if math.Abs(a.UsageRatio-0.15) > 1e-9 {
			t.Fatalf("UsageRatio 应 = 300/2000 = 0.15: %v", a.UsageRatio)
		}
	}
}

func TestTokenBudgetEvaluationLevels(t *testing.T) {
	d := openBudgetTestDB(t)
	clearGlobalBudgets(t, d)
	t.Cleanup(func() { d.Exec(`DELETE FROM token_budgets WHERE scope='global'`) })

	// 卡面验收：限额 1000，跑满 800 → warn（80%），跑满 1000 → critical。
	taskID := budgetTestTaskID()
	cleanupTaskBudgetFixture(t, d, taskID)
	lim := int64(1000)
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: taskID, TokenLimit: &lim}); err != nil {
		t.Fatal(err)
	}
	assertLevel := func(want string, wantRatio float64, when string) {
		t.Helper()
		u, err := d.EvaluateTokenBudget(taskID)
		if err != nil || u == nil {
			t.Fatalf("%s: 评估失败 %v %v", when, u, err)
		}
		if u.Level != want {
			t.Fatalf("%s: level 应 %s 得 %s（%+v）", when, want, u.Level, u)
		}
		if math.Abs(u.TokenRatio-wantRatio) > 1e-9 {
			t.Fatalf("%s: ratio 应 %v 得 %v", when, wantRatio, u.TokenRatio)
		}
		if u.TaskID != taskID {
			t.Fatalf("评估应归属本任务: %+v", u)
		}
	}
	for i := 0; i < 4; i++ { // 4×(150+50) = 800
		if err := d.InsertLLMUsage(&LLMUsage{TaskID: taskID, Worker: "worker", Model: "m",
			ProfileName: "p", InputTokens: 150, OutputTokens: 50, Status: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	assertLevel(BudgetLevelWarn, 0.8, "跑满 800")
	if err := d.InsertLLMUsage(&LLMUsage{TaskID: taskID, Worker: "worker", Model: "m",
		ProfileName: "p", InputTokens: 100, OutputTokens: 100, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	assertLevel(BudgetLevelCritical, 1.0, "跑满 1000")

	// 限额 NULL ⇒ UsageRatio=0、不告警（ok）。
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	u, err := d.EvaluateTokenBudget(taskID)
	if err != nil || u == nil {
		t.Fatal(err)
	}
	if u.TokenRatio != 0 || u.Level != BudgetLevelOK {
		t.Fatalf("限额 NULL 应 ratio=0/ok: %+v", u)
	}

	// 完全没配预算的任务 ⇒ (nil, nil)。
	other := budgetTestTaskID()
	if u2, err := d.EvaluateTokenBudget(other); err != nil || u2 != nil {
		t.Fatalf("无预算任务应 nil: %+v %v", u2, err)
	}

	// 成本维也能触发（token 不限、成本限 0.5 ⇒ 1 CNY 用量 = 200% critical）。
	costTask := budgetTestTaskID()
	cleanupTaskBudgetFixture(t, d, costTask)
	seq := budgetTestSeq.Add(1)
	mc := "tb-m-c-" + strconv.FormatInt(seq, 10)
	t.Cleanup(func() { d.Exec(`DELETE FROM llm_profile_prices WHERE profile_name=$1`, mc) })
	if err := d.SaveProfilePrice(ProfilePrice{ProfileName: mc, PerMInput: 1, PerMOutput: 1}); err != nil {
		t.Fatal(err)
	}
	costLim := 0.5
	if err := d.SetTokenBudget(TokenBudget{Scope: BudgetScopeTask, TaskID: costTask, CostLimitCNY: &costLim}); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertLLMUsage(&LLMUsage{TaskID: costTask, Worker: "worker", Model: mc,
		ProfileName: "p", InputTokens: 500_000, OutputTokens: 250_000, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	u3, err := d.EvaluateTokenBudget(costTask)
	if err != nil || u3 == nil {
		t.Fatal(err)
	}
	if u3.Level != BudgetLevelCritical || u3.TokenRatio != 0 || math.Abs(u3.CostRatio-1.5) > 1e-9 {
		t.Fatalf("成本维应 critical（0.75/0.5=1.5, token 不限）: %+v", u3)
	}
}

// TestTokenBudgetDailyWindow：daily 口径只统计 UTC 当日（昨天的用量不计入），
// per_task 全量口径照旧——同一份数据两种口径分别对账。
func TestTokenBudgetDailyWindow(t *testing.T) {
	d := openBudgetTestDB(t)
	taskID := budgetTestTaskID()
	cleanupTaskBudgetFixture(t, d, taskID)
	// 昨天 800（绕过 InsertLLMUsage 的 now() 默认，直接写 ts）。
	if _, err := d.Exec(`INSERT INTO llm_usage(task_id, worker, model, profile_name, input_tokens, output_tokens, status, ts)
VALUES ($1,'worker','m','p',800,0,'ok', now() - interval '1 day')`, taskID); err != nil {
		t.Fatal(err)
	}
	// 今天 100。
	if err := d.InsertLLMUsage(&LLMUsage{TaskID: taskID, Worker: "worker", Model: "m",
		ProfileName: "p", InputTokens: 100, OutputTokens: 0, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	lim := int64(1000)
	daily := TokenBudget{Scope: BudgetScopeTask, TaskID: taskID, Period: BudgetPeriodDaily, TokenLimit: &lim}
	ud, err := d.EvaluateTokenBudgetRow(daily)
	if err != nil {
		t.Fatal(err)
	}
	if ud.TokensUsed != 100 || ud.Level != BudgetLevelOK {
		t.Fatalf("daily 口径应只算今天 100（ok）: %+v", ud)
	}
	perTask := daily
	perTask.Period = BudgetPeriodPerTask
	up, err := d.EvaluateTokenBudgetRow(perTask)
	if err != nil {
		t.Fatal(err)
	}
	if up.TokensUsed != 900 || up.Level != BudgetLevelWarn {
		t.Fatalf("per_task 口径应全量 900（warn，800 昨日+100 今日）: %+v", up)
	}
}
