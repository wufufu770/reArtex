package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// E-02 oracle 单测：httptest 假目标 + 机械断言矩阵（卡面验收逐条）。
// 探针全部走注入的客户端（httptest client）——oracle 自建直连被禁的纪律同时被
// 「nil Client 报错」用例钉死。

func oracleProbeFor(ts *httptest.Server, kind string) OracleProbe {
	return OracleProbe{Kind: kind, TargetURL: ts.URL + "/vuln", Param: "q", Client: ts.Client(), SleepSeconds: 1, Timeout: 5 * time.Second}
}

func TestFindingOracleNilClientFailsClosed(t *testing.T) {
	p := OracleProbe{Kind: "rce", TargetURL: "http://x/y", Param: "q"}
	if _, err := RunFindingOracle(context.Background(), p); err == nil || !strings.Contains(err.Error(), "受守卫") {
		t.Fatalf("nil Client 必须 fail-closed: %v", err)
	}
	p = OracleProbe{Kind: "rce", TargetURL: "", Param: "q", Client: http.DefaultClient}
	if _, err := RunFindingOracle(context.Background(), p); err == nil {
		t.Fatal("空 TargetURL 必须报错")
	}
}

func TestFindingOracleUnsupportedKind(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer ts.Close()
	res, err := RunFindingOracle(context.Background(), oracleProbeFor(ts, "info_disclosure"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != OracleUnsupported {
		t.Fatalf("映射表外类别必须 unsupported: %+v", res)
	}
	// 类别映射：三类进得来，其余进不来。
	if OracleKindForClass("rce", "") != "rce" || OracleKindForClass("", "存储型 XSS") != "xss" || OracleKindForClass("SSRF", "") != "ssrf" {
		t.Fatal("三类映射失败")
	}
	if OracleKindForClass("idor", "越权") != "" {
		t.Fatal("越权不应映射到任何探针")
	}
}

func TestFindingOracleRCEEcho(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		// 模拟命令注入回显：载荷里 echo 的 token 出现在响应。
		if i := strings.Index(q, "echo "); i >= 0 {
			tok := strings.Trim(strings.TrimSpace(q[i+5:]), "; ")
			_, _ = w.Write([]byte("output: " + tok + "\n"))
			return
		}
		_, _ = w.Write([]byte("normal page"))
	}))
	defer ts.Close()
	p := oracleProbeFor(ts, "rce")
	res, err := RunFindingOracle(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != OraclePass || res.Assertion != "rce_echo_token" {
		t.Fatalf("回显命中应 pass: %+v", res)
	}
	if res.Token == "" || res.EvidenceMarker != "validate:"+res.Token+":pass" {
		t.Fatalf("结果应回填 token 且标记一致: %+v", res)
	}
	// 不回显的目标 → fail（计时也过不了：normal page 不 sleep）。
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("static")) }))
	defer ts2.Close()
	res2, err := RunFindingOracle(context.Background(), oracleProbeFor(ts2, "rce"))
	if err != nil {
		t.Fatal(err)
	}
	if res2.Verdict != OracleFail || res2.EvidenceMarker != "" {
		t.Fatalf("无回显无计时应 fail 且无 pass 标记: %+v", res2)
	}
}

func TestFindingOracleRCETiming(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if strings.Contains(q, "sleep") {
			time.Sleep(900 * time.Millisecond) // ≥ 1s*0.8
		}
		_, _ = w.Write([]byte("delayed"))
	}))
	defer ts.Close()
	res, err := RunFindingOracle(context.Background(), oracleProbeFor(ts, "rce"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != OraclePass || res.Assertion != "rce_timing" {
		t.Fatalf("计时命中应 pass: %+v", res)
	}
}

func TestFindingOracleRCETimingBaselineTooSlow(t *testing.T) {
	// baseline 本身就慢（> N/2）→ 计时不可判，effect_pre_existed，不判 pass。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(700 * time.Millisecond) // baseline 700ms ≥ 1s/2
		_, _ = w.Write([]byte("slow page"))
	}))
	defer ts.Close()
	res, err := RunFindingOracle(context.Background(), oracleProbeFor(ts, "rce"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != OracleFail || !res.EffectPreExisted {
		t.Fatalf("baseline 过慢应 fail+pre_existed: %+v", res)
	}
}

func TestFindingOracleXSS(t *testing.T) {
	// 反射在可执行上下文 + 无 CSP → pass。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>" + r.URL.Query().Get("q") + "</html>")) // 原样反射
	}))
	defer ts.Close()
	res, err := RunFindingOracle(context.Background(), oracleProbeFor(ts, "xss"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != OraclePass || res.Assertion != "xss_reflect_context" {
		t.Fatalf("可执行上下文反射应 pass: %+v", res)
	}
	// 反射但被转义（token 在、<script> 被编码）→ fail。
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		escaped := strings.NewReplacer("<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(r.URL.Query().Get("q"))
		_, _ = w.Write([]byte("<html>" + escaped + "</html>"))
	}))
	defer ts2.Close()
	res2, err := RunFindingOracle(context.Background(), oracleProbeFor(ts2, "xss"))
	if err != nil {
		t.Fatal(err)
	}
	if res2.Verdict != OracleFail {
		t.Fatalf("转义区反射应 fail: %+v", res2)
	}
	// 反射在可执行上下文但正文带拦截性 CSP meta → fail（csp_blocks）。
	ts3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><head><meta http-equiv="Content-Security-Policy" content="script-src 'self'"></head><body>` + r.URL.Query().Get("q") + `</body></html>`))
	}))
	defer ts3.Close()
	res3, err := RunFindingOracle(context.Background(), oracleProbeFor(ts3, "xss"))
	if err != nil {
		t.Fatal(err)
	}
	if res3.Verdict != OracleFail || res3.Assertion != "csp_blocks" {
		t.Fatalf("拦截性 CSP 应 fail: %+v", res3)
	}
}

func TestFindingOracleSSRF(t *testing.T) {
	// 元数据特征命中 → pass。
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if strings.Contains(q, "169.254.169.254") {
			_, _ = w.Write([]byte("ami-id\nami-0123456789abcdef0\ninstance-id"))
			return
		}
		_, _ = w.Write([]byte("plain page"))
	}))
	defer ts.Close()
	res, err := RunFindingOracle(context.Background(), oracleProbeFor(ts, "ssrf"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Verdict != OraclePass || res.Assertion != "ssrf_content_feature" {
		t.Fatalf("元数据特征应 pass: %+v", res)
	}
	// 只回错误页 → fail。
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("error: bad url " + r.URL.Query().Get("q")))
	}))
	defer ts2.Close()
	res2, err := RunFindingOracle(context.Background(), oracleProbeFor(ts2, "ssrf"))
	if err != nil {
		t.Fatal(err)
	}
	if res2.Verdict != OracleFail || res2.EvidenceMarker != "" {
		t.Fatalf("错误页不算命中: %+v", res2)
	}
	// baseline 已含特征（页面本来就展示 /etc/passwd 特征行）→ effect_pre_existed 不判 pass。
	ts3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("root:x:0:0:0:0::/root:/bin/bash 常驻展示页"))
	}))
	defer ts3.Close()
	res3, err := RunFindingOracle(context.Background(), oracleProbeFor(ts3, "ssrf"))
	if err != nil {
		t.Fatal(err)
	}
	if res3.Verdict != OracleFail || !res3.EffectPreExisted {
		t.Fatalf("baseline 已含特征应 fail+pre_existed: %+v", res3)
	}
}

func TestFindingOracleTokenUniqueness(t *testing.T) {
	a, err := newOracleToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := newOracleToken()
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) != 32 {
		t.Fatalf("token 应唯一且 16 字节 hex: %q %q", a, b)
	}
}
