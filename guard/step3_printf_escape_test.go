package guard

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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
		// S3-22D：1/2/3 闭合后的 P1 残余绕过（均产出 /app/jwt.key）。
		{"带引号 %b", `cat $(printf '%b' '/app/jwt\x2ekey')`},
		{"%b 多参数重复格式", `cat $(printf %b '/app/jwt' '\x2ekey')`},
		{"%s%b 多参数复合格式", `cat $(printf '%s%b' /app/jwt '\x2ekey')`},
		{"顶层 printf -v 赋值", `printf -v p '/app/jwt\x2ekey'; cat "$p"`},
		{"替换体内 printf -v 赋值", `cat $(printf -v p '/app/jwt\x2ekey'; printf '%s' "$p")`},
		{"嵌套命令替换", `cat $(printf '%s' "$(printf '/app/jwt\x2ekey')")`},
		{"%b 八进制 \\0NNN", `cat $(printf '%b' '/app/jwt\0056key')`},
		{"printf \\u 1-4 位十六进制", `cat $(printf '/app/jwt\u2ekey')`},
		{"printf \\U 1-8 位十六进制", `cat $(printf '/app/jwt\U2ekey')`},
		// S3-23C：1/2/3 修复 0.18.482 后的 Tier-0 printf 模拟残余。
		{"$'...\\'' 失配致后续 printf 解码失明", `cat $(printf '%s' $'a\'b') $(printf '/app/jwt\x2ekey')`},
		{"动态宽度 %*b", `cat $(printf '%*b' 1 '/app/jwt\x2ekey')`},
		{"动态精度 %.*b", `cat $(printf '%.*b' 12 '/app/jwt\x2ekey')`},
		{"动态宽+精度 %*.*b", `cat $(printf '%*.*b' 1 12 '/app/jwt\x2ekey')`},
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
		`printf -v p 'hello\x20world'; echo "$p"`,
		`echo $(printf '%b' 'hello\x20world')`,
	} {
		raw, _ := json.Marshal(map[string]string{"command": cmd})
		if dec := shortCircuit("Bash", raw); dec != nil {
			t.Fatalf("良性 printf 形态不得命中短路表 %q: %+v", cmd, dec)
		}
	}
}

// S3-22D P2：短路表对大量未闭合 `$(` 同样不得二次方卡死（100KB 级输入 <1s）。
func TestStep3PrintfUnclosedSubstNoQuadDoSShortCircuit(t *testing.T) {
	cmd := strings.Repeat("$(", 50000) + "printf"
	raw, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = shortCircuit("Bash", raw)
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("shortCircuit 对 %d 字节未闭合 $( 输入耗时 %s（≥1s，疑似二次方扫描 DoS）", len(raw), elapsed)
	}
}

// S3-23C P2：短路表对长格式多参数 printf 同样不得触发 O(|format|×|args|) DoS。
func TestStep3PrintfRepeatedFormatNoCPUDoSShortCircuit(t *testing.T) {
	const n = 4000
	cmd := `cat $(printf '` + strings.Repeat("a", n) + `%s'` + strings.Repeat(" x", n) + `) #` + strings.Repeat(" pad", 17000)
	raw, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = shortCircuit("Bash", raw)
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("shortCircuit 对 %d 字节长格式多参数 printf 输入耗时 %s（≥1s，疑似 O(|format|×|args|) DoS）", len(raw), elapsed)
	}
}
