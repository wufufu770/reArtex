package sodpolicy

// 替换后审查报告 §2 P1-5 / V2 复核：共享纯函数 DecodePayloadViews 的
// 「原文 + 全部解码值视图」与 fail-closed 契约断言。

import (
	"strings"
	"testing"
)

func TestW2BDecodePayloadViewsValid(t *testing.T) {
	d := DecodePayloadViews([]byte(`{"command": "cp /app/a \u002fvar\u002fwww\u002fx", "nested": {"url": "\u0068ttps://evil.example/x"}, "arr": ["\u002fetc\u002fshadow"], "seconds": 5}`))
	if d.FailClosed || d.Reason != "" {
		t.Fatalf("合法 JSON 不得 fail-closed：%+v", d)
	}
	want := []string{
		`{"command": "cp /app/a \u002fvar\u002fwww\u002fx", "nested": {"url": "\u0068ttps://evil.example/x"}, "arr": ["\u002fetc\u002fshadow"], "seconds": 5}`,
		"cp /app/a /var/www/x",
		"https://evil.example/x",
		"/etc/shadow",
	}
	for _, w := range want {
		found := false
		for _, v := range d.Views {
			if v == w {
				found = true
			}
		}
		if !found {
			t.Fatalf("views 应含 %q：%v", w, d.Views)
		}
	}
	if d.Views[0] != d.Raw {
		t.Fatal("首视图必须是原文")
	}
}

func TestW2BDecodePayloadViewsFailClosed(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"转义等价重复键", `{"command": "echo ok", "\u0063ommand": "rm -rf /"}`},
		{"大小写折叠重复键", `{"command": "echo ok", "COMMAND": "echo hi"}`},
		{"同名重复键", `{"file_path": "/tmp/a", "file_path": "/etc/shadow"}`},
		{"嵌套折叠重复键", `{"nested": {"url": "https://a", "URL": "https://b"}}`},
		{"非法JSON截断", `{"command": "echo hi"`},
		{"非法JSON尾随垃圾", `{"command": "echo hi"} garbage`},
		{"非对象顶层JSON", `"echo hi"`},
		{"孤立代理对转义冲突", `{"command": "echo \ud800"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := DecodePayloadViews([]byte(tc.body))
			if !d.FailClosed {
				t.Fatalf("必须置 failClosed=true：%+v", d)
			}
			if len(d.Views) == 0 || d.Views[0] != d.Raw {
				t.Fatalf("fail-closed 仍应保留原文首视图：%+v", d)
			}
		})
	}
}

func TestW2BDecodePayloadViewsBenign(t *testing.T) {
	for _, body := range []string{
		`{"seconds": 5}`,
		`{}`,
		`{"command": "echo hello"}`,
		`{"command": "echo test \u003e /tmp/out.txt"}`,
	} {
		d := DecodePayloadViews([]byte(body))
		if d.FailClosed {
			t.Fatalf("良性 JSON %q 不得 fail-closed（%s）", body, d.Reason)
		}
	}
	empty := DecodePayloadViews(nil)
	if empty.FailClosed || len(empty.Views) != 1 || empty.Views[0] != "" {
		t.Fatalf("空载荷应只给空原文视图：%+v", empty)
	}
	// 原文与解码视图不重复插入。
	d := DecodePayloadViews([]byte(`{"command": "echo hi"}`))
	if len(d.Views) != 2 || d.Views[1] != "echo hi" || !strings.Contains(d.Raw, "echo hi") {
		t.Fatalf("单字段应给原文 + 解码值两视图：%+v", d)
	}
}
