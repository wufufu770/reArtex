package shellcmd

// C-SHL-2（0.18.112）：增强解析的边界用例。

import (
	"reflect"
	"testing"
)

func TestParseSegmentation(t *testing.T) {
	cases := []struct {
		name string
		in   string
		n    int
	}{
		{"引号外反斜杠转义不切段", `echo a\; rm x`, 1},
		{"2>&1 的 & 不切段", `cat x 2>&1 | head`, 2},
		{"引号内分隔符不切", `echo 'a|b'; ls`, 2},
		{"命令替换内的分隔符不切", `echo $(a; b)`, 1},
		{"反引号内的分隔符不切", "echo `a; b`", 1},
		{"进程替换不切", `diff <(a; b) x`, 1},
		{"&& 与 || 切段", `a && b || c`, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Parse(c.in)
			if !p.OK {
				t.Fatalf("应能解析: %q", c.in)
			}
			if len(p.Segments) != c.n {
				t.Fatalf("%q 应切 %d 段，实际 %d: %+v", c.in, c.n, len(p.Segments), p.Segments)
			}
		})
	}
}

func TestParseUnclosedFails(t *testing.T) {
	for _, in := range []string{`rm "a`, `echo $(a`, "echo `a"} {
		if p := Parse(in); p.OK {
			t.Fatalf("不闭合应 OK=false: %q", in)
		}
	}
}

func TestParseHeredocBodyNotSegments(t *testing.T) {
	p := Parse("cat <<EOF\nrm -rf /\nEOF\nls")
	if !p.OK || len(p.Segments) != 2 {
		t.Fatalf("heredoc 正文不得成为命令段: ok=%v segs=%+v", p.OK, p.Segments)
	}
	if !p.Segments[0].HasHeredoc {
		t.Fatal("首段应标记 HasHeredoc")
	}
	if p.Segments[1].Argv[0] != "ls" {
		t.Fatalf("第二段应为 ls: %+v", p.Segments[1])
	}
}

func TestParseSubstMarked(t *testing.T) {
	p := Parse("echo $(rm x)")
	if !p.OK || len(p.Segments) != 1 || !p.Segments[0].HasSubst {
		t.Fatalf("应标记 HasSubst: %+v", p)
	}
}

func TestParseRedirections(t *testing.T) {
	p := Parse("cat x > out 2>&1")
	if !p.OK || len(p.Segments) != 1 {
		t.Fatalf("解析失败: %+v", p)
	}
	seg := p.Segments[0]
	if !reflect.DeepEqual(seg.Argv, []string{"cat", "x"}) {
		t.Fatalf("argv 应剥离重定向: %v", seg.Argv)
	}
	want := []Redir{{Op: ">", Target: "out"}, {Op: ">&", Target: "1"}}
	if !reflect.DeepEqual(seg.Redirs, want) {
		t.Fatalf("重定向 = %v，期望 %v", seg.Redirs, want)
	}
}
