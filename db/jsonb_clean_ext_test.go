package db

import (
	"errors"
	"testing"
)

// TestCleanJSONBRepairs pins the repair steps of CleanJSONB: NUL removal (bare
// bytes before real escapes), surrogate handling (lone → \uFFFD, pairs kept,
// literal text untouched), invalid UTF-8 → U+FFFD, and idempotency.
func TestCleanJSONBRepairs(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"NUL 转义删除", `{"body":"ab\u0000cd"}`, `{"body":"abcd"}`},
		{"键里的 NUL 转义也删", `{"a\u0000b":1}`, `{"ab":1}`},
		{"字面 \\u0000 保留", `{"body":"\\u0000"}`, `{"body":"\\u0000"}`},
		{"裸 NUL 删除", "{\"body\":\"ab\x00cd\"}", `{"body":"abcd"}`},
		// 先删裸 NUL，拼出 \u0000 后再按奇偶规则删真转义；顺序反过来会漏删。
		{"先删裸 NUL 再删真转义", "{\"body\":\"\\\x00u0000\"}", `{"body":""}`},
		{"孤立高代理项换 FFFD", `{"a":"\uD800"}`, `{"a":"\uFFFD"}`},
		{"孤立低代理项换 FFFD", `{"a":"\uDC00"}`, `{"a":"\uFFFD"}`},
		{"小写孤立代理项", `{"a":"\udfff"}`, `{"a":"\uFFFD"}`},
		{"合法代理对保留", `{"a":"\uD83D\uDE00"}`, `{"a":"\uD83D\uDE00"}`},
		{"小写合法代理对保留", `{"a":"\ud83d\ude00"}`, `{"a":"\ud83d\ude00"}`},
		{"字面 \\uD800 保留", `{"a":"\\uD800"}`, `{"a":"\\uD800"}`},
		{"高代理后接非低代理仍是孤立", `{"a":"\uD800\uD800"}`, `{"a":"\uFFFD\uFFFD"}`},
		{"NUL 夹在代理对中间", `{"a":"\uD800\u0000\uDC00"}`, `{"a":"\uD800\uDC00"}`},
		{"非法 UTF-8 换 FFFD", "{\"a\":\"\xff\"}", "{\"a\":\"\uFFFD\"}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CleanJSONB([]byte(tc.in))
			if err != nil {
				t.Fatalf("CleanJSONB(%q) error: %v", tc.in, err)
			}
			if string(got) != tc.want {
				t.Fatalf("CleanJSONB(%q) = %q, want %q", tc.in, got, tc.want)
			}
			again, err := CleanJSONB(got)
			if err != nil || string(again) != tc.want {
				t.Fatalf("not idempotent: CleanJSONB(%q) = %q, %v; want %q", got, again, err, tc.want)
			}
		})
	}
}

// TestCleanJSONBRejects pins the strict entry: anything still not valid JSON
// after cleaning is an ErrJSONBInvalid, never silently written.
func TestCleanJSONBRejects(t *testing.T) {
	for _, in := range []string{"", `{"a":`, `{} {}`, `{`, `"abc`, `[1,]`} {
		out, err := CleanJSONB([]byte(in))
		if !errors.Is(err, ErrJSONBInvalid) {
			t.Fatalf("CleanJSONB(%q) = %q, %v; want ErrJSONBInvalid", in, out, err)
		}
	}
}

// TestCleanJSONBValidPayloadUnchanged pins the fast path: a payload with no
// defect must come back byte-identical (no decode→re-marshal rewriting).
func TestCleanJSONBValidPayloadUnchanged(t *testing.T) {
	in := []byte(` { "n": 1.50, "dup": 1, "dup": 2, "s": "中文 \u00e9" } `)
	got, err := CleanJSONB(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(in) {
		t.Fatalf("clean payload was rewritten:\n in=%q\nout=%q", in, got)
	}
}
