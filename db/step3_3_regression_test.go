package db

import (
	"strconv"
	"testing"
)

// STEP3-3 C-P1-9：全局预算按入参 taskID 归因，不能因预算行 TaskID="" 恒算 0。
func TestGlobalBudgetEvaluatesTaskUsage(t *testing.T) {
	d := openTestDB(t)
	if err := d.EnsureTokenBudgetSchema(); err != nil {
		t.Fatal(err)
	}
	task, err := d.CreateTask("STEP3-3 global budget", "usage", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, task.ID)
		_, _ = d.Exec(`DELETE FROM token_budgets WHERE scope='global' AND period='per_task'`)
		_ = d.DeleteTask(task.ID)
	})
	lim := int64(100)
	taskKey := strconv.FormatInt(task.ID, 10)
	if err := d.SetTokenBudget(TokenBudget{
		Scope: BudgetScopeGlobal, Period: BudgetPeriodPerTask, TokenLimit: &lim, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertLLMUsage(&LLMUsage{TaskID: taskKey, InputTokens: 150, OutputTokens: 50, Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	usage, err := d.EvaluateTokenBudget(taskKey)
	if err != nil || usage == nil {
		t.Fatalf("EvaluateTokenBudget: %+v err=%v", usage, err)
	}
	if usage.Scope != BudgetScopeGlobal || usage.TokensUsed != 200 || usage.Level == "ok" {
		t.Fatalf("全局预算评估失效: scope=%s used=%d level=%s", usage.Scope, usage.TokensUsed, usage.Level)
	}
}

// STEP3-3 C-P2-27：URL 资产腿只匹配 host，不把 path/query 中的外部域名误判范围内。
func TestAssetIDsForHostMatchesURLHostOnly(t *testing.T) {
	d := openTestDB(t)
	const urlVal = "https://api.example.com/v1?next=https://evil.outside.com/x"
	var id int64
	if err := d.QueryRow(`INSERT INTO assets (type,app_name,url,domain) VALUES ('endpoint','edge', $1,'api.example.com') RETURNING id`,
		urlVal).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, id) })
	ids, err := d.Assets().assetIDsForHost("evil.outside.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range ids {
		if got == id {
			t.Fatal("query 参数中的外部域名被误判为资产 host")
		}
	}
	ids, err = d.Assets().assetIDsForHost("api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, got := range ids {
		if got == id {
			found = true
		}
	}
	if !found {
		t.Fatal("真实 URL host 未被解析")
	}
}
