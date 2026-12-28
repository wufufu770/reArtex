package traffic

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// arch22Ingestor 是资产图写入替身：只按 (url, method) 去重，用来钉
// 「静态资源不建资产」「同 endpoint 重复请求只产生一个资产节点」。
type arch22Ingestor struct {
	mu      sync.Mutex
	entries []ExchangeAsset
	nodes   map[string]int64
	nextID  int64
}

func newArch22Ingestor() *arch22Ingestor {
	return &arch22Ingestor{nodes: map[string]int64{}}
}

func (a *arch22Ingestor) IngestExchangeAsset(_ context.Context, ex ExchangeAsset) (int64, int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, ex)
	key := ex.Method + " " + ex.URL
	if id, ok := a.nodes[key]; ok {
		return id, ex.IntentID, nil
	}
	a.nextID++
	a.nodes[key] = a.nextID
	return a.nextID, ex.IntentID, nil
}

func arch22Flow(rawURL, method string, body []byte) *mproxy.Flow {
	u, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	return &mproxy.Flow{
		Request: &mproxy.Request{
			Method: method,
			URL:    u,
			Proto:  "HTTP/1.1",
			Header: http.Header{"Content-Type": []string{"application/json"}},
			Body:   body,
		},
		Response: &mproxy.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       []byte(`{"ok":true}`),
		},
	}
}

// TestArch22StaticAssetRecordedButNotIngested pins ①：静态资源（js/css/图片/
// 字体/埋点）仍完整进证据录制（exchanges + 正文），但不进资产图。
func TestArch22StaticAssetRecordedButNotIngested(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"app.example.com"}}})
	ing := newArch22Ingestor()
	tr.SetExchangeAssetIngestor(ing)

	staticURLs := []string{
		"http://app.example.com/static/app.js?v=3",
		"http://app.example.com/assets/main.css",
		"http://app.example.com/img/logo.png",
		"http://app.example.com/fonts/icon.woff2",
		"http://app.example.com/beacon",
	}
	for _, raw := range staticURLs {
		tr.recordExchange(arch22Flow(raw, http.MethodGet, nil),
			exchangeMeta{TaskID: 5, IntentID: 77, Decision: egressDecisionAllow})
	}
	// 非静态接口应入图。
	tr.recordExchange(arch22Flow("http://app.example.com/api/users/123", http.MethodGet, nil),
		exchangeMeta{TaskID: 5, IntentID: 77, Decision: egressDecisionAllow})

	var count int
	if err := tr.DB().QueryRow(`SELECT count(*) FROM exchanges`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != len(staticURLs)+1 {
		t.Fatalf("证据录制条数 = %d，期望 %d（静态资源也必须录制）", count, len(staticURLs)+1)
	}
	// 静态资源正文仍在，不能因不入图而丢证据。
	var respBody string
	if err := tr.DB().QueryRow(`SELECT b.resp_body FROM exchange_bodies b
		JOIN exchanges e ON e.id=b.id WHERE e.url LIKE '%app.js%'`).Scan(&respBody); err != nil {
		t.Fatalf("静态 JS 响应正文必须仍在证据库: %v", err)
	}
	if !strings.Contains(respBody, "ok") {
		t.Fatalf("静态资源响应正文不完整: %q", respBody)
	}
	ing.mu.Lock()
	defer ing.mu.Unlock()
	if len(ing.entries) != 1 {
		t.Fatalf("入图次数 = %d，期望 1（仅非静态接口）；entries=%+v", len(ing.entries), ing.entries)
	}
	if ing.entries[0].URL != "http://app.example.com/api/users/{id}" {
		t.Fatalf("入图 URL = %q", ing.entries[0].URL)
	}
	if ing.entries[0].IntentID != 77 || ing.entries[0].TaskID != 5 {
		t.Fatalf("入图归属不对: %+v", ing.entries[0])
	}
}

// TestArch22EndpointDedupAndAllowlist pins ② + allowlist：同 endpoint 重复请求
// 折叠成同一个资产节点；范围外主机即便非静态也不入图（但照录证据）。
func TestArch22EndpointDedupAndAllowlist(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"app.example.com"}}})
	ing := newArch22Ingestor()
	tr.SetExchangeAssetIngestor(ing)

	for _, raw := range []string{
		"http://app.example.com/api/orders/1001?a=1",
		"http://app.example.com/api/orders/1002?a=2",
		"http://out-of-scope.example.net/api/secret/9",
	} {
		tr.recordExchange(arch22Flow(raw, http.MethodGet, nil),
			exchangeMeta{TaskID: 5, IntentID: 77, Decision: egressDecisionAllow})
	}
	ing.mu.Lock()
	defer ing.mu.Unlock()
	if len(ing.nodes) != 1 {
		t.Fatalf("资产节点数 = %d，期望 1（同模板去重 + 范围外过滤）；nodes=%v", len(ing.nodes), ing.nodes)
	}
	if len(ing.entries) != 2 {
		t.Fatalf("入图调用 = %d，期望 2（两次同模板请求）", len(ing.entries))
	}
	if ing.entries[0].URL != "http://app.example.com/api/orders/{id}" ||
		ing.entries[1].URL != ing.entries[0].URL {
		t.Fatalf("模板折叠不一致: %+v", ing.entries)
	}
}

// TestArch22IntentTokenAndEgressStrip pins ③④：意图身份进签名令牌，且新增关联头
// 在出口被剥离，旧 t<taskID> 令牌仍可解析。
func TestArch22IntentTokenAndEgressStrip(t *testing.T) {
	tok := SignEgressToken(5, 77)
	taskID, intentID, ok := ParseEgressToken(tok)
	if !ok || taskID != 5 || intentID != 77 {
		t.Fatalf("Signed token = %d,%d,%v; want 5,77,true", taskID, intentID, ok)
	}
	// 旧格式令牌向后兼容。
	old := SignEgressTaskToken(5)
	taskID, intentID, ok = ParseEgressToken(old)
	if !ok || taskID != 5 || intentID != 0 {
		t.Fatalf("旧令牌解析 = %d,%d,%v; want 5,0,true", taskID, intentID, ok)
	}
	// 伪造意图号必须验签失败。
	forged := strings.Replace(tok, "i77", "i88", 1)
	if _, _, ok := ParseEgressToken(forged); ok {
		t.Fatal("篡改意图号的令牌被接受")
	}

	req, err := http.NewRequest(http.MethodGet, "http://app.example.com/api/x", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(egressTaskTokenHeader, tok)
	req.Header.Set(egressIntentHeader, tok)
	req.Header.Set("Proxy-Authorization", "Basic "+basicToken(tok))
	taskID, intentID, ok = egressIdentityOf(req)
	if !ok || taskID != 5 || intentID != 77 {
		t.Fatalf("egressIdentityOf = %d,%d,%v; want 5,77,true", taskID, intentID, ok)
	}
	stripEgressIdentity(req)
	for _, h := range []string{egressTaskTokenHeader, egressIntentHeader, "Proxy-Authorization"} {
		if got := req.Header.Get(h); got != "" {
			t.Fatalf("出口未剥离 %s: %q", h, got)
		}
	}
	hdr := http.Header{}
	hdr.Set(egressIntentHeader, tok)
	hdr.Set(egressTaskTokenHeader, tok)
	hdr.Set("Proxy-Authorization", "Basic "+basicToken(tok))
	stripEgressIdentityHeader(hdr)
	for _, h := range []string{egressTaskTokenHeader, egressIntentHeader, "Proxy-Authorization"} {
		if got := hdr.Get(h); got != "" {
			t.Fatalf("出口头副本未剥离 %s: %q", h, got)
		}
	}
}

func basicToken(token string) string {
	return base64.StdEncoding.EncodeToString([]byte(token + ":"))
}
