package db

import (
	"strings"
	"testing"
)

// TestMarshalJSONBArrayCleansBeforeArrayEscaping pins the order: each element is
// cleaned as JSON *before* the PostgreSQL array-literal escaping doubles its
// backslashes. If the order were reversed, `\u0000` would become `\\u0000`
// (literal text) and jsonbClean's parity rule would rightly leave it in place.
func TestMarshalJSONBArrayCleansBeforeArrayEscaping(t *testing.T) {
	got, err := marshalJSONBArray([]map[string]any{
		{"port": 443, "service": "HTTPS"},
		{"port": 80, "service": "a\x00b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "u0000") {
		t.Fatalf("NUL 转义没在数组转义之前删掉: %s", got)
	}
	// 数组字面量仍是转义后的形态：元素用双引号包住、内部引号与反斜杠成对。
	if !strings.HasPrefix(got, `{"{\"port\":443`) {
		t.Fatalf("数组字面量形态被破坏: %s", got)
	}

	// 字面文本 \u0000（双反斜杠）不是真转义，清洗必须保留它。
	lit, err := marshalJSONBArray([]map[string]any{{"note": `\u0000`}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lit, `u0000`) {
		t.Fatalf("字面 \\u0000 被误删: %s", lit)
	}
}

// TestMarshalJSONBArrayBadElement pins that a non-serializable element aborts
// the whole array instead of writing a partially wrong literal.
func TestMarshalJSONBArrayBadElement(t *testing.T) {
	if got, err := marshalJSONBArray([]map[string]any{{"bad": func() {}}}); err == nil {
		t.Fatalf("不可序列化的元素必须返回错误，得到 %q", got)
	}
}

// TestMarshalJSONBArrayEmpty pins the empty-array convention (an empty jsonb[]
// literal) that callers feed straight into `::jsonb[]` parameters.
func TestMarshalJSONBArrayEmpty(t *testing.T) {
	got, err := marshalJSONBArray(nil)
	if err != nil || got != "{}" {
		t.Fatalf("empty = %q, %v; want {}", got, err)
	}
}
