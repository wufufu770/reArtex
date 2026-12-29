package sod

import (
	"testing"
)

// 红断言：解释器/包装器内联写面不被 readOnlyCommand 误判为无写面，
// 从而不能清掉 outside_write 类别跳过 scope 审核。
func TestInterpreterInlineWriteNotTreatedReadOnly(t *testing.T) {
	for _, cmd := range []string{
		`python3 -c 'import os; os.open("/app/data/tasks/9/x", 2)'`,
		`bash -c 'install /tmp/a /etc/cron.d/x'`,
	} {
		if readOnlyCommand(cmd) {
			t.Fatalf("含内联写面的命令不得判严格只读: %s", cmd)
		}
	}
	if !readOnlyCommand(`cat /app/data/tasks/9/a.md`) {
		t.Fatal("严格只读命令 cat 应放行")
	}
}
