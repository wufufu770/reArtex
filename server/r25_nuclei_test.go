package server

// S3-25 P2 残余 1（先钉断言再改实现）：历史 nuclei_sync_runs.error 里的明文
// 凭据 URL 经 GET /api/nuclei/subscriptions 的 last_run.error 与
// GET /api/nuclei/sync-runs 的 runs[].error 回显。只改读面，DB 历史行保持原样。

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestR25NucleiHistoricalRunErrorRedactedOnRead(t *testing.T) {
	_, pg, h, tok := r23eReconEnv(t)
	cleanURL := "https://nuclei.example/r25-clean.git"
	id, err := pg.SaveNucleiSubscription(&db.NucleiSubscription{
		Name: "r25-clean-source", Kind: "custom", URL: cleanURL, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM nuclei_sync_runs WHERE source_id=$1`, id)
		_ = pg.DeleteNucleiSubscription(id)
	})

	rawErr := "git clone failed: https://r25-user:r25-pass@nuclei.example/r25-secret.git?token=r25-tok#frag"
	runID, err := pg.RecordNucleiSyncRun(&db.NucleiSyncRun{
		SourceID: id, Error: rawErr,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 只改读面：DB 历史行不得被清理或改写。
	runs, err := pg.ListNucleiSyncRuns(id, 1)
	if err != nil || len(runs) != 1 || runs[0].ID != runID || runs[0].Error != rawErr {
		t.Fatalf("历史 run.error 不应被改写: runs=%+v err=%v", runs, err)
	}

	secrets := []string{"r25-user", "r25-pass", "r25-tok", "r25-secret.git", rawErr}
	assertNoSecret := func(where, body string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(body, s) {
				t.Fatalf("%s 回显历史 run.error 明文凭据 %q: %s", where, s, body)
			}
		}
		if !strings.Contains(body, "https://nuclei.example/…") {
			t.Fatalf("%s 应输出脱敏后的 URL: %s", where, body)
		}
	}

	code, body := w4aDo(t, h, tok, http.MethodGet, "/api/nuclei/subscriptions", nil)
	if code != http.StatusOK {
		t.Fatalf("GET 订阅列表应 200: %d %s", code, body)
	}
	assertNoSecret("GET /api/nuclei/subscriptions last_run.error", body)

	code, body = w4aDo(t, h, tok, http.MethodGet, "/api/nuclei/sync-runs?source_id="+itoa(id), nil)
	if code != http.StatusOK {
		t.Fatalf("GET sync-runs 应 200: %d %s", code, body)
	}
	assertNoSecret("GET /api/nuclei/sync-runs runs[].error", body)
}
