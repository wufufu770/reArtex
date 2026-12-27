package tool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/permission"
)

// Step3 P2：WebFetch 代理/目标 URL 凭据回显。agent/worker.go:egressProxyURL
// 会把 SignEgressTaskToken 塞进代理 URL 的 userinfo，目标 URL 可带 ?api_key=；
// 现状 proxyErr 含 cfg.Proxy 原文，wfFetchError 多处回显 in.URL（含成功路径头）。
func TestStep3RedactFetchURL(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"http://u:secret@proxy.local:8080/page?api_key=KEY#frag", "http://proxy.local:8080/page"},
		{"https://token@target.example.test/a/b?x=1", "https://target.example.test/a/b"},
		{"http://127.0.0.1:8080/page", "http://127.0.0.1:8080/page"},
	}
	for _, c := range cases {
		if got := redactFetchURL(c.in); got != c.want {
			t.Fatalf("redactFetchURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := redactFetchURL("://broken"); strings.Contains(got, "broken") || got == "" {
		t.Fatalf("畸形 URL 必须保守脱敏，得到 %q", got)
	}
}

func assertNoFetchCredentialLeak(t *testing.T, out string, redacted string) {
	t.Helper()
	for _, secret := range []string{"PROXYSECRET", "TARGETPASS", "KEYSECRET", "proxyuser@", "webuser@", "api_key=", "#frag"} {
		if strings.Contains(out, secret) {
			t.Fatalf("输出泄露凭据 %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, redacted) {
		t.Fatalf("输出应保留脱敏后的目标/代理 URL %q: %s", redacted, out)
	}
}

// WF_PROXY 分类与「拒绝直连」fail-closed 不得削弱，且不得回显代理 userinfo。
func TestStep3WebFetchProxyErrRedactsProxyCredentials(t *testing.T) {
	proxy := "http://proxyuser:PROXYSECRET@[::1"
	setup := newFetchSetup(WebFetchConfig{Proxy: proxy})
	if setup.proxyErr == nil {
		t.Fatal("畸形代理地址必须产生 proxyErr")
	}
	assertNoFetchCredentialLeak(t, setup.proxyErr.Error(), "[URL 已脱敏]")

	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer target.Close()
	res, out := fetchCall(t, WebFetchConfig{Proxy: proxy}, target.URL)
	if !res.IsError || !strings.Contains(out, "["+wfProxy+"]") || !strings.Contains(out, "拒绝直连") {
		t.Fatalf("WF_PROXY 分类与拒绝直连必须不变: %s", out)
	}
	assertNoFetchCredentialLeak(t, out, "")
	if hits != 0 {
		t.Fatalf("代理配置错误绝不能直连（目标收到 %d 次）", hits)
	}
}

func TestStep3WebFetchErrorsAndSuccessRedactTargetCredentials(t *testing.T) {
	const pass, key = "TARGETPASS", "KEYSECRET"
	makeURL := func(base string) string {
		return strings.Replace(base, "http://", "http://webuser:"+pass+"@", 1) + "/page?api_key=" + key + "#frag"
	}

	// 4xx/5xx 错误分支（wfFetchError）。
	statusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer statusSrv.Close()
	res, out := fetchCall(t, WebFetchConfig{}, makeURL(statusSrv.URL))
	if !res.IsError || !strings.Contains(out, "["+wfHTTPStatus+"]") {
		t.Fatalf("HTTP 500 分类必须不变: %s", out)
	}
	assertNoFetchCredentialLeak(t, out, statusSrv.URL+"/page")

	// 传输错误分支（wfFetchError + fetchErrCause）。
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	res, out = fetchCall(t, WebFetchConfig{}, makeURL(closedURL))
	if !res.IsError || !strings.Contains(out, "[WF_") {
		t.Fatalf("传输错误必须报错并带 WF_* 分类: %s", out)
	}
	assertNoFetchCredentialLeak(t, out, closedURL+"/page")

	// 成功路径响应头同样不得回显 userinfo / query / fragment。
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/html")
		_, _ = w.Write([]byte("<html><body><h1>ok</h1></body></html>"))
	}))
	defer okSrv.Close()
	res, out = fetchCall(t, WebFetchConfig{}, makeURL(okSrv.URL))
	if res.IsError {
		t.Fatalf("正常页面不该报错: %s", out)
	}
	assertNoFetchCredentialLeak(t, out, okSrv.URL+"/page")

	// 权限提示同样不回显凭据 URL。
	raw, _ := json.Marshal(map[string]any{"url": makeURL(okSrv.URL)})
	tool := NewWebFetch(WebFetchConfig{})
	dec := tool.CheckPermissions(context.Background(), raw, permission.Context{})
	if strings.Contains(dec.Message, pass) || strings.Contains(dec.Message, key) {
		t.Fatalf("权限提示泄露凭据 URL: %q", dec.Message)
	}
}
