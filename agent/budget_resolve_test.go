package agent

// BUDGET-1（0.18.105）：运行时预算限额的单源解析。独立新文件，不改既有测试。

import "testing"

func TestResolveRunBudget(t *testing.T) {
	cases := []struct {
		name       string
		budget     int64
		profile    int64
		wantLimit  int64
		wantScoped bool
	}{
		{"token_budgets 优先于档位", 500_000, 800_000, 500_000, false},
		{"无预算行时用档位硬预算", 0, 800_000, 800_000, true},
		{"两者都没有则不挂预算", 0, 0, 0, false},
		{"全局兜底也是 token_budgets 口径", 100_000, 0, 100_000, false},
		{"负数视为无", -1, 800_000, 800_000, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			limit, scoped := resolveRunBudget(c.budget, c.profile)
			if limit != c.wantLimit || scoped != c.wantScoped {
				t.Fatalf("resolveRunBudget(%d,%d) = (%d,%v)，期望 (%d,%v)",
					c.budget, c.profile, limit, scoped, c.wantLimit, c.wantScoped)
			}
		})
	}
}
