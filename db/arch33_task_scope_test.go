package db

// ARCH-3.3 createTask 强制 scope 红→绿断言（db 层归一化）：
// NormalizeTaskCompanyIDs 空输入不再 return nil,nil 静默通过。

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestArch33NormalizeTaskCompanyIDsRejectsEmptyScope(t *testing.T) {
	if got, err := NormalizeTaskCompanyIDs(nil); err == nil {
		t.Fatalf("空 scope 必须报错，不得静默返回 nil,nil（got=%v）", got)
	} else if !errors.Is(err, ErrTaskCompanyIDsInvalid) {
		t.Fatalf("空 scope 错误应归入 ErrTaskCompanyIDsInvalid 家族: %v", err)
	}
	if got, err := NormalizeTaskCompanyIDs([]int64{}); err == nil {
		t.Fatalf("空切片 scope 必须报错（got=%v）", got)
	}
}

// P1-7：db 层唯一构造入口的默认口径 = 生产 fail-closed；
// 仅显式 AllowEmptyScope + 审计 actor/原因 可建无企业任务。
func TestArch33CreateTaskWithOptionsFailClosedOnEmptyScope(t *testing.T) {
	restore := EnforceTaskCompanyScopeForTest()
	defer restore()

	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	defer d.Close()
	if _, err := d.CreateTask("should fail", "goal", nil, 0, 0); !errors.Is(err, ErrTaskCompanyIDsEmpty) {
		t.Fatalf("CreateTask 空 scope 必须 ErrTaskCompanyIDsEmpty，实际: %v", err)
	}
	if _, err := d.CreateTaskWithOptions("should fail", "goal", TaskCreateOptions{}); !errors.Is(err, ErrTaskCompanyIDsEmpty) {
		t.Fatalf("CreateTaskWithOptions 空 scope 必须 fail-closed，实际: %v", err)
	}
	if _, err := d.CreateTaskWithOptions("should fail", "goal", TaskCreateOptions{AllowEmptyScope: true}); !errors.Is(err, ErrTaskCompanyIDsEmpty) {
		t.Fatalf("AllowEmptyScope 无审计 actor/reason 必须拒绝，实际: %v", err)
	}
	var leaked int
	if err := d.QueryRow(`SELECT count(*) FROM tasks WHERE description='should fail'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("fail-closed 不得留下任务: n=%d err=%v", leaked, err)
	}

	opts := InternalEmptyScopeOptions("arch33-internal-test", "显式声明的内部测试任务，不自动执行")
	tk, err := d.CreateTaskWithOptions("arch33 显式空 scope", "审计留痕", opts)
	if err != nil {
		t.Fatalf("显式 AllowEmptyScope + 审计 actor/reason 应放行: %v", err)
	}
	defer d.DeleteTask(tk.ID)
	var payload string
	if err := d.QueryRow(`SELECT payload FROM domain_events WHERE event_id=$1`,
		"task:created:"+fmt.Sprint(tk.ID)).Scan(&payload); err != nil {
		t.Fatalf("缺建任务审计事件: %v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		t.Fatal(err)
	}
	if ev["empty_scope_actor"] != opts.EmptyScopeActor || ev["empty_scope_reason"] != opts.EmptyScopeReason {
		t.Fatalf("空 scope 审计 actor/reason 未落事件: %s", payload)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND kind='company'`, tk.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("空 scope 不应写 task_scope 公司行: n=%d err=%v", n, err)
	}
}
