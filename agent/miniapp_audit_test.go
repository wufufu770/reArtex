// K-11 静态审计八类检查测试：真产物目录夹具逐类断言；密钥纪律（只落指纹，
// 结果 JSON 里搜不到明文）；OSV 步的失败路径如实报错（不可达端点注入）、
// 无依赖合法空结果（零请求）。
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeMiniappFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mk := func(rel, content string) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk("app.json", `{"pages":["pages/index/index","pages/logs/logs"],"tabBar":{"list":[{"pagePath":"pages/index/index"}]}}`)
	mk("pages/index/index.js", `
wx.request({url:'https://api.example.com/v1/users'});
wx.request({url:'https://api.example.com/v1/orders'});
fetch('http://cdn.examplestatic.cn/lib.js');
const host = 'gw.example-internal.io';
const SECRET_KEY = 'a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6'; // 硬编码 api_key 形态（命名线索 apiKey=…）
const api_key = 'zz9y8x7w6v5u4t3s2r1q0p9o8n7m6l5k4'; // 词表命名面 api_key=…

`)
	mk("utils/cloud.js", `
wx.cloud.init({env:'prod-env-77'});
wx.cloud.callFunction({name:'getUser'});
wx.cloud.callFunction({name:'submitOrder'});
db.collection('users').get();
`)
	mk("utils/sign.js", `const sig = createHmac('sha256', key).update(body).digest('hex');`)
	mk("pages/logs/logs.js", `//# sourceMappingURL=data:application/json;base64,xyz`)
	mk("pages/logs/logs.map", `{"version":3,"sources":[]}`)
	mk("package.json", `{"dependencies":{"lodash":"4.17.21"},"devDependencies":{"axios":"^1.6.0"}}`)
	return dir
}

func TestMiniappAuditEightCategories(t *testing.T) {
	dir := writeMiniappFixture(t)
	res, err := MiniappAudit("wxTest", dir)
	if err != nil {
		t.Fatalf("审计失败: %v", err)
	}
	// ① 端点/域名（去重）。
	if len(res.Endpoints) < 3 {
		t.Fatalf("端点应≥3: %v", res.Endpoints)
	}
	foundAPI := false
	for _, e := range res.Endpoints {
		if strings.HasPrefix(e, "https://api.example.com/v1/users") {
			foundAPI = true
		}
	}
	if !foundAPI {
		t.Fatalf("端点去重缺失 api.example.com/v1/users: %v", res.Endpoints)
	}
	if !containsStr(res.Domains, "api.example.com") || !containsStr(res.Domains, "cdn.examplestatic.cn") || !containsStr(res.Domains, "gw.example-internal.io") {
		t.Fatalf("域名抽取不全: %v", res.Domains)
	}
	// ② 密钥线索：只落指纹+位置（api_key 词表命中第二行常量）。
	if len(res.SecretHints) == 0 {
		t.Fatalf("密钥线索缺失")
	}
	sum := sha256.Sum256([]byte("zz9y8x7w6v5u4t3s2r1q0p9o8n7m6l5k4"))
	wantFP := hex.EncodeToString(sum[:])[:16]
	ok := false
	for _, h := range res.SecretHints {
		if h.Kind == "api_key" && h.Fingerprint == wantFP && strings.Contains(h.File, "index.js") && h.Line > 0 {
			ok = true
		}
		if h.Fingerprint == "" {
			t.Fatalf("指纹为空的线索: %+v", h)
		}
	}
	if !ok {
		t.Fatalf("指纹/位置断言失败: %+v", res.SecretHints)
	}
	// ③ 云环境/函数/集合。
	if !containsStr(res.CloudEnvs, "prod-env-77") || !containsStr(res.CloudFuncs, "getUser") || !containsStr(res.CloudFuncs, "submitOrder") || !containsStr(res.Collections, "users") {
		t.Fatalf("云面抽取不全: envs=%v funcs=%v colls=%v", res.CloudEnvs, res.CloudFuncs, res.Collections)
	}
	// ④ 签名候选。
	if len(res.Signatures) == 0 || !containsStr(res.Signatures, "utils/sign.js") {
		t.Fatalf("签名候选缺失: %v", res.Signatures)
	}
	// ⑤ 路由表。
	if !containsStr(res.Routes, "pages/index/index") || !containsStr(res.Routes, "pages/logs/logs") {
		t.Fatalf("路由缺失: %v", res.Routes)
	}
	// ⑥ sourceMap。
	if !res.HasSourceMap {
		t.Fatalf(".map 与 sourceMappingURL 双面存在却未标注")
	}
	// ⑦ OSV 依赖清单（精确版本才送查：lodash=4.17.21 进、axios ^1.6.0 不进）。
	refsOnly, err := collectDeps(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(refsOnly) != 1 || refsOnly[0].Name != "lodash" || refsOnly[0].Version != "4.17.21" || refsOnly[0].Ecosystem != "npm" {
		t.Fatalf("OSV 送查清单不符（非精确版本应排除）: %+v", refsOnly)
	}
	// ⑧ 结果 JSON 双清白：搜不到任何一个密钥明文。
	raw, _ := json.Marshal(res)
	for _, secret := range []string{"a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6", "zz9y8x7w6v5u4t3s2r1q0p9o8n7m6l5k4"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("审计结果泄漏密钥明文！")
		}
	}
}

// 卡面验收③：OSV 步失败如实报错（不可达端点注入——无网环境不触真网）。
func TestMiniappOSVStepFailsExplicitly(t *testing.T) {
	dir := writeMiniappFixture(t)
	client := &OSVClient{Base: "http://127.0.0.1:1", Backoff: time.Nanosecond}
	refs, vulns, err := MiniappOSVStep(context.Background(), dir, client)
	if err == nil {
		t.Fatalf("OSV 不可达必须显式报错（不静默跳过、不谎报无漏洞）")
	}
	if len(vulns) != 0 {
		t.Fatalf("失败路径不得回半截结果: %v", vulns)
	}
	if len(refs) == 0 {
		t.Fatalf("失败路径也要如实回送查清单（审计记 osv_refs+osv_error）")
	}
}

// 无依赖清单 = 合法空结果（零 OSV 请求）。
func TestMiniappOSVStepNoDeps(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "app.js"), []byte("App({})"), 0o644)
	client := &OSVClient{Base: "http://127.0.0.1:1", Backoff: time.Nanosecond}
	refs, vulns, err := MiniappOSVStep(context.Background(), dir, client)
	if err != nil {
		t.Fatalf("无依赖清单应零请求合法空结果: %v", err)
	}
	if len(refs) != 0 || len(vulns) != 0 {
		t.Fatalf("无依赖应空: refs=%d vulns=%d", len(refs), len(vulns))
	}
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
