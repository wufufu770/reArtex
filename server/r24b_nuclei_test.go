package server

// S3-24B 发现 3：nucleiListSourcesHandler 直接回显 row.URL（历史带 userinfo 的
// 订阅明文进 GET 列表），PATCH 不复核 sub.URL（脏 URL 也能保存）。断言先于实现落地。

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestR24BNucleiListRedactsHistoricalURLAndPatchRejectsDirty(t *testing.T) {
	_, pg, h, tok := r23eReconEnv(t)
	dirtyURL := "https://r24b-user:r24b-pass@nuclei.example/r24b-secret.git?token=r24b-tok"
	id, err := pg.SaveNucleiSubscription(&db.NucleiSubscription{
		Name: "r24b-dirty", Kind: "custom", URL: dirtyURL, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteNucleiSubscription(id) })
	secrets := []string{"r24b-user", "r24b-pass", "r24b-tok", "r24b-secret.git", dirtyURL}

	code, body := w4aDo(t, h, tok, http.MethodGet, "/api/nuclei/subscriptions", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 订阅列表应 200: %d %s", code, body)
	}
	for _, secret := range secrets {
		if strings.Contains(body, secret) {
			t.Fatalf("GET 订阅列表回显历史凭据 URL 明文 %q: %s", secret, body)
		}
	}
	if !strings.Contains(body, "https://nuclei.example/…") {
		t.Fatalf("GET 订阅列表应输出脱敏 URL: %s", body)
	}

	// PATCH 保存前必须复核 sub.URL：历史脏 URL 一律 400，且不改动已存行。
	code, body = w4aDo(t, h, tok, http.MethodPatch, "/api/nuclei/subscriptions/"+itoa(id),
		map[string]any{"enabled": false})
	if code != http.StatusBadRequest {
		t.Fatalf("PATCH 脏 URL 订阅应 400: %d %s", code, body)
	}
	for _, secret := range secrets {
		if strings.Contains(body, secret) {
			t.Fatalf("PATCH 400 响应回显历史凭据 URL 明文 %q: %s", secret, body)
		}
	}
	sub, err := pg.GetNucleiSubscription(id)
	if err != nil || sub == nil || sub.URL != dirtyURL || !sub.Enabled {
		t.Fatalf("PATCH 拒绝后不应改写订阅: err=%v sub=%+v", err, sub)
	}
}
