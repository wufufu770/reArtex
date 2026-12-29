package playwrightguard

import (
	"strings"
	"testing"
)

// P1-8 Bash 侧禁止直起 Playwright CLI（含显式 --isolated），强制走 MCP 隔离通道；
// 不误伤普通 npm/npx 与纯文本查看命令。
func TestCheckCLIIsolation(t *testing.T) {
	const forbidden = "bash-cli-forbidden"
	var denied, allowed []string
	for _, tc := range []struct {
		cmd  string
		want string // "" = 放行；否则期望的违规原因
	}{
		// 直接 / 包装 / 持久化 / 无隔离 / 显式 --isolated 一律拒绝
		{"playwright-cli open --persistent", forbidden},
		{"playwright-cli open --profile=/tmp/p", forbidden},
		{"playwright-cli open --user-data-dir=/tmp/p --isolated", forbidden},
		{"npx --no-install playwright screenshot --persistent https://example.com", forbidden},
		{"npx playwright open --isolated --profile=/tmp/p", forbidden},
		{"playwright screenshot --isolated", forbidden},
		{"playwright open https://example.com", forbidden},
		{"npx playwright --version", forbidden},
		{"npx -y playwright@1.50.0 screenshot https://example.com", forbidden},
		{"npm exec -- playwright screenshot", forbidden},
		{"node /opt/node_modules/.bin/playwright-cli open --persistent", forbidden},
		{"env FOO=1 timeout 30s playwright-cli open --persistent", forbidden},
		{"bash -lc 'playwright-cli open --persistent'", forbidden},
		{"echo $(playwright-cli open --persistent)", forbidden},
		{"playwright-cli --isolated open && playwright-cli click e1", forbidden},
		{"playwright-cli --isolated open", forbidden},
		{"npx --no-install playwright screenshot --isolated https://example.com", forbidden},
		{"bash -lc 'playwright-cli --isolated open'", forbidden},
		// 词法闸绕过面（eval / 脚本 / 解释器 / xargs / 进程替换 / 深度嵌套 / here-string / 包装器）
		{"eval \"playwright-cli open --persistent\"", forbidden},
		{"bash /tmp/p.sh # playwright-cli", forbidden},
		{"python3 -c 'import subprocess; subprocess.run([\"playwright-cli\",\"open\",\"--persistent\"])'", forbidden},
		{"printf '%s\\n' 'playwright-cli open --persistent' | xargs -I{} sh -c '{}'", forbidden},
		{"diff <(playwright-cli open --persistent) /dev/null", forbidden},
		{"bash -c $'playwright-cli open --persistent'", forbidden},
		{"bash <<< \"playwright-cli open --persistent\"", forbidden},
		{"nice -n 10 playwright-cli open --persistent", forbidden},
		{"echo $(echo $(echo $(echo $(echo $(playwright-cli open --persistent)))))", forbidden},
		// 非 Playwright CLI → 放行
		{"npm install --no-save lodash", ""},
		{"npm install -g @playwright/cli@latest", ""},
		{"npx --no-install prettier --write .", ""},
		{"npx tsc --noEmit", ""},
		{"grep -n playwright-cli skills/playwright-cli/SKILL.md", ""},
		{"echo 'playwright-cli open --persistent'", ""},
		{"cat notes.md", ""},
		{"bash -lc", ""},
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
		if !strings.Contains(err.Error(), "--isolated") || !strings.Contains(err.Error(), "MCP") {
			t.Errorf("拒绝提示应说明 --isolated 与 MCP 隔离口径：%v", err)
		}
		denied = append(denied, tc.cmd)
	}
	if len(denied) == 0 || len(allowed) == 0 {
		t.Fatal("用例集失衡")
	}
}
