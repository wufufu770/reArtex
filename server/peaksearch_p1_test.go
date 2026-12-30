package server

// P1-4 + P1-19 先钉断言再改实现：
//   - P1-4：peakProxyClient 两条分支均施加 netguard 段守卫、代理分支逐请求
//     CheckURLHost、InsecureSkipVerify 仅在合法录制代理 CA 存在且可解析 PEM 时开启；
//   - P1-19：操作者会话/角色 + UI 头双要素、一次性 nonce 与审计、四条件服务端前置
//     校验（不满足 403 / 满足落审计字段），人工专属纪律零放宽。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/traffic"
)

func peakP1BaseTransport(rt http.RoundTripper) (*http.Transport, bool) {
	for i := 0; i < 4 && rt != nil; i++ {
		switch x := rt.(type) {
		case *http.Transport:
			return x, true
		case proxyURLGuardTransport:
			rt = x.base
		case peakChannelTransport:
			rt = x.base
		default:
			return nil, false
		}
	}
	return nil, false
}

func peakP1HasProxyGuard(rt http.RoundTripper) bool {
	for i := 0; i < 4 && rt != nil; i++ {
		if _, ok := rt.(proxyURLGuardTransport); ok {
			return true
		}
		switch x := rt.(type) {
		case proxyURLGuardTransport:
			rt = x.base
		case peakChannelTransport:
			rt = x.base
		default:
			return false
		}
	}
	return false
}

func peakP1HasChannelTransport(rt http.RoundTripper) bool {
	_, ok := rt.(peakChannelTransport)
	return ok
}

// TestPeakP1ProxyGuardAndRecordingCA 钉住 P1-4：
// 非录制 CA 不得跳过 TLS 校验；代理目标受限段必须被拒且不触达代理；
// 两条分支均保留拨号守卫、CheckRedirect 与通道声明；合法录制 CA 才可跳过 TLS 校验。
func TestPeakP1ProxyGuardAndRecordingCA(t *testing.T) {
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOCAL", "")

	var hits atomic.Int64
	var innerChannel, connectChannel string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			connectChannel = r.Header.Get(peakPlatformChannelHeader)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		hits.Add(1)
		innerChannel = r.Header.Get(peakPlatformChannelHeader)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "p1-ok:"+r.URL.Host)
	}))
	defer proxy.Close()

	s := &Server{m: &Manager{globalProxy: proxy.URL}}
	cl := s.peakProxyClient()
	if cl.CheckRedirect == nil {
		t.Fatal("peakProxyClient 必须保留 CheckRedirect")
	}
	if !peakP1HasChannelTransport(cl.Transport) {
		t.Fatal("peakProxyClient 必须保留 peakChannelTransport")
	}
	if !peakP1HasProxyGuard(cl.Transport) {
		t.Fatal("代理分支必须包 proxyURLGuardTransport（逐请求 CheckURLHost）")
	}
	tr, ok := peakP1BaseTransport(cl.Transport)
	if !ok || tr.DialContext == nil {
		t.Fatal("代理分支也必须施加 netguard 拨号守卫")
	}
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("仅配置全局代理、无录制 CA 时不得跳过 TLS 校验")
	}
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/", // 恒拒黑面
		"http://127.0.0.1:8788/internal",           // 环回段（无逃生开关）
	} {
		req, _ := http.NewRequest(http.MethodGet, target, nil)
		_, err := cl.Do(req)
		if err == nil || !strings.Contains(err.Error(), "拒绝访问受限地址") {
			t.Fatalf("代理目标 %s 必须被 CheckURLHost 拒绝: err=%v", target, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("受限目标不得抵达代理，实际 %d 次", hits.Load())
	}
	req, _ := http.NewRequest(http.MethodGet, "http://p1docs.example/guide", nil)
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("合法代理检索不得回归: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "p1-ok:p1docs.example") || innerChannel != peakPlatformChannel {
		t.Fatalf("合法代理检索应 200 且带通道头: status=%d body=%q channel=%q", resp.StatusCode, string(body), innerChannel)
	}
	reqConnect, _ := http.NewRequest(http.MethodGet, "https://p1docs.example/guide", nil)
	_, _ = cl.Do(reqConnect)
	if connectChannel != peakPlatformChannel {
		t.Fatalf("CONNECT 须带通道声明: %q", connectChannel)
	}

	// 直连分支：拨号守卫在职、默认校验 TLS。
	direct := (&Server{m: &Manager{}}).peakProxyClient()
	dtr, ok := peakP1BaseTransport(direct.Transport)
	if !ok || dtr.DialContext == nil {
		t.Fatal("直连分支必须保留 netguard 拨号守卫")
	}
	if dtr.TLSClientConfig != nil && dtr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("直连分支不得跳过 TLS 校验")
	}
	reqMeta, _ := http.NewRequest(http.MethodGet, "http://169.254.169.254/latest/meta-data/", nil)
	if _, derr := direct.Do(reqMeta); derr == nil || !strings.Contains(derr.Error(), "agent 出网") {
		t.Fatalf("直连分支受限段必须被拨号守卫拒绝: %v", derr)
	}

	// 合法录制代理 CA（存在且可解析 PEM）：加载 RootCAs 且必须保留 TLS 校验。
	rec := (&Server{m: w4eRecordingCA(t, "127.0.0.1:0")}).peakProxyClient()
	rtr, ok := peakP1BaseTransport(rec.Transport)
	if !ok || rtr.TLSClientConfig == nil || rtr.TLSClientConfig.InsecureSkipVerify || rtr.TLSClientConfig.RootCAs == nil {
		t.Fatalf("合法录制 CA 应加载 RootCAs 且不得跳过 TLS 校验: %+v", rtr.TLSClientConfig)
	}

	// 录制态打开但 CA 文件内容不是合法 PEM ⇒ 不得跳过校验（fail-closed）。
	badDir := t.TempDir()
	badTraffic, err := traffic.Open(badDir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = badTraffic.Close() })
	caPath := filepath.Join(badDir, "_ca", "mitmproxy-ca-cert.pem")
	if err := os.MkdirAll(filepath.Dir(caPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, []byte("not-a-pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	badCAClient := (&Server{m: &Manager{traffic: badTraffic, trafficOn: true}}).peakProxyClient()
	btr, _ := peakP1BaseTransport(badCAClient.Transport)
	if btr.TLSClientConfig != nil && btr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("录制 CA 不可解析时不得跳过 TLS 校验")
	}
}

// peakP1OperatorHTTP 走完整 Handler 栈发一次请求。
func peakP1OperatorHTTP(s *Server, tok, method, target, body string, withUI bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	if withUI {
		r.Header.Set(peakSearchUIHeader, "1")
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	return rec
}

func peakP1PlatformChannels(t *testing.T, entries string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "channels.json")
	if err := os.WriteFile(p, []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(traffic.EnvPlatformChannels, p)
	return p
}

// TestPeakP1OperatorSessionAndNonce 钉住 P1-19 双要素：
// 操作者会话/角色 + UI 头缺一不可，一次性 nonce 不可重放，审计留痕。
func TestPeakP1OperatorSessionAndNonce(t *testing.T) {
	peakResetForTest()
	s, _ := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"query":"matrix","text":"人工粘贴的方法论正文"}`

	// 缺 UI 头 → 403（人工专属纪律不放宽）。
	rec := peakP1OperatorHTTP(s, tok, http.MethodPost, "/api/peak-search/search", body, false)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "仅限人工界面") {
		t.Fatalf("缺 UI 头应 403: %d %s", rec.Code, rec.Body.String())
	}
	// 非操作者（无 JWT / 伪造 JWT）即便带 UI 头也进不来（requireAuth 401）。
	for _, bad := range []string{"", "not-a-jwt"} {
		rec = peakP1OperatorHTTP(s, bad, http.MethodPost, "/api/peak-search/search", body, true)
		if rec.Code != 401 {
			t.Fatalf("非操作者 bearer=%q 应 401: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	// 无 UI 头直接调守卫仍 403。
	directRec := httptest.NewRecorder()
	if requirePeakUI(directRec, httptest.NewRequest(http.MethodPost, "/api/peak-search/search", nil)) {
		t.Fatal("requirePeakUI 缺 UI 头必须拒绝")
	}
	if directRec.Code != 403 {
		t.Fatalf("缺 UI 头应 403: %d", directRec.Code)
	}
	// 伪造已验操作者上下文（无服务端签发的 nonce）→ 403。
	forged := httptest.NewRequest(http.MethodPost, "/api/peak-search/search", nil)
	forged.Header.Set(peakSearchUIHeader, "1")
	forged = forged.WithContext(context.WithValue(forged.Context(), peakGateContextKey{}, peakGateInfo{
		Session: peakOperatorSession{Subject: "ARTEX", Role: "operator", Nonce: "forged-nonce"},
	}))
	if requirePeakUI(httptest.NewRecorder(), forged) {
		t.Fatal("伪造的操作者上下文/一次性 nonce 必须被拒")
	}
	// 合法操作者 + UI 头：非 URL 查询不触网，可进入检索链（502 如实报错，非 403）。
	rec = peakP1OperatorHTTP(s, tok, http.MethodPost, "/api/peak-search/search", body, true)
	if rec.Code == 401 || rec.Code == 403 {
		t.Fatalf("合法操作者会话 + UI 头不得 401/403: %d %s", rec.Code, rec.Body.String())
	}
	// 缺 UI 头的 GET proposals / decide 同样 403（三端点一致）。
	if rec := peakP1OperatorHTTP(s, tok, http.MethodGet, "/api/peak-search/proposals", "", false); rec.Code != 403 {
		t.Fatalf("proposals 缺 UI 头应 403: %d", rec.Code)
	}
	if rec := peakP1OperatorHTTP(s, tok, http.MethodPost, "/api/peak-search/proposals/peak-1/decide", `{"action":"reject"}`, false); rec.Code != 403 {
		t.Fatalf("decide 缺 UI 头应 403: %d", rec.Code)
	}
}

// TestPeakP1FourConditionsPrecheck 钉住 P1-19 四条件服务端前置校验与审计字段。
func TestPeakP1FourConditionsPrecheck(t *testing.T) {
	peakResetForTest()
	s, pg := taskHallTestServer(t)
	// 审计链 append-only 且全包共享派生库，gate_denied 计数跨用例单调累积；
	// 用本用例执行前后增量断言，防止既有拒绝行喂饱断言造成假绿。
	const gateDeniedSQL = `SELECT count(*) FROM audit_events
		WHERE tool_name='peak_search' AND action='gate_denied'`
	var gateDenialsBefore int
	if err := pg.QueryRow(gateDeniedSQL).Scan(&gateDenialsBefore); err != nil {
		t.Fatal(err)
	}
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	task := taskHallCreateTask(t, pg, "peak-p1-four-conditions")
	var assetID int64
	if err := pg.QueryRow(`INSERT INTO assets(type, domain, origin, task_ids)
		VALUES('subdomain','p1docs.example','agent',ARRAY[$1]::bigint[]) RETURNING id`, task.ID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}

	insertFinding := func(severity, status, evStatus string) int64 {
		t.Helper()
		var id int64
		if err := pg.QueryRow(`INSERT INTO findings(task_id, vulnclass, name, severity, status, evidence_status, asset_ids)
			VALUES($1,'p1','p1-finding',$2,$3,$4,$5::jsonb) RETURNING id`,
			task.ID, severity, status, evStatus, `[`+strconv.FormatInt(assetID, 10)+`]`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	target := "http://p1docs.example/guide"
	call := func(findingID int64, query string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"query": query, "task_id": task.ID, "finding_id": findingID, "repo": "strategy",
		})
		return peakP1OperatorHTTP(s, tok, http.MethodPost, "/api/peak-search/search", string(body), true)
	}

	// 无锚点（无 finding_id/task_id）→ 403。
	rec := peakP1OperatorHTTP(s, tok, http.MethodPost, "/api/peak-search/search",
		`{"query":"`+target+`"}`, true)
	if rec.Code != 403 {
		t.Fatalf("无漏洞锚点应 403: %d %s", rec.Code, rec.Body.String())
	}

	// 条件 1 不满足：中危漏洞 → 403。
	mid := insertFinding("medium", "confirmed", "na")
	rec = call(mid, target)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "前置条件不满足") {
		t.Fatalf("中危漏洞应 403: %d %s", rec.Code, rec.Body.String())
	}

	// 条件 3 不满足：高危但未确认暴露面 → 403。
	unconfirmed := insertFinding("high", "pending", "na")
	rec = call(unconfirmed, target)
	if rec.Code != 403 {
		t.Fatalf("未确认暴露面应 403: %d %s", rec.Code, rec.Body.String())
	}

	// 条件 2 不满足：已有复测验证结论 → 403。
	validated := insertFinding("critical", "confirmed", "na")
	if _, err := pg.Exec(`INSERT INTO finding_retests(finding_id, status, verdict, snapshot) VALUES($1,'completed','reproduced','{}'::jsonb)`, validated); err != nil {
		t.Fatal(err)
	}
	rec = call(validated, target)
	if rec.Code != 403 {
		t.Fatalf("已有现成验证信息应 403: %d %s", rec.Code, rec.Body.String())
	}

	// 条件 4 不满足：允许出网白名单未配置 → 403。
	t.Setenv(traffic.EnvPlatformChannels, "")
	good := insertFinding("high", "confirmed", "na")
	rec = call(good, target)
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "允许出网") {
		t.Fatalf("未允许出网应 403: %d %s", rec.Code, rec.Body.String())
	}

	// 四条件全满足：登记 enrich 通道最小主机表 + 代理可达目标 → 200 且落审计字段。
	peakP1PlatformChannels(t, `[{"name":"enrich","hosts":["p1docs.example"]}]`)
	var proxyHits atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		proxyHits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "p1-four-conditions-doc")
	}))
	defer proxy.Close()
	origProxy := s.m.globalProxy
	s.m.globalProxy = proxy.URL
	t.Cleanup(func() { s.m.globalProxy = origProxy })

	rec = call(good, target)
	if rec.Code != 200 || proxyHits.Load() == 0 {
		t.Fatalf("四条件满足应合法检索 200: %d hits=%d %s", rec.Code, proxyHits.Load(), rec.Body.String())
	}
	var auditCount int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
		WHERE tool_name='peak_search' AND payload::jsonb ? 'four_conditions'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount < 1 {
		t.Fatal("四条件满足时必须落审计字段 four_conditions")
	}
	var gateDenialsAfter int
	if err := pg.QueryRow(gateDeniedSQL).Scan(&gateDenialsAfter); err != nil {
		t.Fatal(err)
	}
	if delta := gateDenialsAfter - gateDenialsBefore; delta < 5 {
		t.Fatalf("四条件不满足的每次拒绝都应留审计: 增量=%d want>=5 (before=%d after=%d)",
			delta, gateDenialsBefore, gateDenialsAfter)
	}
	var operatorAudit int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
		WHERE tool_name='peak_search' AND actor=$1`, "ARTEX").Scan(&operatorAudit); err != nil {
		t.Fatal(err)
	}
	if operatorAudit < 1 {
		t.Fatal("操作者会话/角色必须进入审计 actor")
	}
}

// TestPeakP1NonceOneTime 钉住一次性 nonce：同一会话签发的 nonce 消费两次必拒。
func TestPeakP1NonceOneTime(t *testing.T) {
	n := peakIssueNonce("ARTEX")
	if !peakConsumeNonce(n, "ARTEX") {
		t.Fatal("首次消费服务端签发的 nonce 应通过")
	}
	if peakConsumeNonce(n, "ARTEX") {
		t.Fatal("一次性 nonce 不得重放")
	}
	if peakConsumeNonce(n, "other") {
		t.Fatal("身份不匹配的 nonce 必须拒绝")
	}
	sum := sha256.Sum256([]byte(n))
	if len(hex.EncodeToString(sum[:8])) != 16 {
		t.Fatal("审计摘要长度异常")
	}
}
