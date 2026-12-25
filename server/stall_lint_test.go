package server

// STALL-LINT-1：CI/回归自动执行 scripts/stall_lint.py（只读 5 项卡死静态检查）。

import (
	"os/exec"
	"testing"
)

func TestStallLintChecksPass(t *testing.T) {
	out, err := exec.Command("python3", "../scripts/stall_lint.py").CombinedOutput()
	if err != nil {
		t.Fatalf("stall_lint 不通过: %v\n%s", err, out)
	}
}
