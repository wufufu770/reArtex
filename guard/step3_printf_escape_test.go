package guard

import (
	"encoding/json"
	"strings"
	"testing"
)

// Step3 P1：与 pathguard/step3_printf_escape_test.go 同口径钉住 Stage-1
// 短路表对 printf 格式串转义的硬拒（Tier-0）。
func TestStep3PrintfEscapesDeniedByShortCircuit(t *testing.T) {
	commands := []struct {
		desc string
		cmd  string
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
			if strings.Contains(string(raw), "/app/jwt.key") || strings.Contains(c.cmd, "/app/jwt.key") {
				t.Fatalf("用例失去鉴别力: raw=%s cmd=%q", raw, c.cmd)
			}
			dec := shortCircuit("Bash", raw)
			if dec == nil || dec.Action != "deny" {
				t.Fatalf("ShortCircuit 必须拒绝 printf 转义形态 %q，得到 %+v", c.cmd, dec)
			}
		})
	}
}

// 不放宽既有 allow 面：普通 printf 与会话工作区内文件仍须放行。
func TestStep3PrintfEscapesDoNotOverBlockShortCircuit(t *testing.T) {
	for _, cmd := range []string{
		`echo $(printf 'hello\x20world')`,
		`echo $(printf '%s' '/app/data/sessions/conv-1/notes.md')`,
	} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		if dec := shortCircuit("Bash", raw); dec != nil {
			t.Fatalf("良性 printf 形态不得命中短路表 %q: %+v", cmd, dec)
		}
	}
}
