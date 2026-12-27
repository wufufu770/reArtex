package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// E-07 对抗性自检测试：httptest 假目标——「只对固定条件有效」的假漏洞在各变体下
// 现形；三变体全过才 Passed=true；成本门按严重度裁变体数。
func adversarialEchoServer(t *testing.T, echo func(r *http.Request) bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if q == "" || !echo(r) {
			return
		}
		// 模拟真实命令注入执行：只有 "; echo <token> ;" 这种命令包装才输出
		// token；纯 token 对照与任意原样查询回显不输出 token，避免反射页假通过。
		const prefix, suffix = "; echo ", " ;"
		if strings.HasPrefix(q, prefix) && strings.HasSuffix(q, suffix) {
			out := strings.TrimSuffix(strings.TrimPrefix(q, prefix), suffix)
			if out != "" && !strings.ContainsAny(out, " \t\r\n") {
				_, _ = w.Write([]byte("resp:" + out))
			}
		}
	}))
}

// P2-10：纯反射型回显（把 q 原样写回响应）不是 RCE，机械断言必须 fail-closed。
func TestRCEEchoRejectsPlainReflection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("resp:" + r.URL.Query().Get("q")))
	}))
	defer srv.Close()
	res, err := RunFindingOracle(context.Background(), OracleProbe{
		Kind: "rce", TargetURL: srv.URL, Param: "q", Client: srv.Client(),
		Timeout: 5 * time.Second, SleepSeconds: 1, Token: "reflectonlytoken",
	})
	if err != nil {
		t.Fatalf("oracle: %v", err)
	}
	if res.Verdict == OraclePass {
		t.Fatalf("纯查询回显不得判 RCE pass: %+v", res)
	}
}

func adversarialProbe(t *testing.T, srv *httptest.Server) OracleProbe {
	t.Helper()
	return OracleProbe{Kind: "rce", TargetURL: srv.URL, Param: "q",
		Client: srv.Client(), Timeout: 10 * time.Second, SleepSeconds: 1}
}

func TestAdversarialAllVariantsPass(t *testing.T) {
	srv := adversarialEchoServer(t, func(r *http.Request) bool { return true })
	defer srv.Close()
	res, err := RunAdversarialSelfCheck(context.Background(),
		adversarialProbe(t, srv), VariantsForSeverity("critical"))
	if err != nil {
		t.Fatalf("自检: %v", err)
	}
	if !res.Passed || len(res.Variants) != 3 {
		t.Fatalf("无条件回显目标应三变体全过: %+v", res)
	}
	for _, v := range res.Variants {
		if !v.Passed {
			t.Fatalf("变体 %s 不应失败: %+v", v.Name, v)
		}
	}
}

func TestAdversarialParamOrderFakeVuln(t *testing.T) {
	// 只对「q 在首位」的固定参数序有效：默认 Encode 升序恰好 q 在前（过），
	// 逆序变体 z 在前（现形）。
	srv := adversarialEchoServer(t, func(r *http.Request) bool {
		return strings.HasPrefix(r.URL.RawQuery, "q=")
	})
	defer srv.Close()
	base := adversarialProbe(t, srv)
	base.TargetURL = srv.URL + "?z=1"
	res, err := RunAdversarialSelfCheck(context.Background(), base, VariantsForSeverity("high"))
	if err != nil {
		t.Fatalf("自检: %v", err)
	}
	if res.Passed {
		t.Fatal("参数序假漏洞应整体不通过")
	}
	byName := map[string]bool{}
	for _, v := range res.Variants {
		byName[v.Name] = v.Passed
	}
	if byName["param_order"] {
		t.Fatal("param_order 变体应现形失败")
	}
	if !byName["identity"] || !byName["client"] {
		t.Fatalf("其余变体应照常通过: %+v", byName)
	}
}

func TestAdversarialClientFingerprintFakeVuln(t *testing.T) {
	// 只对非 curl UA 有效：client 变体（curl 指纹）现形。
	srv := adversarialEchoServer(t, func(r *http.Request) bool {
		return !strings.Contains(r.Header.Get("User-Agent"), "curl")
	})
	defer srv.Close()
	res, err := RunAdversarialSelfCheck(context.Background(),
		adversarialProbe(t, srv), VariantsForSeverity("critical"))
	if err != nil {
		t.Fatalf("自检: %v", err)
	}
	if res.Passed {
		t.Fatal("客户端指纹假漏洞应整体不通过")
	}
	for _, v := range res.Variants {
		if v.Name == "client" && v.Passed {
			t.Fatal("client 变体应失败")
		}
		if v.Name != "client" && !v.Passed {
			t.Fatalf("变体 %s 不应失败: %+v", v.Name, v)
		}
	}
}

func TestAdversarialIdentityFakeVuln(t *testing.T) {
	// 只对带 URL 内嵌凭据（Basic 认证）的请求有效：identity 变体剥凭据后现形。
	srv := adversarialEchoServer(t, func(r *http.Request) bool {
		return r.Header.Get("Authorization") != ""
	})
	defer srv.Close()
	target := strings.Replace(srv.URL, "http://", "http://taskuser:pw@", 1)
	probe := adversarialProbe(t, srv)
	probe.TargetURL = target
	res, err := RunAdversarialSelfCheck(context.Background(), probe, VariantsForSeverity("high"))
	if err != nil {
		t.Fatalf("自检: %v", err)
	}
	if res.Passed {
		t.Fatal("凭据依赖假漏洞应整体不通过")
	}
	for _, v := range res.Variants {
		if v.Name == "identity" && v.Passed {
			t.Fatal("identity 变体应失败")
		}
	}
}

func TestVariantsForSeverityCostGate(t *testing.T) {
	if got := VariantsForSeverity("critical"); len(got) != 3 {
		t.Fatalf("critical 应全量三组: %d", len(got))
	}
	if got := VariantsForSeverity("high"); len(got) != 3 {
		t.Fatalf("high 应全量三组: %d", len(got))
	}
	for _, sev := range []string{"medium", "low", ""} {
		if got := VariantsForSeverity(sev); len(got) != 1 || got[0].Name != "identity" {
			t.Fatalf("%s 应只跑 identity: %d", sev, len(got))
		}
	}
}
