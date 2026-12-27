package shellcmd_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/internal/shellcmd"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// Step3 十九轮独立审计 P0-1 词法层（Tier-0，需 A-16）：
//
// 现状静态推演（先钉断言时的失败点，未跑 go test）：
//   - internal/shellcmd/parse.go:69-85 TokenizeArgvLegacy 只认 ' / " / \，
//     `cat $'/app/jwt\x2ekey'` 的 `$` 落默认分支、`'` 仅切换 sq，`\x2e` 原样保留，
//     得到 argv=["cat", `$/app/jwt\x2ekey`] 而非 ["/app/jwt.key"]；
//   - internal/shellcmd/enhanced.go:201-288 splitSegmentTokens 同口径，
//     Parse 的 Segment 也没有 HasAnsiC 字段；
//   - internal/shellcmd/readonly.go:91-125 ReadOnly 与 :305-353 NoWriteSurface
//     因此把 `cat $'/app/jwt\x2ekey'` 视作 `cat` 纯只读（true），`git branch $'-D' main`
//     视作 `git branch $-D main` 纯只读（true），`$'git' branch -D main` 在
//     NoWriteSurface 里因 argv[0]=`$git` 未知且无写指示符而判 true；
//     三层凭据护栏按解码 argv 匹配不到 `/app/jwt.key`，执行面 `bash -c` 却实读该文件；
//   - enhanced.go:253-261 仅剥离词尾数字，`cat file1>out` 会把 `file1` 削成 `file`。
//
// 本文件断言先于实现写入，修复后全部成立；只收紧不放宽任何既有只读形态。
func TestStep3_19AnsiCArgvDecodedByBothTokenizers(t *testing.T) {
	cases := []struct {
		cmd      string
		wantArgv []string
		ansiC    bool
	}{
		{`cat $'/app/jwt\x2ekey'`, []string{"cat", "/app/jwt.key"}, true},
		{`cat $'/app/jwt\057key'`, []string{"cat", "/app/jwt/key"}, true},
		{`echo $'\x41\u0042\103'`, []string{"echo", "ABC"}, true},
		{`echo $'a\tb\nc\'d\\e'`, []string{"echo", "a\tb\nc'd\\e"}, true},
		{`echo pre$'\x2e'post`, []string{"echo", "pre.post"}, true},
		{`echo $'a b' c`, []string{"echo", "a b", "c"}, true},
		{`echo $'' x`, []string{"echo", "", "x"}, true},
		// $"..." 按双引号处理：不做 ANSI-C 解码，也不置 HasAnsiC。
		{`cat $"/app/jwt.key"`, []string{"cat", "/app/jwt.key"}, false},
		{`echo $"a b"`, []string{"echo", "a b"}, false},
		{`echo "plain" '$literal'`, []string{"echo", "plain", "$literal"}, false},
	}

	for _, tc := range cases {
		legacyArgv, legacyAnsiC := shellcmd.TokenizeArgvLegacyWithAnsiC(tc.cmd)
		if !reflect.DeepEqual(legacyArgv, tc.wantArgv) || legacyAnsiC != tc.ansiC {
			t.Errorf("legacy argv/HasAnsiC 未按 shell 还原: %q = (%v,%v)，期望 (%v,%v)",
				tc.cmd, legacyArgv, legacyAnsiC, tc.wantArgv, tc.ansiC)
		}
		if got := shellcmd.TokenizeArgvLegacy(tc.cmd); !reflect.DeepEqual(got, tc.wantArgv) {
			t.Errorf("TokenizeArgvLegacy 应同口径还原: %q = %v，期望 %v", tc.cmd, got, tc.wantArgv)
		}

		p := shellcmd.Parse(tc.cmd)
		if !p.OK || len(p.Segments) != 1 {
			t.Errorf("Parse 应成功且单段: %q（%+v）", tc.cmd, p)
			continue
		}
		seg := p.Segments[0]
		if !reflect.DeepEqual(seg.Argv, tc.wantArgv) || seg.HasAnsiC != tc.ansiC {
			t.Errorf("Parse argv/HasAnsiC 未按 shell 还原: %q = (%v,%v)，期望 (%v,%v)",
				tc.cmd, seg.Argv, seg.HasAnsiC, tc.wantArgv, tc.ansiC)
		}
	}

	// $"..." 不得按 ANSI-C 解码 \x2e 为点（双引号语义，不置 HasAnsiC）。
	p := shellcmd.Parse(`cat $"/app/jwt\x2ekey"`)
	if !p.OK || len(p.Segments) != 1 || p.Segments[0].HasAnsiC {
		t.Fatalf(`$"..." 应可解析且不置 HasAnsiC: %+v`, p)
	}
	if got := p.Segments[0].Argv; len(got) != 2 || got[0] != "cat" || got[1] == "/app/jwt.key" {
		t.Errorf(`$"..." 不得解码 ANSI-C 转义: %v`, got)
	}
}

// HasAnsiC 一律 fail-closed：即便解码后的命令行本身看似纯只读也不豁免；
// git branch -D 与 $'git' 构造的写命令同样不得借词法差异绕过。
func TestStep3_19AnsiCFailClosedReadOnly(t *testing.T) {
	for _, cmd := range []string{
		`cat $'/app/jwt\x2ekey'`,
		`cat $'/etc/hosts'`,
		`cat $'/dev/null'`,
		`echo $'hello'`,
		`git branch $'-D' main`,
		`$'git' branch -D main`,
		`git $'branch' -D main`,
	} {
		if ok, why := shellcmd.ReadOnly(cmd); ok || why != "ansi_c_quoting" {
			t.Errorf("HasAnsiC 命令必须 fail-closed 只读: %q = (%v,%q)，期望 (false,ansi_c_quoting)", cmd, ok, why)
		}
		if ok, why := shellcmd.NoWriteSurface(cmd); ok || why != "ansi_c_quoting" {
			t.Errorf("HasAnsiC 命令必须 fail-closed 无写面: %q = (%v,%q)，期望 (false,ansi_c_quoting)", cmd, ok, why)
		}
	}

	// 双引号形态与双引号内的字面 $'...' 不得被误判为 ANSI-C 引用。
	for _, cmd := range []string{`cat $"/etc/hosts"`, `echo "$'not ansi'"`, `cat /etc/hosts`} {
		if ok, why := shellcmd.ReadOnly(cmd); !ok {
			t.Errorf("非 ANSI-C 只读形态不得误拒: %q（%s）", cmd, why)
		}
		if ok, why := shellcmd.NoWriteSurface(cmd); !ok {
			t.Errorf("非 ANSI-C 无写面形态不得误拒: %q（%s）", cmd, why)
		}
	}
}

// 不闭合的 ANSI-C 引用必须 fail-closed（与未闭合引号同口径）。
func TestStep3_19AnsiCUnclosedFailsClosed(t *testing.T) {
	if argv, _ := shellcmd.TokenizeArgvLegacyWithAnsiC(`cat $'/app/jwt\x2ekey`); argv != nil {
		t.Errorf("未闭合 $'...' 的 legacy argv 必须为 nil: %v", argv)
	}
	if p := shellcmd.Parse(`cat $'/app/jwt\x2ekey`); p.OK {
		t.Errorf("未闭合 $'...' 不得 Parse 成功: %+v", p)
	}
	if ok, _ := shellcmd.ReadOnly(`cat $'/app/jwt\x2ekey`); ok {
		t.Error("未闭合 $'...' 不得判只读")
	}
	if ok, _ := shellcmd.NoWriteSurface(`cat $'/app/jwt\x2ekey`); ok {
		t.Error("未闭合 $'...' 不得判无写面")
	}
}

// 紧贴重定向与 fd 剥离语义保持不动，并修正「仅整词全数字才当 fd」：
// `cat file1>out` 不得把 file1 削成 file。
func TestStep3_19TightRedirNumericFdBoundary(t *testing.T) {
	cases := []struct {
		cmd      string
		wantArgv []string
		wantOp   string
		wantTgt  string
	}{
		{`cat file1>out`, []string{"cat", "file1"}, ">", "out"},
		{`cat 2>/tmp/x`, []string{"cat"}, ">", "/tmp/x"},
		{`echo hi 2>&1`, []string{"echo", "hi"}, ">&", "1"},
		{`cat /etc/hosts x>/tmp/pwn`, []string{"cat", "/etc/hosts", "x"}, ">", "/tmp/pwn"},
	}
	for _, tc := range cases {
		p := shellcmd.Parse(tc.cmd)
		if !p.OK || len(p.Segments) != 1 {
			t.Errorf("Parse 应成功且单段: %q（%+v）", tc.cmd, p)
			continue
		}
		seg := p.Segments[0]
		if !reflect.DeepEqual(seg.Argv, tc.wantArgv) {
			t.Errorf("argv 不得削去词尾数字: %q = %v，期望 %v", tc.cmd, seg.Argv, tc.wantArgv)
		}
		if len(seg.Redirs) != 1 || seg.Redirs[0].Op != tc.wantOp || seg.Redirs[0].Target != tc.wantTgt {
			t.Errorf("Redirs 应剥离紧贴重定向: %q = %v，期望 (%q,%q)", tc.cmd, seg.Redirs, tc.wantOp, tc.wantTgt)
		}
	}
	if ok, _ := shellcmd.ReadOnly(`cat file1>out`); ok {
		t.Error("写重定向不得判只读")
	}
	if ok, why := shellcmd.ReadOnly(`echo hi 2>&1`); !ok {
		t.Errorf("fd 复制形态仍应只读: %s", why)
	}
}

// 与既有 curl 写方法/写面识别链保持一致：解码后的 $'\x44ELETE' 仍应还原为 DELETE。
func TestStep3_19CurlAnsiCStillRecognized(t *testing.T) {
	cmd := `curl -X $'\x44ELETE' https://crt.sh/?q=x`
	p := shellcmd.Parse(cmd)
	if !p.OK || len(p.Segments) != 1 || len(p.Segments[0].Argv) != 4 || p.Segments[0].Argv[2] != "DELETE" {
		t.Fatalf("curl ANSI-C 方法应由词法层解码为 DELETE: %+v", p)
	}
	if !p.Segments[0].HasAnsiC {
		t.Fatal("curl 用例的 $'...' 应置 HasAnsiC")
	}
	d, w, hit := sodpolicy.CurlArgvWriteSurface(cmd)
	if !d || !w || !strings.Contains(hit, "DELETE") {
		t.Errorf("argv 级写面应还原破坏方法 DELETE: d=%v w=%v hit=%q", d, w, hit)
	}
}
