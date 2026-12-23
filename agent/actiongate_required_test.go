package agent

// GUARD-1(B+C)（0.18.106）：ActionGate 的 required 状态与可观测面。
// 独立新文件，不改既有测试。

import "testing"

func TestActionGateRequiredLifecycle(t *testing.T) {
	t.Cleanup(func() {
		SetActionGateRequired(false)
		ResetActionGateForTest()
	})

	SetActionGateRequired(false)
	ResetActionGateForTest()
	if installed, required := ActionGateStatus(); installed || required {
		t.Fatalf("复位后应为未装配/未要求，实际 %v/%v", installed, required)
	}

	InstallActionGate(ActionGateDeps{})
	if installed, _ := ActionGateStatus(); !installed {
		t.Fatal("安装后应已装配")
	}

	SetActionGateRequired(true)
	if installed, required := ActionGateStatus(); !installed || !required {
		t.Fatalf("状态应为 installed+required，实际 %v/%v", installed, required)
	}

	SetActionGateRequired(false)
	ResetActionGateForTest()
	if installed, _ := ActionGateStatus(); installed {
		t.Fatal("复位后不应已装配")
	}
}
