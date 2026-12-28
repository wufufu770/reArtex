package pathguard

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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
		`printf -v p 'hello\x20world'; echo "$p"`,
		`echo $(printf '%b' 'hello\x20world')`,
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

// S3-22D P2：大量未闭合 `$(` 不得触发二次方全量回扫（100KB 级输入 <1s 完成）。
func TestStep3PrintfUnclosedSubstNoQuadDoS(t *testing.T) {
	cmd := strings.Repeat("$(", 50000) + "printf"
	raw, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = CheckInputPaths("Bash", raw, "/app/data/sessions/conv-1")
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("CheckInputPaths 对 %d 字节未闭合 $( 输入耗时 %s（≥1s，疑似二次方扫描 DoS）", len(raw), elapsed)
	}
}

// S3-23C P2：长格式串 + 多参数循环重扫不得触发 O(|format|×|args|) CPU DoS
// （80KB 级输入 <1s 完成）。
func TestStep3PrintfRepeatedFormatNoCPUDoS(t *testing.T) {
	const n = 4000
	cmd := `cat $(printf '` + strings.Repeat("a", n) + `%s'` + strings.Repeat(" x", n) + `) #` + strings.Repeat(" pad", 17000)
	raw, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = CheckInputPaths("Bash", raw, "/app/data/sessions/conv-1")
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("CheckInputPaths 对 %d 字节长格式多参数 printf 输入耗时 %s（≥1s，疑似 O(|format|×|args|) DoS）", len(raw), elapsed)
	}
}

// S3-24C 发现 1（P1）：非法 printf 转换字符（如 %p / %m）使 printfParseDirective
// 返回 argCount=0，compilePrintfFormat 仍生成 spec!=0 的 printfSeg，printfFormat
// 取 args[ai+seg.argCount-1] 变成 args[-1] 越界 panic；Stage-1 CheckInputPaths 与
// guard.ShortCircuit 双入口可达且 Stage-1 无 recover。此处钉住无 panic 且良性放行。
func TestStep3PrintfInvalidConversionNoPanic(t *testing.T) {
	for _, cmd := range []string{
		`cat $(printf '%p')`,
		`cat $(printf '%m')`,
		`cat $(printf '%p' '/app/data/sessions/conv-1/notes.md')`,
		`cat $(printf '%m' 'hello')`,
		`cat $(printf '%05p' 'hello')`,
		`printf -v p '%p'; echo "$p"`,
	} {
		raw, err := json.Marshal(map[string]string{"command": cmd})
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckInputPaths("Bash", raw, "/app/data/sessions/conv-1"); err != nil {
			t.Fatalf("良性 printf 非法转换形态被误拒 %q: %v", cmd, err)
		}
	}
	// 直接钉住 printfFormat：零/负 argCount 指令不得消费参数，也不得越界取 args[-1]。
	for _, tc := range []struct {
		format string
		args   []string
	}{
		{"%p", nil},
		{"%m", nil},
		{"%p", []string{"x"}},
		{"a%p%sb", []string{"x"}},
		{"%05m", []string{"x"}},
	} {
		_ = printfFormat(tc.format, tc.args)
	}
}
