// K-11（0.15.237）小程序解包+审计 HTTP 层。走真实路由表（s.Handler()）+
// operator JWT：真 wxapkg 上传→产物清单→八类审计（密钥只落指纹、结果无明文、
// sourceMap 标注）→历史；坏魔数 400、路径逃逸 appid 400、无产物 404、
// OSV 失败路径（注入不可达端点）osv_error 如实透出；无 token 401 门。
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
)

// buildWxapkgBlob 构造一份合法 wxapkg 字节（与 miniprogram 包容器格式一致）。
func buildWxapkgBlob(files map[string]string) []byte {
	type entry struct {
		name      string
		off, size uint32
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	var body bytes.Buffer
	entries := make([]entry, 0, len(names))
	for _, n := range names {
		entries = append(entries, entry{name: n, off: uint32(body.Len()), size: uint32(len(files[n]))})
		body.WriteString(files[n])
	}
	var index bytes.Buffer
	binary.Write(&index, binary.BigEndian, uint32(len(entries)))
	for _, e := range entries {
		binary.Write(&index, binary.BigEndian, uint32(len(e.name)))
		index.WriteString(e.name)
		binary.Write(&index, binary.BigEndian, e.off)
		binary.Write(&index, binary.BigEndian, e.size)
	}
	var out bytes.Buffer
	out.WriteByte(0xBE)
	binary.Write(&out, binary.BigEndian, uint32(1))
	binary.Write(&out, binary.BigEndian, uint32(index.Len()))
	binary.Write(&out, binary.BigEndian, uint32(body.Len()))
	out.WriteByte(0xED)
	out.Write(index.Bytes())
	out.Write(body.Bytes())
	return out.Bytes()
}

func TestMiniprogramUnpackAuditAPI(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	// 测试注入：OSV 指到不可达端点（验证失败如实透出，不触真网）。
	prevOSV := mpOSVNew
	mpOSVNew = func() *agent.OSVClient { return &agent.OSVClient{Base: "http://127.0.0.1:1", Backoff: time.Nanosecond} }
	t.Cleanup(func() { mpOSVNew = prevOSV })

	// appid 词表闸（路径逃逸拒绝）。
	if w := do("POST", "/api/miniprogram/unpack?app_id=../evil", buildWxapkgBlob(map[string]string{"a.js": "x"})); w.Code != 400 {
		t.Fatalf("路径逃逸 appid 应 400，got %d", w.Code)
	}
	// 坏魔数 400。
	bad := buildWxapkgBlob(map[string]string{"a.js": "x"})
	bad[0] = 0xCE
	if w := do("POST", "/api/miniprogram/unpack?app_id=wx111", bad); w.Code != 400 {
		t.Fatalf("坏魔数应 400，got %d: %s", w.Code, w.Body.String())
	}
	// 无产物审计 404。
	if w := do("POST", "/api/miniprogram/audit", []byte(`{"app_id":"wxNope"}`)); w.Code != 404 {
		t.Fatalf("无产物审计应 404，got %d", w.Code)
	}
	// 真 wxapkg 解包：产物清单出现（验收①前半）。
	blob := buildWxapkgBlob(map[string]string{
		"app.js":               "App({})",
		"app.json":             `{"pages":["pages/index/index"],"tabBar":{"list":[{"pagePath":"pages/index/index"}]}}`,
		"pages/index/index.js": "wx.request({url:'https://api.example.com/v1'});const api_key='a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6';",
		"utils/cloud.js":       "wx.cloud.init({env:'prod-9'});wx.cloud.callFunction({name:'getUser'});db.collection('users');",
		"utils/sign.js":        "createHmac('sha256',k)",
		"pages/logs/logs.map":  "{}",
		"package.json":         `{"dependencies":{"lodash":"4.17.21"}}`,
	})
	w := do("POST", "/api/miniprogram/unpack?app_id=wx111", blob)
	if w.Code != 200 {
		t.Fatalf("解包应 200，got %d: %s", w.Code, w.Body.String())
	}
	var unpacked struct {
		Files []string `json:"files"`
	}
	json.Unmarshal(w.Body.Bytes(), &unpacked)
	if len(unpacked.Files) < 7 {
		t.Fatalf("产物清单不全: %v", unpacked.Files)
	}
	// 八类审计（osv=true → 注入的不可达端点 → osv_error 如实透出）。
	w = do("POST", "/api/miniprogram/audit", []byte(`{"app_id":"wx111","osv":true}`))
	if w.Code != 200 {
		t.Fatalf("审计应 200，got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Result agent.MiniappAuditResult `json:"result"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	res := resp.Result
	if len(res.Endpoints) == 0 || len(res.Domains) == 0 {
		t.Fatalf("端点/域名缺失: %v / %v", res.Endpoints, res.Domains)
	}
	if len(res.SecretHints) == 0 {
		t.Fatalf("密钥线索缺失")
	}
	sum := sha256Sum16("a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6")
	fpOK := false
	for _, h := range res.SecretHints {
		if h.Fingerprint == sum {
			fpOK = true
		}
	}
	if !fpOK {
		t.Fatalf("指纹断言失败: %+v", res.SecretHints)
	}
	if !containsStr2(res.CloudEnvs, "prod-9") || !containsStr2(res.CloudFuncs, "getUser") || !containsStr2(res.Collections, "users") {
		t.Fatalf("云面缺失: %v %v %v", res.CloudEnvs, res.CloudFuncs, res.Collections)
	}
	if len(res.Signatures) == 0 || len(res.Routes) == 0 || !res.HasSourceMap {
		t.Fatalf("签名/路由/sourceMap 缺失: %v %v %v", res.Signatures, res.Routes, res.HasSourceMap)
	}
	// OSV 失败如实透出（验收③）：osv_error 非空、osv_refs 有送查清单。
	if res.OSVError == "" || len(res.OSVRefs) == 0 {
		t.Fatalf("OSV 失败应显式报错并带送查清单: err=%q refs=%v", res.OSVError, res.OSVRefs)
	}
	if len(res.OSVVulns) != 0 {
		t.Fatalf("失败路径不得谎报漏洞: %v", res.OSVVulns)
	}
	// 结果与库双清白：全响应里搜不到密钥明文。
	if strings.Contains(w.Body.String(), "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6") {
		t.Fatalf("响应泄漏密钥明文！")
	}
	// OSV 关闭（osv=false）：不触网、无 osv_error、无「无漏洞」谎报面。
	w = do("POST", "/api/miniprogram/audit", []byte(`{"app_id":"wx111","osv":false}`))
	if w.Code != 200 || strings.Contains(w.Body.String(), "osv_error") {
		t.Fatalf("osv=false 应零出网：got %d %s", w.Code, w.Body.String())
	}
	// 历史面：两次审计都落库。
	w = do("GET", "/api/miniprogram/audits?app_id=wx111", nil)
	if w.Code != 200 {
		t.Fatalf("历史应 200，got %d", w.Code)
	}
	var hist struct {
		Audits []json.RawMessage `json:"audits"`
	}
	json.Unmarshal(w.Body.Bytes(), &hist)
	if len(hist.Audits) != 2 {
		t.Fatalf("历史应 2 行, got %d", len(hist.Audits))
	}
}

func sha256Sum16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

func TestMiniprogramAuditEndpointsRequireAuth(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/miniprogram/unpack?app_id=x"},
		{"POST", "/api/miniprogram/audit"},
		{"GET", "/api/miniprogram/audits?app_id=x"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("%s %s 无 token 应 401，got %d", tc.method, tc.path, w.Code)
		}
	}
}

func containsStr2(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
