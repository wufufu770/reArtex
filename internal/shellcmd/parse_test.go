package shellcmd

// C-SHL-1（0.18.111）：legacy 解析语义表。这些用例钉住「抽取前后逐字不变」：
// 引号感知、分隔符、不闭合即失败。

import (
	"reflect"
	"testing"
)

func TestSplitChainLegacy(t *testing.T) {
	cases := []struct {
		in   string
		want []string
		ok   bool
	}{
		{"a; b && c || d | e", []string{"a", " b ", " c ", " d ", " e"}, true},
		{"echo 'a|b'; ls", []string{"echo 'a|b'", " ls"}, true},
		{`echo "a;b" x`, []string{`echo "a;b" x`}, true},
		{"echo a\nls", []string{"echo a", "ls"}, true},
		{"echo a &", []string{"echo a ", ""}, true},
		{`echo "unterminated`, nil, false},
		{"echo 'unterminated", nil, false},
		{"", []string{""}, true},
	}
	for _, c := range cases {
		got, ok := SplitChainLegacy(c.in)
		if ok != c.ok || (c.ok && !reflect.DeepEqual(got, c.want)) {
			t.Fatalf("SplitChainLegacy(%q) = %v,%v；期望 %v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestTokenizeArgvLegacy(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`grep -rn "rm -rf" .`, []string{"grep", "-rn", "rm -rf", "."}},
		{`echo 'a b' c`, []string{"echo", "a b", "c"}},
		{`echo a\ b`, []string{"echo", "a b"}}, // 引号外反斜杠转义
		{`  leading and trailing  `, []string{"leading", "and", "trailing"}},
		{`a "" b`, []string{"a", "", "b"}},
		{``, nil},
		{`echo "unterminated`, nil},
	}
	for _, c := range cases {
		if got := TokenizeArgvLegacy(c.in); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("TokenizeArgvLegacy(%q) = %v；期望 %v", c.in, got, c.want)
		}
	}
}
