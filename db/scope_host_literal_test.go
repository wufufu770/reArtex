package db

import "testing"

// STEP3 C-P1-1：root_domain 后缀匹配必须逐字比较，不能把 ts.domain 当 LIKE 模式，
// 否则含 '_' 的非 ICANN 域名（api_test.local）会把 x.apiXtest.local 误判在范围内。
func TestScopeHostRootDomainLiteralSuffix(t *testing.T) {
	d := openTestDB(t)
	task, err := d.CreateTask("STEP3 C-P1-1", "root_domain literal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM task_scope WHERE task_id=$1`, task.ID)
		_ = d.DeleteTask(task.ID)
	})
	if _, err := d.Exec(`INSERT INTO task_scope (task_id,kind,domain,value) VALUES ($1,'root_domain','api_test.local','api_test.local')`, task.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"api_test.local", true},
		{"x.api_test.local", true},
		{"x.apiXtest.local", false}, // '_' 不得当单字符通配
		{"apiXtest.local", false},
		{"evil.local", false},
	} {
		got, err := d.Assets().scopeHostDirectHit(task.ID, tc.host)
		if err != nil || got != tc.want {
			t.Fatalf("host=%q got=%v want=%v err=%v", tc.host, got, tc.want, err)
		}
	}
}
