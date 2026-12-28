package server

// S3-23B 发现 4/5 定点回归：recon REST 面底层 DB/传输错误原文回显
// （HTTP 响应、verify_error、审计链）。断言先于实现落地。
//
//   - 表不存在（PG 42P01）时响应固定 500 文案 + 服务端日志，绝不回显表名/SQL；
//   - verify 失败写库与审计只写脱敏后的固定原因，不写 err.Error() 原文；
//   - 400 参数校验、fail-closed（清空 verified_at 并收回挂载门）保持。

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
)

// r23eReconEnv 建一个已配置凭据、已启用的 fofa 源。
func r23eReconEnv(t *testing.T) (*Server, *db.DB, http.Handler, string) {
	t.Helper()
	reconTestMasterKey(t)
	s, pg, h, tok := w3bServer(t)
	resetReconSource(t, pg, "fofa")
	if err := pg.SetReconSourceEnabled("fofa", true); err != nil {
		t.Fatal(err)
	}
	if err := pg.SaveReconSourceCredential("fofa", "a@b.c:key123"); err != nil {
		t.Fatal(err)
	}
	if err := pg.MarkReconSourceVerified("fofa", ""); err != nil {
		t.Fatal(err)
	}
	return s, pg, h, tok
}

// r23eAssertNoSourceInternals 断言响应/存储文本不含表名、SQLSTATE 与路径细节。
func r23eAssertNoSourceInternals(t *testing.T, where, text string) {
	t.Helper()
	low := strings.ToLower(text)
	for _, tok := range []string{
		"recon_sources", "42p01", "does not exist", "relation ", "sqlstate",
		"postgres", "/tmp/", "/home/", "master.key",
	} {
		if strings.Contains(low, tok) {
			t.Fatalf("%s 泄漏底层错误细节 %q: %s", where, tok, text)
		}
	}
}

func TestR23ERecon42P01ResponseHidesInternals(t *testing.T) {
	_, pg, h, tok := r23eReconEnv(t)
	// 制造真实的 PG 42P01（错误原文含 "relation \"recon_sources\" does not exist"）。
	w4aRenameTable(t, pg, "recon_sources")

	cases := []struct {
		name, method, path string
		body               any
	}{
		{"list", http.MethodGet, "/api/recon/sources", nil},
		{"credential", http.MethodPost, "/api/recon/sources/fofa/credential", map[string]any{"credential": "a@b.c:key"}},
		{"verify", http.MethodPost, "/api/recon/sources/fofa/verify", nil},
		{"toggle", http.MethodPatch, "/api/recon/sources/fofa", map[string]any{"enabled": false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := w4aDo(t, h, tok, tc.method, tc.path, tc.body)
			if tc.name == "verify" {
				// verify 保留既有 200 ok=false 契约，仅返回固定脱敏原因。
				if code != http.StatusOK || !strings.Contains(body, `"ok":false`) || !strings.Contains(body, reconVerifyFailureReason) {
					t.Fatalf("verify 应保持 200 ok=false + 固定原因，实际 %d %s", code, body)
				}
			} else {
				w4aExpectFixed(t, code, http.StatusInternalServerError, body, w4aGenericErr, "recon_sources")
			}
			r23eAssertNoSourceInternals(t, tc.name+" 响应", body)
		})
	}

	// 400 参数校验在表缺失时依然生效（不得把参数错吞成 500）。
	code, body := w4aDo(t, h, tok, http.MethodPost, "/api/recon/sources/not_a_source/credential",
		map[string]any{"credential": "x"})
	if code != http.StatusBadRequest {
		t.Fatalf("未知源应 400: %d %s", code, body)
	}
	code, body = w4aDo(t, h, tok, http.MethodPatch, "/api/recon/sources/fofa", map[string]any{"enabled": "bad"})
	if code != http.StatusBadRequest {
		t.Fatalf("非法 enabled 应 400: %d %s", code, body)
	}
}

// TestR23EReconVerifyErrorAndAuditRedacted 让 buildReconClient 收到含表名/路径的
// 底层错误（缺失主密钥文件路径含 recon_sources），钉住 HTTP 响应、verify_error
// 与审计 payload 三处均无表名且 fail-closed。
func TestR23EReconVerifyErrorAndAuditRedacted(t *testing.T) {
	_, pg, h, tok := r23eReconEnv(t)
	keyPath := filepath.Join(t.TempDir(), "recon_sources_42p01_missing.key")
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("断言前提不成立：密钥文件应不存在")
	}
	t.Setenv(config.MasterKeyFileEnv, keyPath)
	if _, err := config.MasterKey(); err == nil || !strings.Contains(err.Error(), "recon_sources") {
		t.Fatalf("断言前提不成立：底层错误应含表名，实际 %v", err)
	}

	code, body := w4aDo(t, h, tok, http.MethodPost, "/api/recon/sources/fofa/verify", nil)
	if code != http.StatusOK || !strings.Contains(body, `"ok":false`) || !strings.Contains(body, reconVerifyFailureReason) {
		t.Fatalf("verify 应保持 200 ok=false + 固定原因，实际 %d %s", code, body)
	}
	r23eAssertNoSourceInternals(t, "verify 响应", body)

	row, err := pg.GetReconSource("fofa")
	if err != nil || row == nil {
		t.Fatalf("读源态: %v %+v", err, row)
	}
	if row.VerifiedAt != nil {
		t.Fatal("verify 失败后 verified_at 必须清空（fail-closed）")
	}
	if row.VerifyErr == "" || !strings.Contains(row.VerifyErr, "凭据或数据源不可用") {
		t.Fatalf("verify_error 应写固定脱敏原因，实际 %q", row.VerifyErr)
	}
	r23eAssertNoSourceInternals(t, "verify_error", row.VerifyErr)

	var payload string
	err = pg.QueryRow(`SELECT payload::text FROM audit_events
		WHERE tool_name='recon' AND action='recon_verify_failed' ORDER BY seq DESC LIMIT 1`).Scan(&payload)
	if err != nil {
		t.Fatalf("读 recon_verify_failed 审计: %v", err)
	}
	if !strings.Contains(payload, "凭据或数据源不可用") {
		t.Fatalf("审计 payload 应写固定脱敏原因: %s", payload)
	}
	r23eAssertNoSourceInternals(t, "审计 payload", payload)

	usable, err := pg.ListUsableReconSources()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range usable {
		if u == "fofa" {
			t.Fatalf("verify 失败后 fofa 仍在挂载名单: %v", usable)
		}
	}
}
