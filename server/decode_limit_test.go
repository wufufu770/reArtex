package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A12（0.18.7）：decode 必须有体积上限——此前 86 处调用点里有 44 处自带
// MaxBytesReader，剩下的（含未认证的 /api/auth/init|login）一律裸读。
func TestDecodeRejectsOversizedBody(t *testing.T) {
	body := `{"password":"` + strings.Repeat("x", maxDecodeBodyBytes+16) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/x", strings.NewReader(body))
	var v struct {
		Password string `json:"password"`
	}
	if err := decode(req, &v); err == nil {
		t.Fatal("超过默认上限的请求体必须报错（不得整块读进内存）")
	}
}

func TestDecodeMaxRejectsOversizedAuthBody(t *testing.T) {
	body := `{"username":"ARTEX","password":"` + strings.Repeat("x", maxAuthBodyBytes+16) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	var v struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeMax(req, &v, maxAuthBodyBytes); err == nil {
		t.Fatal("未认证端点超过 4 KiB 的请求体必须报错")
	}
}

func TestDecodeAllowsNormalBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/x", strings.NewReader(`{"password":"hunter2"}`))
	var v struct {
		Password string `json:"password"`
	}
	if err := decode(req, &v); err != nil || v.Password != "hunter2" {
		t.Fatalf("正常请求体必须照常解析: err=%v v=%+v", err, v)
	}
}
