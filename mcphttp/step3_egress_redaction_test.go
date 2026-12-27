package mcphttp

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// Step3 P2：出网拒绝审计写明文凭据 URL。
// mcphttp.doRequest → noteEgressDenial(target, err) → server.auditNetguardDenial
// 把 target 原样写进 append-only audit_events.payload，err 中的完整 URL 进 reason。
// 两者都必须剥掉 userinfo / query / fragment，同时保留 [MCP 出网] 前缀与拒绝留痕。
func TestStep3NoteEgressDenialRedactsCredentialURL(t *testing.T) {
	const secretUser = "tasktoken-s3cr3t"
	const secretKey = "SUPERSECRETAPIKEY"
	rawURL := "https://alice:" + secretUser + "@mcp.example.test/mcp?api_key=" + secretKey + "&x=1#frag"

	var targets, details []string
	prev := egressDenialAuditor
	egressDenialAuditor = func(target, detail string) {
		targets = append(targets, target)
		details = append(details, detail)
	}
	t.Cleanup(func() { egressDenialAuditor = prev })

	// err 中同样携带完整凭据 URL（net/http / url.Error 的常见形态）。
	err := errors.New("[MCP 出网] 拒绝连接 169.254.169.254（Get \"" + rawURL + "\"）")
	noteEgressDenial(rawURL, err)

	if len(targets) != 1 || len(details) != 1 {
		t.Fatalf("守卫拒绝必须留下一条审计，实际 %d 条", len(targets))
	}
	for label, s := range map[string]string{"target": targets[0], "detail": details[0]} {
		if strings.Contains(s, secretUser) || strings.Contains(s, secretKey) ||
			strings.Contains(s, "alice@") || strings.Contains(s, "api_key=") || strings.Contains(s, "#frag") {
			t.Fatalf("%s 泄露凭据 URL: %q", label, s)
		}
		if !strings.Contains(s, "https://mcp.example.test/mcp") {
			t.Fatalf("%s 应保留脱敏后的 scheme/host/path: %q", label, s)
		}
	}
	if !strings.HasPrefix(details[0], "["+egressPolicy.Name+"]") {
		t.Fatalf("审计详情必须保留策略前缀（不冒充）: %q", details[0])
	}

	// 前缀过滤不放松：别家错误仍不得触发钩子。
	noteEgressDenial(rawURL, errors.New("[别的策略] 拒绝连接 1.2.3.4"))
	if len(targets) != 1 {
		t.Fatalf("非本策略错误不得触发审计钩子: %+v", targets)
	}
}

func TestStep3DoRequestAuditsRedactedURL(t *testing.T) {
	const secretKey = "DO_NOT_LOG_ME"
	rawURL := "http://bob:hunter2@169.254.169.254/mcp?api_key=" + secretKey

	var targets, details []string
	prev := egressDenialAuditor
	egressDenialAuditor = func(target, detail string) {
		targets = append(targets, target)
		details = append(details, detail)
	}
	t.Cleanup(func() { egressDenialAuditor = prev })

	req, err := http.NewRequest(http.MethodPost, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doRequest(http.DefaultClient, req); err == nil {
		t.Fatal("范围外目的地必须被拒")
	}
	if len(targets) != 1 {
		t.Fatalf("策略拒绝必须留下一条审计，实际 %d 条", len(targets))
	}
	if strings.Contains(targets[0], "hunter2") || strings.Contains(targets[0], secretKey) ||
		strings.Contains(targets[0], "api_key=") {
		t.Fatalf("审计 target 泄露凭据: %q", targets[0])
	}
	if strings.Contains(details[0], "hunter2") || strings.Contains(details[0], secretKey) {
		t.Fatalf("审计 detail 泄露凭据: %q", details[0])
	}
	if !strings.HasPrefix(details[0], "["+egressPolicy.Name+"]") {
		t.Fatalf("审计详情必须保留策略前缀: %q", details[0])
	}
}
