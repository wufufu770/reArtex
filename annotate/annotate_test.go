package annotate

import (
	"reflect"
	"testing"
)

func ptr(i int) *int { return &i }

func TestValidateSelectorRules(t *testing.T) {
	cases := []struct {
		name    string
		a       Annotation
		wantErr bool
	}{
		{"side 非法", Annotation{Side: "body", Selector: Selector{Text: "x"}}, true},
		{"side 为空", Annotation{Selector: Selector{Text: "x"}}, true},
		{"选择器缺失", Annotation{Side: SideRequest}, true},
		{"选择器冲突", Annotation{Side: SideRequest, Selector: Selector{From: ptr(1), Text: "x"}}, true},
		{"冲突 text+json", Annotation{Side: SideResponse, Selector: Selector{Text: "x", JSON: "a"}}, true},
		{"from 小于 1", Annotation{Side: SideRequest, Selector: Selector{From: ptr(0)}}, true},
		{"区间逆序", Annotation{Side: SideRequest, Selector: Selector{From: ptr(5), To: ptr(3)}}, true},
		{"行号 OK", Annotation{Side: SideRequest, Selector: Selector{From: ptr(2), To: ptr(4)}}, false},
		{"只给 to（缺省 from=1）", Annotation{Side: SideRequest, Selector: Selector{To: ptr(1)}}, false},
		{"text OK", Annotation{Side: SideResponse, Selector: Selector{Text: "token"}}, false},
		{"json OK", Annotation{Side: SideResponse, Selector: Selector{JSON: "data.user.id"}}, false},
	}
	for _, c := range cases {
		err := Validate(c.a)
		if c.wantErr && err == nil {
			t.Errorf("%s: 期望参数错，得到 nil", c.name)
		}
		if !c.wantErr && err != nil {
			t.Errorf("%s: 期望通过，得到 %v", c.name, err)
		}
	}
}

const msg = "POST /api/login HTTP/1.1\nHost: x\nContent-Type: application/json\n\n{\"user\":\"a\",\"password\":\"b\"}\n"

func TestResolveLines(t *testing.T) {
	r, err := ResolveLines(msg, 1, 2)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !reflect.DeepEqual(r.Ranges, []Range{{From: 1, To: 2}}) || r.Hits != 1 {
		t.Errorf("got %+v", r)
	}
	// 单行（ResolveLines 要求显式区间；「缺省 to=from」发生在 Selector 分派层）
	r, err = ResolveLines(msg, 2, 2)
	if err != nil || r.Hits != 1 || r.Ranges[0].From != 2 || r.Ranges[0].To != 2 {
		t.Errorf("单行: %+v err=%v", r, err)
	}
	r, err = Resolve(msg, Annotation{Side: SideRequest, Selector: Selector{From: ptr(2)}})
	if err != nil || r.Hits != 1 || r.Ranges[0].To != 2 {
		t.Errorf("Selector 缺省 to=from: %+v err=%v", r, err)
	}
	// from 越界 = 参数错
	if _, err := ResolveLines(msg, 99, 100); err == nil {
		t.Error("from 越界应为参数错")
	}
	// to 超尾夹到末行（5 行报文 → Split 出 6 段，末段为空串）
	r, err = ResolveLines(msg, 5, 999)
	if err != nil || r.Ranges[0].To != len(lines(msg)) {
		t.Errorf("to 超尾应夹到末行: %+v err=%v", r, err)
	}
}

func TestResolveText(t *testing.T) {
	r := ResolveText(msg, "password")
	if r.Hits != 1 || len(r.Ranges) != 1 || r.Ranges[0].From != 5 {
		t.Errorf("got %+v", r)
	}
	r = ResolveText(msg, "o")
	if r.Hits != 4 { // POST/Host/Content/password 四行都含 o（按行计，不按次数）
		t.Errorf("多行命中应全报: %+v", r)
	}
	// 0 命中不是错
	r = ResolveText(msg, "不存在的串")
	if r.Hits != 0 || r.Ranges != nil {
		t.Errorf("未命中应空 Result: %+v", r)
	}
	if r := ResolveText(msg, ""); r.Hits != 0 {
		t.Errorf("空串应零命中: %+v", r)
	}
}

func TestResolveJSON(t *testing.T) {
	// 带头的报文体：路径命中 → 定位到含键名的行
	r, err := ResolveJSON(msg, "password")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if r.Hits != 1 || r.Ranges[0].From != 5 {
		t.Errorf("got %+v", r)
	}
	// 数组下标路径
	arr := "[{\"id\":7},{\"id\":9}]"
	if r, err := ResolveJSON(arr, "1.id"); err != nil || r.Hits != 1 {
		t.Errorf("数组路径: %+v err=%v", r, err)
	}
	// 路径走断 = 未命中不是错
	r, err = ResolveJSON(msg, "user.nope.deep")
	if err != nil || r.Hits != 0 {
		t.Errorf("走断应未命中: %+v err=%v", r, err)
	}
	// 非 JSON 报文 = 参数错（json 选择器用错面）
	if _, err := ResolveJSON("GET / HTTP/1.1\n\nplain text", "a.b"); err == nil {
		t.Error("非 JSON 应参数错")
	}
	// 空路径 = 参数错
	if _, err := ResolveJSON(msg, "  "); err == nil {
		t.Error("空路径应参数错")
	}
	// 键名找不到原文时退化为整段区间（纯 JSON 无头）
	r, err = ResolveJSON("{\"k\":\"v\"}", "k")
	if err != nil || r.Hits != 1 || len(r.Ranges) != 1 {
		t.Errorf("纯 JSON 命中: %+v err=%v", r, err)
	}
}

func TestResolveDispatchAndCap(t *testing.T) {
	// Resolve 分派与 Validate 一致
	if _, err := Resolve(msg, Annotation{Side: SideRequest, Selector: Selector{Text: "Host"}}); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if _, err := Resolve(msg, Annotation{Side: SideRequest}); err == nil {
		t.Error("缺选择器应参数错")
	}
	if MaxAnnotations != 32 {
		t.Errorf("MaxAnnotations = %d, want 32", MaxAnnotations)
	}
}
