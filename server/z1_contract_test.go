package server

// Z1 定向契约回归（步骤 3 用户路径走查确认的 P0/P1）：
//   - P0 #1 FindingDTO.reproduction 详情可达、列表不膨胀
//   - P0 #2 WebFuzz HTTPS 来源协议 / CONNECT 令牌 / 项目 MITM CA fail-closed
//   - P1 #3 委派干预 409 先校验后动 engine，零任务状态副作用 + 拒绝审计
//   - P1 #4 replay.http 请求行 HTTP/x.y 尾缀与字面正则 sep 畸形
//   - P1 #5 报告中心 .html 纯文本导入
//   - P1 #6 每日 Brief 开关作用于 GET 面 + 阻塞桶深链带委派 id

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

// ── P0 #1：FindingDTO.reproduction ───────────────────────────────────────────

func TestZ1FixFindingDetailReproductionAndListSlim(t *testing.T) {
	s, f, request := trafficEvidenceServer(t)
	repro := json.RawMessage(`{"steps":[{"request":"GET /api/order/42 HTTP/1.1\r\nHost: evidence.local\r\n\r\n","expected":"200","proves":"越权读取"}]}`)
	if err := s.m.pg.SetFindingReproduction(f.FindingID, repro); err != nil {
		t.Fatal(err)
	}

	// 详情 HTTP 面必须输出 reproduction（前端 finding-reproduction-section 的数据源）。
	w := request(http.MethodGet, fmt.Sprintf("/api/exploration/findings/%d", f.FindingID), "")
	if w.Code != 200 {
		t.Fatalf("详情应 200: %d %s", w.Code, w.Body.String())
	}
	var detail map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	raw, ok := detail["reproduction"]
	if !ok {
		t.Fatalf("详情响应缺 reproduction: %s", w.Body.String())
	}
	var parsed struct {
		Steps []map[string]any `json:"steps"`
	}
	if err := json.Unmarshal([]byte(fmt.Sprint(mustJSONString(raw))), &parsed); err != nil || len(parsed.Steps) != 1 {
		t.Fatalf("详情 reproduction 不可解析或无步骤: %v %s", err, mustJSONString(raw))
	}

	// 列表（裸数组与分页形状）都不得膨胀：列表查询未 SELECT reproduction，omitempty 省略。
	for _, path := range []string{"/api/exploration/findings", "/api/exploration/findings?page=1&limit=20"} {
		w = request(http.MethodGet, path, "")
		if w.Code != 200 {
			t.Fatalf("列表 %s 应 200: %d %s", path, w.Code, w.Body.String())
		}
		var envelope struct {
			Items []map[string]any `json:"items"`
		}
		var items []map[string]any
		if strings.Contains(path, "page=") {
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			items = envelope.Items
		} else if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, it := range items {
			if it["finding_id"] == strconv.FormatInt(f.FindingID, 10) || it["id"] == strconv.FormatInt(f.FindingID, 10) {
				found = true
				if _, has := it["reproduction"]; has {
					t.Fatalf("列表 %s 不应携带 reproduction: %s", path, w.Body.String())
				}
			}
		}
		if !found {
			t.Fatalf("列表 %s 未包含目标 finding: %s", path, w.Body.String())
		}
	}
}

func mustJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// ── P0 #2：WebFuzz HTTPS 重放协议 / CONNECT 令牌 / 项目 MITM CA ────────────────

// z1HTTPSProxy 用项目 MITM CA 签发一张 127.0.0.1 服务端证书，
// 在 CONNECT 之后完成 TLS 握手，并记录 CONNECT/内层请求的 Proxy-Authorization。
func z1HTTPSProxy(t *testing.T, caDir string) (string, chan string, chan string, func()) {
	t.Helper()
	caPEM, err := os.ReadFile(filepath.Join(caDir, "mitmproxy-ca-cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(filepath.Join(caDir, "mitmproxy-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	caBlock, _ := pem.Decode(caPEM)
	keyBlock, _ := pem.Decode(keyPEM)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	var caKey any
	if k, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
		caKey = k
	} else if k, err := x509.ParsePKCS1PrivateKey(keyBlock.Bytes); err == nil {
		caKey = k
	} else if k, err := x509.ParseECPrivateKey(keyBlock.Bytes); err == nil {
		caKey = k
	} else {
		t.Fatal("无法解析项目 CA 私钥")
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	connectAuth := make(chan string, 8)
	innerAuth := make(chan string, 8)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				connectReq, rerr := http.ReadRequest(br)
				if rerr != nil || connectReq.Method != http.MethodConnect {
					return
				}
				connectAuth <- connectReq.Header.Get("Proxy-Authorization")
				fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
				tlsConn := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
				if herr := tlsConn.Handshake(); herr != nil {
					return
				}
				defer tlsConn.Close()
				innerReq, ierr := http.ReadRequest(bufio.NewReader(tlsConn))
				if ierr != nil {
					return
				}
				innerAuth <- innerReq.Header.Get("Proxy-Authorization")
				fmt.Fprint(tlsConn, "HTTP/1.1 200 OK\r\nContent-Length: 12\r\nConnection: close\r\n\r\nhttps-replay")
			}(c)
		}
	}()
	return ln.Addr().String(), connectAuth, innerAuth, func() { _ = ln.Close() }
}

func z1SeedFlowScheme(t *testing.T, run *mitmRun, flowID, scheme string) {
	t.Helper()
	_, err := run.tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
		VALUES(?,1,'z1.local','GET','/z1',?||'://z1.local/z1',200,'text/plain',0,2,'')`, flowID, scheme)
	if err != nil {
		t.Fatal(err)
	}
	_, err = run.tr.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body)
		VALUES(?,'GET /z1 HTTP/1.1','HTTP/1.1 200 OK',?,?)`, flowID, []byte{}, []byte("ok"))
	if err != nil {
		t.Fatal(err)
	}
}

func TestZ1FixWebFuzzHTTPSFlowTokenAndCA(t *testing.T) {
	f := newMitmFixture(t)
	_, _ = f.startProxy(t)
	run, ok := f.s.m.mitmGet(f.projectID)
	if !ok {
		t.Fatal("项目代理未运行")
	}
	caDir := filepath.Dir(run.tr.CACertPath())
	proxyAddr, connectAuth, innerAuth, closeProxy := z1HTTPSProxy(t, caDir)
	defer closeProxy()
	// 用受控测试代理替换入口地址；tr（项目数据目录/CA/证据库）保持原样。
	f.s.m.mitmMu.Lock()
	run.addr = proxyAddr
	f.s.m.mitmMu.Unlock()

	flowID := "z1-https-flow"
	z1SeedFlowScheme(t, run, flowID, "https")
	rawReq := fmt.Sprintf("GET /z1 HTTP/1.1\r\nHost: %s\r\nUser-Agent: z1-webfuzz\r\n\r\n", proxyAddr)
	body := fmt.Sprintf(`{"project_id":%d,"flow_id":%q,"manual":true,"request":%q}`, f.projectID, flowID, rawReq)
	w := f.request(http.MethodPost, "/api/webfuzz/replay", body)
	if w.Code != 200 {
		t.Fatalf("HTTPS 来源流量重放应 200: %d %s", w.Code, w.Body.String())
	}
	var rep webfuzzReplay
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil || rep.StatusCode != 200 || rep.Error != "" {
		t.Fatalf("HTTPS 重放响应异常: %+v %s", rep, w.Body.String())
	}
	// CONNECT 必须由 proxyURL.User 携带令牌，且内层隧道请求不泄漏该能力凭据。
	select {
	case auth := <-connectAuth:
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(traffic.SignEgressTaskToken(f.taskID)+":"))
		if auth != want {
			t.Fatalf("CONNECT Proxy-Authorization 与 egress 口径不符: got %q want %q", auth, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到 CONNECT 请求（来源 HTTPS 协议未生效）")
	}
	select {
	case auth := <-innerAuth:
		if auth != "" {
			t.Fatalf("隧道内层请求泄漏了出网令牌: %q", auth)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到隧道内层请求")
	}

	// CA 缺失/损坏时 fail-closed：拒绝发包、不静默跳过 TLS 验证。
	caPath := run.tr.CACertPath()
	orig, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caPath, []byte("not a PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := webfuzzMITMCAPool(f.s, f.projectID, run); err == nil {
		t.Fatal("损坏 CA 应返回错误（fail-closed）")
	}
	w = f.request(http.MethodPost, "/api/webfuzz/replay", body)
	if w.Code != 409 {
		t.Fatalf("CA 无效时 HTTPS 重放应 fail-closed 拒绝: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-connectAuth:
		t.Fatal("CA 加载失败时不应发出任何 CONNECT")
	case <-time.After(150 * time.Millisecond):
	}
	_ = os.WriteFile(caPath, orig, 0o600)
	if pool, err := webfuzzMITMCAPool(f.s, f.projectID, run); err != nil || pool == nil {
		t.Fatalf("有效 CA 应加载成功: %v", err)
	}
}

// ── P1 #3：委派干预先校验后动 engine ──────────────────────────────────────────

func TestZ1FixDelegation409NoEngineSideEffect(t *testing.T) {
	s, _, request := trafficEvidenceServer(t)
	pg := s.m.pg
	projID, err := pg.CreatePersonalProject("Z1 委派干预测试", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projID) })
	task, err := s.m.CreateTask("Z1 委派活任务", "engine 动作观测", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() { _ = pg.DeleteTask(tid) })
	if _, live := s.m.Task(task.ID); !live {
		t.Fatal("夹具任务应在运行缓存中")
	}
	createDelegation := func(state string) int64 {
		t.Helper()
		var id int64
		if err := pg.QueryRow(`INSERT INTO delegations (project_id, task_id, state) VALUES ($1,$2,$3) RETURNING id`,
			projID, tid, state).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, projID) })

	// 终态 reported/failed 取消：409 且 engine 绝不能 StopTask（deleting 位保持 false）。
	for _, state := range []string{"failed", "reported"} {
		id := createDelegation(state)
		w := request(http.MethodPost, fmt.Sprintf("/api/personal/delegations/%d/cancel", id), "")
		if w.Code != 409 {
			t.Fatalf("终态 %s 取消应 409: %d %s", state, w.Code, w.Body.String())
		}
		if s.engine.IsDeleting(task.ID) {
			t.Fatalf("终态 %s 取消 409 却触发了 StopTask", state)
		}
		g, err := pg.GetDelegation(id)
		if err != nil || g == nil || g.State != state {
			t.Fatalf("终态委派状态被改写: %+v %v", g, err)
		}
		// 前置拒绝必须落审计，且标记未触碰 engine。
		var n int
		if err := pg.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE action='delegation_transition_rejected'
			AND payload LIKE $1`, `%engine_touched":false%`).Scan(&n); err != nil || n == 0 {
			t.Fatalf("缺少前置拒绝审计: count=%d err=%v", n, err)
		}
	}

	// blocked→blocked 非法暂停：409 且 engine.IsPaused 不变、DB 任务状态不被改写。
	blockedID := createDelegation("blocked")
	var beforeStatus string
	if err := pg.QueryRow(`SELECT status FROM tasks WHERE id=$1`, tid).Scan(&beforeStatus); err != nil {
		t.Fatal(err)
	}
	w := request(http.MethodPost, fmt.Sprintf("/api/personal/delegations/%d/pause", blockedID), "")
	if w.Code != 409 {
		t.Fatalf("blocked 再暂停应 409: %d %s", w.Code, w.Body.String())
	}
	if s.engine.IsPaused(task.ID) {
		t.Fatal("blocked 再暂停 409 却暂停了 engine 任务")
	}
	var afterStatus string
	if err := pg.QueryRow(`SELECT status FROM tasks WHERE id=$1`, tid).Scan(&afterStatus); err != nil || afterStatus != beforeStatus {
		t.Fatalf("blocked 再暂停 409 却改写了任务状态: %q -> %q (%v)", beforeStatus, afterStatus, err)
	}
	g, _ := pg.GetDelegation(blockedID)
	if g == nil || g.State != "blocked" {
		t.Fatalf("blocked 委派状态异常: %+v", g)
	}

	// running→running 非法恢复：同样零 engine 副作用。
	runningID := createDelegation("running")
	w = request(http.MethodPost, fmt.Sprintf("/api/personal/delegations/%d/resume", runningID), "")
	if w.Code != 409 {
		t.Fatalf("running 再恢复应 409: %d %s", w.Code, w.Body.String())
	}
	if s.engine.IsPaused(task.ID) {
		t.Fatal("running 再恢复 409 却改动了 engine 暂停位")
	}
}

// ── P1 #4：replay.http 请求行畸形 ─────────────────────────────────────────────

func TestZ1FixReplayRequestLineMalformed(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{
			"http version tail not absorbed into query",
			"GET /api?page=1&token=SECRET HTTP/1.1\r\nHost: target.local\r\n\r\n",
			"GET /api?page=1&token={{token}} HTTP/1.1\nHost: {{Host}}\n",
		},
		{
			"matrix param literal ^ branch",
			"GET /api;token=SECRET%ZZ HTTP/1.1\r\nHost: target.local\r\n\r\n",
			"GET /api;token={{token}} HTTP/1.1\nHost: {{Host}}\n",
		},
		{
			"absolute form authority and query",
			"GET http://user:pw@target.local/api?api_key=K&x=1 HTTP/1.1\r\nHost: target.local\r\n\r\n",
			"GET http://{{Host}}/api?api_key={{api_key}}&x=1 HTTP/1.1\nHost: {{Host}}\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := string(buildEvidenceReplayTemplate([]byte(tc.in)))
			if !strings.Contains(got, tc.want) {
				t.Fatalf("请求行脱敏异常:\n got 含: %q\n want 含: %q\n 全文:\n%s", got, tc.want, got)
			}
			if strings.Contains(got, "HTTP%2F1.1") || strings.Contains(got, "ttoken=") || strings.Contains(got, "SECRET") {
				t.Fatalf("存在畸形或明文凭据: %s", got)
			}
		})
	}
	if got := redactReplayQueryLiteral("token=SECRET%ZZ"); got != "token={{token}}" {
		t.Fatalf("字面正则 ^ 分支 sep 错误: %q", got)
	}
	if got := redactReplayQueryLiteral("&token=SECRET"); got != "&token={{token}}" {
		t.Fatalf("字面正则 & 分支错误: %q", got)
	}
	if got := redactReplayQueryLiteral(";token=SECRET"); got != ";token={{token}}" {
		t.Fatalf("字面正则 ; 分支错误: %q", got)
	}
}

// ── P1 #5：报告中心 .html 纯文本导入 ─────────────────────────────────────────

func TestZ1FixReportsImportHTML(t *testing.T) {
	// db.DSN() 在启动期会把 ARTEX_PG_DSN 从进程环境抹掉；fixP0IsolatedServer
	// 内部经 testdb.Setup 重新读环境，此处用缓存 DSN 临时回填（t.Setenv 自动恢复）。
	if dsn, _, err := db.DSN(); err == nil && dsn != "" {
		t.Setenv("ARTEX_PG_DSN", dsn)
	}
	s, pg := fixP0IsolatedServer(t)
	ws := s.m.dir
	if err := os.MkdirAll(filepath.Join(ws, "notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "secrets"), 0o750); err != nil {
		t.Fatal(err)
	}
	htmlBody := "<html><body><h1>Z1 报告</h1><script>alert(1)</script></body></html>"
	if err := os.WriteFile(filepath.Join(ws, "notes", "z1.html"), []byte(htmlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// 发现面已收录 .html；导入面此前拒绝导致死按钮。
	dw := fixDo(t, s.reportsDiscover, http.MethodGet, "/api/reports/discover", "", "")
	if dw.Code != 200 || !strings.Contains(dw.Body.String(), "z1.html") {
		t.Fatalf("discover 应收录 .html: %d %s", dw.Code, dw.Body.String())
	}
	w := fixDo(t, s.reportsImport, http.MethodPost, "/api/reports/import", `{"path":"notes/z1.html"}`, "")
	if w.Code != 200 {
		t.Fatalf(".html 导入应 200: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID <= 0 {
		t.Fatalf("导入响应异常: %s %v", w.Body.String(), err)
	}
	rep, err := pg.GetReport(created.ID)
	if err != nil || rep == nil || rep.Content != htmlBody {
		t.Fatalf(".html 应按纯文本原样入库: %+v %v", rep, err)
	}
	// 控制面秘密策略对 .html 同样生效，不能借新白名单外泄。
	if err := os.WriteFile(filepath.Join(ws, "secrets", "z1.html"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	w = fixDo(t, s.reportsImport, http.MethodPost, "/api/reports/import", `{"path":"secrets/z1.html"}`, "")
	if w.Code != 403 {
		t.Fatalf("控制面 .html 应 403: %d %s", w.Code, w.Body.String())
	}
}

// ── P1 #6：每日 Brief 开关 + 阻塞桶深链 ──────────────────────────────────────

func TestZ1FixBriefToggleAndBlockedDeepLink(t *testing.T) {
	s, pg, _ := personalBriefTestDB(t)
	personalBriefSaveState(t, pg)
	// 用真实 task_id 建阻塞委派（personalCreateDelegation 强制 TaskID>0），
	// 防止用 task_id=NULL 的假数据绕开生产深链路径。
	task, err := pg.CreateTask("brief-deeplink-fixture", "验证阻塞委派深链", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	var delegID int64
	if err := pg.QueryRow(`INSERT INTO delegations (task_id, state) VALUES ($1,'blocked') RETURNING id`, task.ID).Scan(&delegID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM delegations WHERE id=$1`, delegID) })

	call := func() (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.personalGetBrief(rec, httptest.NewRequest(http.MethodGet, "/api/personal/brief", nil))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应非 JSON: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Code, out
	}
	if err := pg.SetSetting(settingBriefEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	code, out := call()
	if code != 200 || out["enabled"] != false {
		t.Fatalf("关闭时 GET 应 enabled=false: %d %+v", code, out)
	}
	brief, ok := out["brief"].(map[string]any)
	if !ok {
		t.Fatalf("关闭时仍应返回空 Brief 结构: %+v", out)
	}
	if items, _ := brief["items"].([]any); len(items) != 0 {
		t.Fatalf("关闭时不应构建任何条目: %+v", brief["items"])
	}

	if err := pg.SetSetting(settingBriefEnabled, "true"); err != nil {
		t.Fatal(err)
	}
	code, out = call()
	if code != 200 || out["enabled"] != true {
		t.Fatalf("开启时 GET 应 enabled=true: %d %+v", code, out)
	}
	brief, _ = out["brief"].(map[string]any)
	items, _ := brief["items"].([]any)
	found := false
	for _, raw := range items {
		it, _ := raw.(map[string]any)
		if it["delegation_id"] == float64(delegID) || fmt.Sprint(it["delegation_id"]) == strconv.FormatInt(delegID, 10) {
			found = true
			want := "/function/delegations?id=" + strconv.FormatInt(delegID, 10)
			if it["deep_link"] != want {
				t.Fatalf("阻塞委派深链应带 id: got %q want %q", it["deep_link"], want)
			}
		}
	}
	if !found {
		t.Fatalf("开启时未在 Brief 中找到阻塞委派 %d: %s", delegID, mustJSONString(items))
	}
}
