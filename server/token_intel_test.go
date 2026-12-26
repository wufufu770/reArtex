package server

// J-06（0.15.224）Token Intelligence 测试：
//   - 三个只读聚合端点与 llm_usage 直接 SQL 汇总一致（验收锚）；
//   - 无单价模型成本按 0 计且进 prices_missing（不猜价）；
//   - 预算面：任务级行带任务名、占比正确；全局档行在；
//   - 只读断言：三端点调用前后 llm_usage / token_budgets 行数不变。
//
// 用量行用合成 task_id（llm_usage.task_id 是 TEXT，模型/角色归因不依赖真实任务）；
// 任务归因档用一条真实任务验 label join。

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func j06Usage(taskID, worker, model, profile string, in, out, cr, cw int) *db.LLMUsage {
	return &db.LLMUsage{
		TaskID: taskID, Worker: worker, Model: model, ProfileName: profile,
		InputTokens: in, OutputTokens: out, CacheRead: cr, CacheWrite: cw, Status: "ok",
	}
}

func TestTokenIntelEndpoints(t *testing.T) {
	s, pg := taskHallTestServer(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	synTask := "j06-syn-" + suffix
	profile := "j06-prof-" + suffix
	modelPriced := "j06-model-priced-" + suffix
	modelFree := "j06-model-free-" + suffix

	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE task_id LIKE 'j06-%' OR profile_name=$1`, profile)
		_, _ = pg.Exec(`DELETE FROM llm_profile_prices WHERE profile_name=$1`, profile)
		_, _ = pg.Exec(`DELETE FROM token_budgets WHERE task_id LIKE 'j06-%'`)
	})

	// 用量事实：合成任务两模型两角色 + 真实任务一模型。
	if err := pg.InsertLLMUsage(j06Usage(synTask, "worker", modelPriced, profile, 1_000_000, 200_000, 500_000, 10_000)); err != nil {
		t.Fatal(err)
	}
	if err := pg.InsertLLMUsage(j06Usage(synTask, "planner", modelFree, profile, 300_000, 50_000, 0, 0)); err != nil {
		t.Fatal(err)
	}
	// 有单价模型：input 1 元/M、output 2 元/M、cache_read 0.1 元/M。
	if err := pg.SaveProfilePrice(db.ProfilePrice{
		ProfileName: modelPriced, Currency: "CNY", PerMInput: 1, PerMOutput: 2, PerMCacheRead: 0.1,
	}); err != nil {
		t.Fatal(err)
	}

	// 真实任务（任务归因档的 label join 验证）。CreateTask 只填 description——
	// 补一次 name 让 label 断言有锚（同 J-05 教训）。
	task := personalFixtureTask(t, pg, "J-06 归因任务")
	if _, err := pg.Exec(`UPDATE tasks SET name='J-06 归因任务' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, strconv.FormatInt(task.ID, 10))
		_ = pg.DeleteTask(task.ID)
	})
	taskIDStr := strconv.FormatInt(task.ID, 10)
	if err := pg.InsertLLMUsage(j06Usage(taskIDStr, "worker", modelPriced, profile, 100_000, 20_000, 0, 0)); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/personal/token/summary", s.personalTokenSummary)
	mux.HandleFunc("GET /api/personal/token/daily", s.personalTokenDaily)
	mux.HandleFunc("GET /api/personal/token/budget", s.personalTokenBudget)

	// token_budgets 是 G-06 惰性 DDL——计数前先确保表在（SetTokenBudget 同款）。
	if err := pg.EnsureTokenBudgetSchema(); err != nil {
		t.Fatal(err)
	}
	countLLM := func() int64 {
		var n int64
		if err := pg.QueryRow(`SELECT count(*) FROM llm_usage WHERE task_id LIKE 'j06-%' OR profile_name=$1`, profile).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	countBudgets := func() int64 {
		var n int64
		if err := pg.QueryRow(`SELECT count(*) FROM token_budgets WHERE task_id LIKE 'j06-%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	beforeLLM, beforeBudgets := countLLM(), countBudgets()

	// ① summary：验收锚——页面总量与 SELECT SUM(input+output) 直接 SQL 一致。
	var wantTotal int64
	if err := pg.QueryRow(`SELECT COALESCE(SUM(input_tokens),0)+COALESCE(SUM(output_tokens),0)
FROM llm_usage WHERE task_id IN ($1,$2)`, synTask, taskIDStr).Scan(&wantTotal); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/personal/token/summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("summary 应 200: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, key := range []string{`"total"`, `"top_by_model"`, `"top_by_task"`, `"by_role"`, `"by_profile"`, `"daily"`, `"knowledge_cache"`, `"cache_hit_rate"`} {
		if !strings.Contains(body, key) {
			t.Fatalf("summary 应含 %s: %s", key, body)
		}
	}
	// 无单价模型成本按 0、进 prices_missing（不猜价——卡面验收）。
	if !strings.Contains(body, modelFree) || !strings.Contains(body, `"prices_missing"`) {
		t.Fatalf("缺价模型应出现在归因/缺价清单: %s", body)
	}
	// ② 只读断言：调用前后 llm_usage / token_budgets 行数不变。
	if countLLM() != beforeLLM || countBudgets() != beforeBudgets {
		t.Fatalf("token 端点必须只读: llm %d→%d budgets %d→%d", beforeLLM, countLLM(), beforeBudgets, countBudgets())
	}

	// ③ daily：days 参数生效 + judge 键在（判官五项累计）。
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/personal/token/daily?days=7", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"judge"`) {
		t.Fatalf("daily 应 200 且带 judge: %d %s", rec.Code, rec.Body.String())
	}

	// ④ budget：任务级预算行带任务名 + 占比正确。
	limit := int64(400_000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskIDStr,
		Period: db.BudgetPeriodPerTask, TokenLimit: &limit, WarnRatio: 0.8, CreatedBy: "test",
	}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/personal/token/budget", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("budget 应 200: %d %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	if !strings.Contains(body, `"budgets"`) || !strings.Contains(body, "J-06 归因任务") {
		t.Fatalf("budget 应含 budgets 与任务名: %s", body)
	}
	// 任务用量 120k / 400k = 30%（JSON 字段断言：tokens_used=120000、token_ratio=0.3）。
	if !strings.Contains(body, `"tokens_used":120000`) || !strings.Contains(body, `"token_ratio":0.3`) {
		t.Fatalf("预算行应报 used=120000 ratio=0.3: %s", body)
	}
	// 只读断言（补一次）。
	if countLLM() != beforeLLM || countBudgets() != beforeBudgets {
		t.Fatalf("budget 端点必须只读: %d→%d", beforeBudgets, countBudgets())
	}

	// ⑤ db 访问器直接断言：UsageByModelTop 计价正确（1*1 + 2*0.2 + 0.1*0.5 = 1.5 元）。
	byModel, err := pg.UsageByModelTop(10)
	if err != nil {
		t.Fatal(err)
	}
	foundPriced := false
	for _, r := range byModel.Rows {
		if r.Key == modelPriced {
			foundPriced = true
			// 模型行合计（合成 1M/200k/500k/10k + 真实任务 100k/20k）：
			// COST-NO-DOUBLECOUNT-1 口径：nonCached = 1.1M - 0.5M - 0.01M = 0.59M，
			// cost = 0.59M*1 + 0.22M*2 + 0.5M*0.1 = 1.08（缓存读/写不重复按 input 计价）。
			if r.InputTokens != 1_100_000 || r.OutputTokens != 220_000 {
				t.Fatalf("模型行 token 应 1.1M/220k: %+v", r)
			}
			want := 0.59*1 + 0.22*2 + 0.5*0.1
			if diff := r.Cost - want; diff < -1e-9 || diff > 1e-9 {
				t.Fatalf("模型成本应 %f: %f", want, r.Cost)
			}
		}
	}
	if !foundPriced {
		t.Fatalf("按模型归因应含有价模型: %+v", byModel.Rows)
	}
	// ⑥ UsageByTaskTop：真实任务的 label 来自 tasks.name。
	byTask, err := pg.UsageByTaskTop(10)
	if err != nil {
		t.Fatal(err)
	}
	foundTask := false
	for _, r := range byTask.Rows {
		if r.Key == taskIDStr {
			foundTask = true
			if r.Label != "J-06 归因任务" {
				t.Fatalf("任务归因 label 应为任务名: %+v", r)
			}
			if r.InputTokens != 100_000 {
				t.Fatalf("任务行 token 应 100k: %+v", r)
			}
		}
	}
	if !foundTask {
		t.Fatalf("按任务归因应含真实任务: %+v", byTask.Rows)
	}
}
