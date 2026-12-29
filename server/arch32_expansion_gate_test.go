package server

// ARCH-3.2 红断言（Server 层）：三档门槛热更新快照、六个联动人工专属纪律零放宽、
// 自动验证队列开关默认常开 + 显式关闭时存量 queued/leased drain/人工接管。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func arch32TierHTTP(t *testing.T, h http.Handler, tok, method, path, body string) (int, map[string]any, string) {
	t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

func arch32ResetGateSettings(t *testing.T, pg *db.DB) {
	t.Helper()
	for _, name := range []string{db.ExpansionTierEnvKey, db.ValidationWorkerEnvKey} {
		prev, had := os.LookupEnv(name)
		_ = os.Unsetenv(name)
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(name, prev)
			} else {
				_ = os.Unsetenv(name)
			}
		})
	}
	for _, key := range []string{db.ExpansionTierSettingKey, db.ValidationWorkerSettingKey} {
		prev, had, err := pg.GetSetting(key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if had {
				_ = pg.SetSetting(key, prev)
			} else {
				_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, key)
			}
			_, _, _ = db.RefreshExpansionTier(nil)
			_ = db.InitValidationWorkerSwitch(nil)
		})
		_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, key)
	}
	_, _, _ = db.InitExpansionTier(pg)
	_ = db.InitValidationWorkerSwitch(pg)
}

func TestArch32ExpansionTierAPISnapshotAndHotUpdate(t *testing.T) {
	_, h, tok, pg := arch33CreateTaskHTTPFixture(t)
	arch32ResetGateSettings(t, pg)

	code, body, raw := arch32TierHTTP(t, h, tok, http.MethodGet, "/api/expansion-tier", "")
	if code != http.StatusOK || body["tier"] != db.ExpansionTierStrictManual {
		t.Fatalf("默认应 strict_manual: %d %s", code, raw)
	}
	if body["validation_worker_enabled"] != true {
		t.Fatalf("验证队列 worker 默认必须常开: %s", raw)
	}

	// P2-6：放宽档位必须显式 confirm；缺省确认应 400 且不改生效档位。
	code, _, raw = arch32TierHTTP(t, h, tok, http.MethodPut, "/api/expansion-tier", `{"tier":"guarded_auto"}`)
	if code != http.StatusBadRequest || db.CachedExpansionTier() != db.ExpansionTierStrictManual {
		t.Fatalf("放宽档位缺省 confirm 必须 400 且不改档位: %d %s cached=%q", code, raw, db.CachedExpansionTier())
	}
	// 热更新到 guarded_auto → 启动后缓存快照同步生效。
	code, body, raw = arch32TierHTTP(t, h, tok, http.MethodPut, "/api/expansion-tier", `{"tier":"guarded_auto","confirm":true}`)
	if code != http.StatusOK || body["tier"] != db.ExpansionTierGuardedAuto || db.CachedExpansionTier() != db.ExpansionTierGuardedAuto {
		t.Fatalf("热更新 guarded_auto 失败: %d %s cached=%q", code, raw, db.CachedExpansionTier())
	}
	// 非法值写入 400（不改变既有生效档位）；若外部把非法值写进 settings/env，
	// 生效档位与快照一律 fail-closed 到 strict_manual。
	code, _, raw = arch32TierHTTP(t, h, tok, http.MethodPut, "/api/expansion-tier", `{"tier":"unchecked"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("非法档位必须 400: %d %s", code, raw)
	}
	if err := pg.SetSetting(db.ExpansionTierSettingKey, "unchecked"); err != nil {
		t.Fatal(err)
	}
	code, body, raw = arch32TierHTTP(t, h, tok, http.MethodPost, "/api/expansion-tier/refresh", "")
	if code != http.StatusOK || body["tier"] != db.ExpansionTierStrictManual ||
		db.CachedExpansionTier() != db.ExpansionTierStrictManual {
		t.Fatalf("非法值不得放宽生效档位: %d %s cached=%q", code, raw, db.CachedExpansionTier())
	}
	// 外部改 settings 后经 refresh 热加载。
	if err := pg.SetSetting(db.ExpansionTierSettingKey, db.ExpansionTierFullAuto); err != nil {
		t.Fatal(err)
	}
	code, body, raw = arch32TierHTTP(t, h, tok, http.MethodPost, "/api/expansion-tier/refresh", "")
	if code != http.StatusOK || body["tier"] != db.ExpansionTierFullAuto || db.CachedExpansionTier() != db.ExpansionTierFullAuto {
		t.Fatalf("热加载失败: %d %s cached=%q", code, raw, db.CachedExpansionTier())
	}
}

func TestArch32ValidationWorkerSwitchDefaultAndDrain(t *testing.T) {
	s, fid := newRetestServer(t)
	pg := s.m.pg
	arch32ResetGateSettings(t, pg)
	if !db.CachedValidationWorkerEnabled() {
		t.Fatal("验证队列 worker 默认必须常开，保证存量 pending finding 收敛")
	}
	if err := pg.EnsureFindingValidationQueueSchema(); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid)
		_, _ = pg.Exec(`DELETE FROM finding_retests WHERE finding_id=$1`, fid)
	})

	// 构造存量 leased（含在途 retester 会话句柄）与 queued 两行（uq_valq_active：每 finding 仅 1 活跃行）。
	fid2, err := pg.AddFinding(0, 0, "arch32-drain-queued", "存量待验", "high", "summary", "proof", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid2)
		_, _ = pg.DeleteFinding(fid2)
	})
	if err := pg.EnqueueFindingValidation(t.Context(), fid, 0); err != nil {
		t.Fatal(err)
	}
	items, err := pg.LeaseDueValidations(t.Context(), "arch32-old-owner", 50, time.Minute)
	if err != nil || len(items) == 0 {
		t.Fatalf("取租约失败: %v %+v", err, items)
	}
	var leased *db.QueuedValidation
	for _, it := range items {
		if it.FindingID == fid {
			leased = it
			break
		}
	}
	if leased == nil {
		t.Fatal("未取到 fid 的租约")
	}
	if err := pg.EnqueueFindingValidation(t.Context(), fid2, 0); err != nil {
		t.Fatal(err)
	}
	// 模拟一个在途 retester 会话句柄（未完结）。
	if _, err := pg.Exec(`INSERT INTO finding_retests(finding_id, status, snapshot, notes)
		VALUES ($1,'running','{}'::jsonb,'arch32 drain fixture')`, fid); err != nil {
		t.Fatal(err)
	}
	var rcID int64
	if err := pg.QueryRow(`SELECT id FROM finding_retests WHERE finding_id=$1 ORDER BY id DESC LIMIT 1`, fid).Scan(&rcID); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetValidationRetest(t.Context(), leased.ID, rcID, "arch32-old-owner"); err != nil {
		t.Fatal(err)
	}
	activeBefore, err := pg.ListActiveValidationQueue(t.Context(), 100)
	if err != nil || len(activeBefore) < 2 {
		t.Fatalf("测试夹具应有 queued+leased 活跃行: n=%d err=%v", len(activeBefore), err)
	}

	// 显式关闭 worker → drain 存量活跃行为 manual_takeover，不调用 ApplyRetestVerdict。
	t.Setenv(db.ValidationWorkerEnvKey, "false")
	if db.ValidationWorkerEnabled(pg) {
		t.Fatal("显式 false 必须关闭 worker")
	}
	n, err := s.drainDisabledValidationQueue()
	if err != nil || n < 2 {
		t.Fatalf("drain 失败: n=%d err=%v", n, err)
	}
	activeAfter, err := pg.ListActiveValidationQueue(t.Context(), 100)
	if err != nil || len(activeAfter) != 0 {
		t.Fatalf("drain 后不得残留 queued/leased: n=%d err=%v", len(activeAfter), err)
	}
	var takeover int
	if err := pg.QueryRow(`SELECT COUNT(*) FROM finding_validation_queue
		WHERE finding_id IN ($1,$2) AND status='done' AND reason_code='manual_takeover'`, fid, fid2).Scan(&takeover); err != nil || takeover != 2 {
		t.Fatalf("drain 行必须带 manual_takeover 接管码: n=%d err=%v", takeover, err)
	}
	var retestStatus string
	if err := pg.QueryRow(`SELECT status FROM finding_retests WHERE id=$1`, rcID).Scan(&retestStatus); err != nil || retestStatus != "stopped" {
		t.Fatalf("在途 retester 会话必须收口为 stopped，避免悬挂: status=%q err=%v", retestStatus, err)
	}
	f, err := pg.GetFinding(fid)
	if err != nil || f == nil || f.Status != db.FindingPending {
		t.Fatalf("drain 不得绕过人工裁决直接改写 finding 状态: %+v err=%v", f, err)
	}
	// 幂等：重复 drain 无副作用。
	if n2, err := s.drainDisabledValidationQueue(); err != nil || n2 != 0 {
		t.Fatalf("drain 必须幂等: n=%d err=%v", n2, err)
	}
}

func TestArch32ManualDisciplineNotRelaxed(t *testing.T) {
	_, h, tok, pg := arch33CreateTaskHTTPFixture(t)
	arch32ResetGateSettings(t, pg)

	// 全档位下 peaksearch 仍要求人工专属 UI 头（403）。
	for _, tier := range []string{db.ExpansionTierStrictManual, db.ExpansionTierGuardedAuto, db.ExpansionTierFullAuto} {
		if _, err := db.SetExpansionTier(pg, tier); err != nil {
			t.Fatal(err)
		}
		code, _, raw := arch32TierHTTP(t, h, tok, http.MethodPost, "/api/peak-search/search", `{"query":"x"}`)
		if code != http.StatusForbidden || !strings.Contains(raw, "仅限人工界面") {
			t.Fatalf("%s 档不得放宽 peaksearch 人工专属头门槛: %d %s", tier, code, raw)
		}
	}

	// agent_triggers 六条件默认 false 的 schema 口径不得改动。
	rows, err := pg.Query(`SELECT column_name, column_default FROM information_schema.columns
		WHERE table_name='agent_triggers' AND column_name LIKE 'on_%' ORDER BY column_name`)
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		defaults[name] = def
	}
	_ = rows.Close()
	for _, name := range []string{"on_finding", "on_goal_met", "on_task_timeout", "on_tool_call", "on_task_create"} {
		if defaults[name] != "false" {
			t.Fatalf("agent_triggers.%s 默认必须为 false: %q", name, defaults[name])
		}
	}
	var intervalDef string
	if err := pg.QueryRow(`SELECT column_default FROM information_schema.columns
		WHERE table_name='agent_triggers' AND column_name='interval_sec'`).Scan(&intervalDef); err != nil || intervalDef != "0" {
		t.Fatalf("agent_triggers.interval_sec 默认必须为 0: %q err=%v", intervalDef, err)
	}
}

func TestArch32DisabledWorkerDrainHTTP(t *testing.T) {
	s, pg := taskHallTestServer(t)
	arch32ResetGateSettings(t, pg)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(db.ValidationWorkerEnvKey, "false")
	code, body, raw := arch32TierHTTP(t, h, tok, http.MethodPost,
		"/api/exploration/findings/validation-queue/drain", "")
	if code != http.StatusOK {
		t.Fatalf("drain 端点失败: %d %s", code, raw)
	}
	if body["manual_takeover"] != true {
		t.Fatalf("drain 响应须标明人工接管: %s", raw)
	}
	_ = fmt.Sprint(body)
}
