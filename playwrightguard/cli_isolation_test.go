package playwrightguard

import (
	"strings"
	"testing"
)

// P1-8 Bash 侧 CLI 隔离识别器单测：只认命令位置的 playwright-cli / npx playwright /
// playwright，不误伤普通 npm/npx 与正文里含 playwright 字样的命令。
func TestCheckCLIIsolation(t *testing.T) {
	var denied, allowed []string
	for _, tc := range []struct {
		cmd  string
		want string // "" = 放行；否则期望的违规原因
	}{
		// 持久化 / 无隔离 → 拒绝
		{"playwright-cli open --persistent", "persistent-profile"},
		{"playwright-cli open --profile=/tmp/p", "persistent-profile"},
		{"playwright-cli open --profile /tmp/p", "persistent-profile"},
		{"playwright-cli open --user-data-dir=/tmp/p --isolated", "persistent-profile"},
		{"npx --no-install playwright screenshot --persistent https://example.com", "persistent-profile"},
		{"npx playwright open --isolated --profile=/tmp/p", "persistent-profile"},
		{"playwright screenshot --isolated", ""},
		{"playwright open https://example.com", "missing-isolated"},
		{"npx playwright --version", "missing-isolated"},
		{"npx -y playwright@1.50.0 screenshot https://example.com", "missing-isolated"},
		{"npm exec -- playwright screenshot", "missing-isolated"},
		{"node /opt/node_modules/.bin/playwright-cli open --persistent", "persistent-profile"},
		{"env FOO=1 timeout 30s playwright-cli open --persistent", "persistent-profile"},
		{"bash -lc 'playwright-cli open --persistent'", "persistent-profile"},
		{"echo $(playwright-cli open --persistent)", "persistent-profile"},
		{"playwright-cli --isolated open && playwright-cli click e1", "missing-isolated"},
		{"P=--persistent; playwright-cli open $P", "persistent-profile"},
		// 显式隔离且无持久化标志 → 放行
		{"playwright-cli --isolated open", ""},
		{"npx --no-install playwright screenshot --isolated https://example.com", ""},
		{"bash -lc 'playwright-cli --isolated open'", ""},
		// 非 Playwright CLI → 放行
		{"npm install --no-save lodash", ""},
		{"npm install -g @playwright/cli@latest", ""},
		{"npx --no-install prettier --write .", ""},
		{"npx tsc --noEmit", ""},
		{"grep -n playwright-cli skills/playwright-cli/SKILL.md", ""},
		{"echo 'playwright-cli open --persistent'", ""},
		{"cat notes.md", ""},
	} {
		err := CheckCLIIsolation(tc.cmd)
		if tc.want == "" {
			if err != nil {
				t.Errorf("命令 %q 不应被拒：%v", tc.cmd, err)
			}
			allowed = append(allowed, tc.cmd)
			continue
		}
		cliErr, ok := err.(*CLIIsolationError)
		if !ok {
			t.Errorf("命令 %q 应返回 *CLIIsolationError，实得 %v", tc.cmd, err)
			continue
		}
		if cliErr.Reason != tc.want {
			t.Errorf("命令 %q 期望原因 %q，实得 %q", tc.cmd, tc.want, cliErr.Reason)
		}
		if !strings.Contains(err.Error(), "--isolated") {
			t.Errorf("拒绝提示应包含 --isolated 口径：%v", err)
		}
		denied = append(denied, tc.cmd)
	}
	if len(denied) == 0 || len(allowed) == 0 {
		t.Fatal("用例集失衡")
	}
}
