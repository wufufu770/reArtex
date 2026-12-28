package server

// S3-23C 发现 4 定点回归：Nuclei 订阅 URL 的 userinfo/query/fragment 拒绝、
// 审计链 URL 脱敏与失败 run/传输错误脱敏。断言先于实现落地。

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestR23ENucleiRejectsCredentialURLs(t *testing.T) {
	// 1) validateNucleiSourceURL 直钉：userinfo/query/fragment 一律拒且不回显原文。
	for _, raw := range []string{
		"https://r23e-user:r23e-pass@nuclei.example/private.git",
		"https://r23e-user@nuclei.example/private.git",
		"https://nuclei.example/private.git?token=r23e-tok",
		"https://nuclei.example/private.git#r23e-frag",
	} {
		if isLocal, err := validateNucleiSourceURL(raw); err == nil {
			t.Errorf("URL %q 应被拒（isLocal=%v）", raw, isLocal)
		} else {
			for _, secret := range []string{"r23e-pass", "r23e-user", "r23e-tok", "r23e-frag", raw} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("validateNucleiSourceURL 错误回显凭据/原 URL %q: %s", secret, err.Error())
				}
			}
		}
	}
	// 正向对照：纯 https 与本地绝对目录仍放行。
	if isLocal, err := validateNucleiSourceURL("https://github.com/pd/nuclei-templates"); err != nil || isLocal {
		t.Fatalf("合法 https URL 应放行: %v %v", isLocal, err)
	}
	dir := t.TempDir()
	if isLocal, err := validateNucleiSourceURL(dir); err != nil || !isLocal {
		t.Fatalf("本地绝对目录应放行: %v %v", isLocal, err)
	}
}

func TestR23ENucleiSaveURL400AndAuditRedacted(t *testing.T) {
	_, pg, h, tok := r23eReconEnv(t)
	badURL := "https://r23e-save-user:r23e-save-pass@nuclei.example/private.git?token=r23e-save-tok"
	code, body := w4aDo(t, h, tok, http.MethodPost, "/api/nuclei/subscriptions", map[string]any{
		"name": "r23e-userinfo", "kind": "official", "url": badURL,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("userinfo URL 应 400: %d %s", code, body)
	}
	for _, secret := range []string{"r23e-save-pass", "r23e-save-user", "r23e-save-tok"} {
		if strings.Contains(body, secret) {
			t.Fatalf("400 响应泄漏凭据 %q: %s", secret, body)
		}
	}
	var leaked int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE payload::text LIKE '%r23e-save-pass%'`).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("审计链泄漏 userinfo URL 明文 %d 行", leaked)
	}
	var subCount int
	if err := pg.QueryRow(`SELECT count(*) FROM nuclei_subscriptions WHERE url LIKE '%r23e-save-pass%'`).Scan(&subCount); err != nil {
		t.Fatal(err)
	}
	if subCount != 0 {
		t.Fatalf("userinfo URL 不应入库: %d 行", subCount)
	}

	// 合法订阅保存：审计 payload 的 url 只留 scheme://host/…。
	goodURL := "https://nuclei.example/r23e-org/private.git"
	code, body = w4aDo(t, h, tok, http.MethodPost, "/api/nuclei/subscriptions", map[string]any{
		"name": "r23e-clean", "kind": "official", "url": goodURL,
	})
	if code != http.StatusOK {
		t.Fatalf("合法订阅应 200: %d %s", code, body)
	}
	var id int64
	if err := pg.QueryRow(`SELECT id FROM nuclei_subscriptions WHERE name='r23e-clean'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteNucleiSubscription(id) })
	var payload string
	err := pg.QueryRow(`SELECT payload::text FROM audit_events
		WHERE tool_name='nuclei' AND action='nuclei_subscription_saved'
		  AND payload::jsonb->>'name'='r23e-clean' ORDER BY seq DESC LIMIT 1`).Scan(&payload)
	if err != nil {
		t.Fatalf("读订阅审计: %v", err)
	}
	if !strings.Contains(payload, "https://nuclei.example/…") || strings.Contains(payload, "r23e-org/private.git") {
		t.Fatalf("审计 payload 应脱敏 URL: %s", payload)
	}
}

func TestR23ENucleiFailureRunAndGitErrorRedacted(t *testing.T) {
	_, pg, h, tok := r23eReconEnv(t)
	// 绕过 API 直落一条含 userinfo 的旧订阅，钉住同步链路落到 nuclei_sync_runs
	// 的错误也不含明文。
	dirtyURL := "https://r23e-run-user:r23e-run-pass@nuclei.example/private.git"
	id, err := pg.SaveNucleiSubscription(&db.NucleiSubscription{
		Name: "r23e-dirty", Kind: "custom", URL: dirtyURL, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteNucleiSubscription(id) })

	code, body := w4aDo(t, h, tok, http.MethodPost, "/api/nuclei/subscriptions/"+itoa(id)+"/sync", nil)
	if code != http.StatusBadGateway {
		t.Fatalf("userinfo 订阅同步应 502: %d %s", code, body)
	}
	for _, secret := range []string{"r23e-run-pass", "r23e-run-user", "private.git"} {
		if strings.Contains(body, secret) {
			t.Fatalf("sync 响应泄漏 %q: %s", secret, body)
		}
	}
	var runErr string
	if err := pg.QueryRow(`SELECT error FROM nuclei_sync_runs WHERE source_id=$1 ORDER BY id DESC LIMIT 1`, id).Scan(&runErr); err != nil {
		t.Fatalf("读失败 run: %v", err)
	}
	for _, secret := range []string{"r23e-run-pass", "r23e-run-user", "private.git"} {
		if strings.Contains(runErr, secret) {
			t.Fatalf("失败 run 泄漏 %q: %s", secret, runErr)
		}
	}

	// runNucleiGit / recordNucleiFailure 直钉：git argv 与输出中的 URL 均脱敏。
	dir := t.TempDir()
	gitErr := runNucleiGit(context.Background(), dir, "clone", "--depth", "1",
		"https://r23e-git-user:r23e-git-pass@127.0.0.1:1/private.git", filepath.Join(dir, "clone"))
	if gitErr == nil {
		t.Fatal("不可达 git 源应失败")
	}
	for _, secret := range []string{"r23e-git-pass", "r23e-git-user", "127.0.0.1:1/private.git"} {
		if strings.Contains(gitErr.Error(), secret) {
			t.Fatalf("runNucleiGit 错误泄漏 %q: %s", secret, gitErr.Error())
		}
	}
	recordNucleiFailure(pg, id, time.Now(), errors.New("clone https://r23e-fail-user:r23e-fail-pass@nuclei.example/secret.git failed"))
	if err := pg.QueryRow(`SELECT error FROM nuclei_sync_runs WHERE source_id=$1 ORDER BY id DESC LIMIT 1`, id).Scan(&runErr); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"r23e-fail-pass", "r23e-fail-user", "secret.git"} {
		if strings.Contains(runErr, secret) {
			t.Fatalf("recordNucleiFailure 落库泄漏 %q: %s", secret, runErr)
		}
	}
}
