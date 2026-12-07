package server

// mcp_servers.env 明文迁移（0.17.4）的测试面：env_file 列的解析语义（文件整体
// 优先、fail-visible）、保存期校验（带病路径/格式 400）、浏览器代理同步在
// env_file 模式下不写 env 列（列模式行为钉住不变）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

func TestResolveMCPEnv(t *testing.T) {
	// env_file 空 = 既有 env 列行为零变化
	colOnly := &db.MCPServer{Env: json.RawMessage(`{"A":"1"}`)}
	env, err := resolveMCPEnv(colOnly)
	if err != nil || env["A"] != "1" {
		t.Fatalf("列回落: %v %v", env, err)
	}

	// 文件整体优先：列内容整个不用（不做按键合并）
	dir := t.TempDir()
	fp := filepath.Join(dir, "env.json")
	if err := os.WriteFile(fp, []byte(`{"B":"from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	both := &db.MCPServer{Env: json.RawMessage(`{"A":"col","B":"col"}`), EnvFile: fp}
	env, err = resolveMCPEnv(both)
	if err != nil || len(env) != 1 || env["B"] != "from-file" {
		t.Fatalf("文件应整体优先（列整个不用）: %v err=%v", env, err)
	}

	// 读不到 = 明确报错（fail-visible，不静默回落列——否则「文件坏了」被伪装成「没配凭据」）
	miss := &db.MCPServer{Env: json.RawMessage(`{"A":"col"}`), EnvFile: filepath.Join(dir, "缺.json")}
	if _, err = resolveMCPEnv(miss); err == nil || !strings.Contains(err.Error(), "缺.json") {
		t.Fatalf("缺文件应报错且带路径: %v", err)
	}
	// 格式坏 = 明确报错
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte(`{not-json`), 0o600)
	if _, err = resolveMCPEnv(&db.MCPServer{EnvFile: bad}); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}

func TestPgSaveMCPEnvFileValidation(t *testing.T) {
	s, pg := taskHallTestServer(t)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("签 token: %v", err)
	}
	name := "t-envfile-" + rngSuffix()
	t.Cleanup(func() {
		all, _ := pg.ListMCP()
		for _, m := range all {
			if m.Name == name {
				_ = pg.DeleteMCP(m.ID)
			}
		}
	})

	// 坏路径 = 400（校验没做成≠保存成功，不带病落库）
	missing := filepath.Join(t.TempDir(), "缺.json")
	body := fmt.Sprintf(`{"name":%q,"transport":"http","url":"https://mcp.example.com","env":{},"env_file":%q,"enabled":false}`, name, missing)
	rec := mcpRealDo(h, tok, http.MethodPost, "/api/mcp", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("env_file 缺文件应 400: %d %s", rec.Code, rec.Body.String())
	}

	// 合法文件 = 200 落库；GET 读面回 env_file（路径非凭据，可显示）
	dir := t.TempDir()
	ok := filepath.Join(dir, "env.json")
	os.WriteFile(ok, []byte(`{"X-API-Key":"from-file"}`), 0o600)
	body = fmt.Sprintf(`{"name":%q,"transport":"http","url":"https://mcp.example.com","env":{"X-API-Key":"should-be-ignored"},"env_file":%q,"enabled":false}`, name, ok)
	rec = mcpRealDo(h, tok, http.MethodPost, "/api/mcp", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("env_file 合法应 200: %d %s", rec.Code, rec.Body.String())
	}
	var saved struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || saved.ID <= 0 {
		t.Fatalf("应回 id: %v %s", err, rec.Body.String())
	}
	all, err := pg.ListMCP()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range all {
		if m.ID == saved.ID {
			if m.EnvFile != ok {
				t.Fatalf("env_file 应落库: %+v", m)
			}
			// 连接期解析 = 文件整体优先：列里的 should-be-ignored 不生效
			env, rerr := resolveMCPEnv(m)
			if rerr != nil || env["X-API-Key"] != "from-file" {
				t.Fatalf("连接期解析应取文件值: %v err=%v", env, rerr)
			}
		}
	}
}

func TestSyncBrowserMCPProxyEnvFileMode(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })

	// 打开捕获态（代理+CA 非空）：测试在 server 包内，直接装配 traffic 记录器。
	tr, err := traffic.Open(filepath.Join(t.TempDir(), "traffic"), "127.0.0.1:0")
	if err != nil {
		t.Skipf("capture proxy unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { tr.Close() })
	m.traffic = tr
	m.trafficOn = true

	// 复用种子 browser 行（db.Open 必播），用例收尾恢复原状——共享派生库卫生。
	var seeded *db.MCPServer
	all, err := m.pg.ListMCP()
	if err != nil {
		t.Fatal(err)
	}
	for _, srv := range all {
		if srv.Name == browserMCPName {
			seeded = srv
		}
	}
	if seeded == nil {
		t.Fatal("种子 browser 行缺失")
	}
	origArgs, origEnv, origFile := seeded.Args, seeded.Env, seeded.EnvFile
	t.Cleanup(func() {
		seeded.Args, seeded.Env, seeded.EnvFile = origArgs, origEnv, origFile
		_, _ = m.pg.SaveMCP(seeded)
	})

	// ① env_file 模式：env 列不被写入（写进去也会被文件整体覆盖=静默乱写），
	// args 照常同步；列上的哨兵键保持原样。
	envFile := filepath.Join(t.TempDir(), "browser-env.json")
	if err := os.WriteFile(envFile, []byte(`{"NODE_EXTRA_CA_CERTS":"/from/file.pem"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	seeded.EnvFile = envFile
	seeded.Env = json.RawMessage(`{"SENTINEL":"keep"}`)
	if _, err := m.pg.SaveMCP(seeded); err != nil {
		t.Fatal(err)
	}
	m.syncBrowserMCPProxy()
	row1 := findMCPRow(t, m.pg, seeded.ID)
	if !strings.Contains(string(row1.Args), "--proxy-server") {
		t.Fatalf("args 应照常同步代理: %s", row1.Args)
	}
	// JSONB 回读带规范化空格，比较语义不比较字节
	var efEnv map[string]string
	if json.Unmarshal(row1.Env, &efEnv) != nil || len(efEnv) != 1 || efEnv["SENTINEL"] != "keep" {
		t.Fatalf("env_file 模式下 env 列必须原样（写 NODE_EXTRA_CA_CERTS 会被文件覆盖=静默乱写）: %s", row1.Env)
	}
	if row1.EnvFile != envFile {
		t.Fatalf("env_file 不应被改动: %s", row1.EnvFile)
	}

	// ② 列模式（无 env_file）：既有行为钉住——env 列注入 NODE_EXTRA_CA_CERTS=捕获 CA 路径。
	seeded.EnvFile = ""
	seeded.Env = json.RawMessage(`{}`)
	if _, err := m.pg.SaveMCP(seeded); err != nil {
		t.Fatal(err)
	}
	m.syncBrowserMCPProxy()
	row2 := findMCPRow(t, m.pg, seeded.ID)
	var colEnv map[string]string
	if json.Unmarshal(row2.Env, &colEnv) != nil || colEnv["NODE_EXTRA_CA_CERTS"] == "" {
		t.Fatalf("列模式应照旧注入 CA: env=%s", row2.Env)
	}
	if colEnv["NODE_EXTRA_CA_CERTS"] != tr.CACertPath() {
		t.Fatalf("CA 应为捕获代理证书路径: %s vs %s", colEnv["NODE_EXTRA_CA_CERTS"], tr.CACertPath())
	}
}

func findMCPRow(t *testing.T, pg *db.DB, id int64) *db.MCPServer {
	t.Helper()
	all, err := pg.ListMCP()
	if err != nil {
		t.Fatal(err)
	}
	for _, srv := range all {
		if srv.ID == id {
			return srv
		}
	}
	t.Fatalf("MCP 行 %d 丢失", id)
	return nil
}
