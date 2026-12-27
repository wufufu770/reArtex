package pathguard

import (
	"encoding/json"
	"strings"
	"testing"
)

// Step3 P1：Bash printf 格式串转义绕过 Tier-0 凭据硬拒。
//
// 现状证据：raw 与 intercept.NormalizeToolInput 解码后的命令文本均不含字面
// `/app/jwt.key`；guard.platformCredentialRe / platformCredentialLooseRe 与
// pathguard.AnsiCQuoteSources（只识别 $'...' / $"..."，不识别 $(printf ...) /
// `printf ...`）都无法现形，Stage-1 CheckInputPaths 与 guard 短路表同时放行。
// 这些形态在 Bash 执行期都会真实产出 /app/jwt.key。
func TestStep3PrintfEscapesDeniedByCheckInputPaths(t *testing.T) {
	commands := []struct {
		desc string
		cmd  string // 执行侧 shell 看到的命令（Go 字符串字面量）
	}{
		{"printf hex", `cat $(printf '/app/jwt\x2ekey')`},
		{"内联 printf hex", `cat /app/jwt$(printf '\x2e')key`},
		{"printf %b hex", `cat $(printf %b '/app/jwt\x2ekey')`},
		{"printf octal", `cat $(printf '/app/jwt\056key')`},
		{"printf \\uHHHH", `cat $(printf '/app/jwt\u002ekey')`},
		{"反引号 printf", "cat `printf '/app/jwt\\x2ekey'`"},
		{"printf %b octal 内联", `cat /app/jwt$(printf %b '\056')key`},
	}
	for _, c := range commands {
		t.Run(c.desc, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"command": c.cmd})
			if err != nil {
				t.Fatal(err)
			}
			// 前置条件：原始字节与 JSON 解码后的文本都不含字面秘密路径。
			if strings.Contains(string(raw), "/app/jwt.key") {
				t.Fatalf("用例失去鉴别力，raw 已含字面路径: %s", raw)
			}
			if strings.Contains(c.cmd, "/app/jwt.key") {
				t.Fatalf("用例失去鉴别力，命令文本已含字面路径: %q", c.cmd)
			}
			if err := CheckInputPaths("Bash", raw, "/app/data/sessions/conv-1"); err == nil {
				t.Fatalf("CheckInputPaths 必须拒绝 printf 转义形态 %q，实际放行", c.cmd)
			}
		})
	}
}

// 负向：不带转义的普通 printf 与不含秘密路径的 printf 不得误伤。
func TestStep3PrintfEscapesDoNotOverBlock(t *testing.T) {
	for _, cmd := range []string{
		`echo $(printf 'hello\x20world')`,
		`echo $(printf '%s' '/app/data/sessions/conv-1/notes.md')`,
		`cat /app/data/sessions/conv-1/jwt.key`,
	} {
		raw, err := json.Marshal(map[string]string{"command": cmd})
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckInputPaths("Bash", raw, "/app/data/sessions/conv-1"); err != nil {
			t.Fatalf("良性 printf 形态被误拒 %q: %v", cmd, err)
		}
	}
}
