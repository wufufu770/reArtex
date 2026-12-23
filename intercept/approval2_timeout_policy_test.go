package intercept

// APPROVAL-2（0.18.125）：judge ask 超时的生效值收敛（纯函数）。独立新文件，
// 不改既有测试。

import "testing"

func TestEffectiveJudgeAskTimeout(t *testing.T) {
	cases := []struct {
		name       string
		enabled    bool
		secs       int
		action     string
		wantSecs   int
		wantAction string
	}{
		{"禁用时 2s/allow 收敛为 60s/deny", false, 2, "allow", 60, "deny"},
		{"禁用时 60s/allow 动作改 deny", false, 60, "allow", 60, "deny"},
		{"禁用时 120s/deny 保持", false, 120, "deny", 120, "deny"},
		{"启用时保持存储值", true, 30, "allow", 30, "allow"},
		{"启用时 0 走默认", true, 0, "deny", defaultJudgeAskTimeoutSecs, "deny"},
		{"启用时非法动作走默认", true, 30, "bogus", 30, defaultJudgeAskTimeoutAction},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			secs, action := effectiveJudgeAskTimeout(c.enabled, c.secs, c.action)
			if secs != c.wantSecs || action != c.wantAction {
				t.Fatalf("effectiveJudgeAskTimeout(%v,%d,%q) = (%d,%q)，期望 (%d,%q)",
					c.enabled, c.secs, c.action, secs, action, c.wantSecs, c.wantAction)
			}
		})
	}
}
