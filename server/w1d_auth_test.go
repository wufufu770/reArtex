package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/pathguard"
)

// TestW1DQueryTokenNotAccepted pins P2-14（替换后审查报告 §3.4）：
// ?token= 不再是鉴权载体（凭据进 query 会落访问日志 / Referer / 浏览器历史），
// 仅保留 Authorization: Bearer 与 artex_token cookie；/api/kb/* 的 X-KB-Token
// 服务令牌面在 requireAuth 中独立保留。
func TestW1DQueryTokenNotAccepted(t *testing.T) {
	key := []byte("w1d-query-token-test-key-0123456789")
	s := &Server{jwtKey: key}
	tok, err := signJWT(key)
	if err != nil {
		t.Fatalf("signJWT: %v", err)
	}
	h := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	// ① 带有效 JWT 但只在 ?token=：必须 401。
	req := httptest.NewRequest(http.MethodGet, "/api/w1d-probe?token="+url.QueryEscape(tok), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("?token=<valid JWT> 应 401，得到 %d %s", rec.Code, rec.Body.String())
	}
	if got := extractToken(req); got != "" {
		t.Fatalf("extractToken 不应再读 ?token=，得到 %q", got)
	}

	// ② cookie 载体仍正常鉴权。
	req = httptest.NewRequest(http.MethodGet, "/api/w1d-probe", nil)
	req.AddCookie(&http.Cookie{Name: "artex_token", Value: tok})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("artex_token cookie 应 200，得到 %d %s", rec.Code, rec.Body.String())
	}
	if got := extractToken(req); got != tok {
		t.Fatal("extractToken 应返回 cookie 中的 JWT")
	}

	// ③ Bearer 载体仍正常鉴权（含同时带 ?token= 的情形，只认 Bearer）。
	req = httptest.NewRequest(http.MethodGet, "/api/w1d-probe?token=bogus", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Authorization: Bearer 应 200，得到 %d %s", rec.Code, rec.Body.String())
	}
	if got := extractToken(req); got != tok {
		t.Fatal("extractToken 应返回 Bearer 中的 JWT")
	}
}

// TestW1DKBTokenPathguardDenied pins P2-1（替换后审查报告 §3.4）：
// cmd/artex/main.go 启动期必须把 <dataDir>/kb_token 登记进 pathguard 秘密清单，
// 使 agent 文件工具读取该令牌时被拒绝（连文件尚未创建的启动窗口同样拒绝）。
func TestW1DKBTokenPathguardDenied(t *testing.T) {
	mainPath := filepath.Join("..", "cmd", "artex", "main.go")
	src, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatalf("read %s: %v", mainPath, err)
	}
	registered := false
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, "RegisterSecretFile") &&
			strings.Contains(line, "dataAbs") &&
			strings.Contains(line, `"kb_token"`) {
			registered = true
			break
		}
	}
	if !registered {
		t.Fatalf("%s 未登记 <dataAbs>/kb_token 到 pathguard", mainPath)
	}

	dataAbs, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	kbToken := filepath.Join(dataAbs, "kb_token")
	// 与 main.go 同口径登记（刻意不预先创建文件，覆盖首次启动窗口）。
	pathguard.RegisterSecretFile(kbToken)
	input, err := json.Marshal(map[string]string{"file_path": kbToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := pathguard.Check("Read", input, ""); err == nil {
		t.Fatalf("pathguard 应拒绝读取 %s", kbToken)
	}
	// 同目录普通文件不受影响（文件名级精确拒绝，不是整目录封禁）。
	benign := filepath.Join(dataAbs, "notes.txt")
	benignInput, err := json.Marshal(map[string]string{"file_path": benign})
	if err != nil {
		t.Fatal(err)
	}
	if err := pathguard.Check("Read", benignInput, ""); err != nil {
		t.Fatalf("同目录普通文件不应被拒: %v", err)
	}
}
