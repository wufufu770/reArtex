package server

// D-03-W3（0.15.144）：运行档位改档 API。PG 用例：无库自动跳过（仓库通用模式，
// 同 task_difficulty_api_test）。
//
// 卡面测试点：改档 200（含乐观锁 version 前进）/ 非法 level 400 / version 冲突
// 409 / 审计恰一条（action=run_profile.changed，old/new level 与操作者同载）/
// 未登录 401。另钉 GET 读面（乐观锁的 version 读源）与 flag 关时 L2/L3 只落库
// 不生效（effective_level 恒 L1）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func newRunProfileAPITest(t *testing.T) (*Server, *Manager, string, func(method, path, body string, withAuth bool) (int, map[string]any)) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	// 与 wiringServer 同款卫生：用例结束必须 Close——泄漏的 manager 会带着后台
	// 循环（notifier/归档/reconcile）跨用例存活，污染共享 PG 上的后续用例
	// （0.15.144 教训：泄漏 manager 是 strategy_wiring 用例被干扰的元凶之一）。
	t.Cleanup(func() { m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	if err := m.pg.EnsureRunProfileSchema(); err != nil {
		t.Fatalf("run profile schema: %v", err)
	}
	scopeCID := arch33HTTPScopeCompany(t, m.pg)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, withAuth bool) (int, map[string]any) {
		t.Helper()
		// ARCH-3.3：createTask 强制 scope；本用例测运行档位契约，补显式企业范围。
		if method == http.MethodPost && path == "/api/tasks" && body != "" && !strings.Contains(body, "company_ids") {
			body = strings.TrimSuffix(body, "}") + fmt.Sprintf(`,"company_ids":[%d]}`, scopeCID)
		}
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		if withAuth {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	return s, m, tok, do
}

// TestRunProfileAPI 覆盖改档闭环：默认档读面 → 首建 L3 → 非法 400 → 冲突 409
// → 再改 L2 → 未登录 401；审计全程恰两条（两次成功变更各一条）。
func TestRunProfileAPI(t *testing.T) {
	s, m, tok, do := newRunProfileAPITest(t)
	// 审计计数按 payload.task_id 过滤：audit_events 跨用例持久在共享 PG 集群上，
	// 全局计数会被 Gate 用例/未来用例污染（与 run_profile_gate_test 同一教训）。
	audits := func(taskID string) int {
		t.Helper()
		var n int
		if err := m.pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE action='run_profile.changed' AND payload::jsonb->>'task_id'=$1`, taskID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 建一个真实任务（run_profiles.task_id 有 FK）。
	code, out := do(http.MethodPost, "/api/tasks", `{"description":"d03w3-profile","goal":"档位闭环"}`, true)
	if code != 201 {
		t.Fatalf("建任务: %d %v", code, out)
	}
	taskID, _ := out["id"].(string)
	if taskID == "" {
		t.Fatalf("建任务缺 id: %v", out)
	}
	// 与 wiringTask 同款：用例结束删任务——共享 PG 上不留带 open 目标的可派发
	// 残留（会诱导后续用例的派发/planner 机器先为它发请求）。
	t.Cleanup(func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) })

	// 未登录：GET/POST 都 401（requireAuth 全局包裹，模型侧与匿名侧不可达）。
	if code, _ := do(http.MethodGet, fmt.Sprintf("/api/tasks/%s/profile", taskID), "", false); code != 401 {
		t.Fatalf("未登录 GET 应 401，实际 %d", code)
	}
	if code, _ := do(http.MethodPost, fmt.Sprintf("/api/tasks/%s/profile", taskID), `{"level":"L3","version":0}`, false); code != 401 {
		t.Fatalf("未登录 POST 应 401，实际 %d", code)
	}
	if n := audits(taskID); n != 0 {
		t.Fatalf("未登录请求不得写审计，实际 %d 条", n)
	}

	// 默认档读面：无记录 → level=L1/version=0/is_default，flag 关 → effective=L1。
	code, out = do(http.MethodGet, fmt.Sprintf("/api/tasks/%s/profile", taskID), "", true)
	if code != 200 {
		t.Fatalf("GET 默认档: %d %v", code, out)
	}
	if out["level"] != db.RunProfileL1 || out["is_default"] != true || fmt.Sprint(out["version"]) != "0" {
		t.Fatalf("默认档应为 L1/version=0/is_default: %v", out)
	}
	if out["effective_level"] != db.RunProfileL1 || out["flag_enabled"] != false {
		t.Fatalf("flag 关时 effective 应恒 L1 且 flag_enabled=false: %v", out)
	}

	// 首建 L3（version=0）：200，old_level=L1；flag 关 → 只落库，effective 仍 L1。
	code, out = do(http.MethodPost, fmt.Sprintf("/api/tasks/%s/profile", taskID), `{"level":"L3","version":0}`, true)
	if code != 200 {
		t.Fatalf("首建 L3: %d %v", code, out)
	}
	if out["ok"] != true || out["old_level"] != db.RunProfileL1 || out["level"] != db.RunProfileL3 {
		t.Fatalf("首建响应应 ok/old=L1/new=L3: %v", out)
	}
	if out["effective_level"] != db.RunProfileL1 {
		t.Fatalf("flag 关时 L3 变更只落库不生效（effective 仍 L1）: %v", out)
	}
	if n := audits(taskID); n != 1 {
		t.Fatalf("首建改档审计应恰 1 条，实际 %d", n)
	}

	// 非法 level → 400；缺 version → 400；审计不变。
	for _, bad := range []string{`{"level":"L9","version":1}`, `{"level":"auto","version":1}`, `{"level":"L2"}`, `not json`} {
		if code, _ := do(http.MethodPost, fmt.Sprintf("/api/tasks/%s/profile", taskID), bad, true); code != 400 {
			t.Fatalf("非法请求 %q 应 400，实际 %d", bad, code)
		}
	}
	if n := audits(taskID); n != 1 {
		t.Fatalf("非法请求不得写审计，实际 %d 条", n)
	}

	// 版本冲突：stale version → 409 + 回带 current_version/current_level；审计不变。
	code, out = do(http.MethodPost, fmt.Sprintf("/api/tasks/%s/profile", taskID), `{"level":"L2","version":99}`, true)
	if code != 409 {
		t.Fatalf("stale version 应 409，实际 %d %v", code, out)
	}
	if fmt.Sprint(out["current_version"]) != "1" || out["current_level"] != db.RunProfileL3 {
		t.Fatalf("409 应回带 current_version=1/current_level=L3: %v", out)
	}
	if n := audits(taskID); n != 1 {
		t.Fatalf("冲突变更不得写审计，实际 %d 条", n)
	}

	// 用读面拿当前 version 再改（乐观锁常规回路）：L3 → L2，审计恰两条。
	code, out = do(http.MethodGet, fmt.Sprintf("/api/tasks/%s/profile", taskID), "", true)
	if code != 200 {
		t.Fatalf("GET 改后档位: %d %v", code, out)
	}
	if out["level"] != db.RunProfileL3 || out["is_default"] != false || fmt.Sprint(out["version"]) != "1" {
		t.Fatalf("GET 应读到已落库 L3/version=1: %v", out)
	}
	if got, _ := out["updated_by"].(string); got != "ARTEX" {
		t.Fatalf("updated_by 应为人工账号 ARTEX，实际 %q", got)
	}
	code, out = do(http.MethodPost, fmt.Sprintf("/api/tasks/%s/profile", taskID), `{"level":"L2","version":1}`, true)
	if code != 200 {
		t.Fatalf("L3→L2: %d %v", code, out)
	}
	if out["old_level"] != db.RunProfileL3 || out["level"] != db.RunProfileL2 {
		t.Fatalf("再改响应应 old=L3/new=L2: %v", out)
	}
	if fmt.Sprint(out["version"]) != "2" {
		t.Fatalf("改后 version 应前进到 2: %v", out)
	}
	if n := audits(taskID); n != 2 {
		t.Fatalf("两次成功变更审计应恰 2 条，实际 %d", n)
	}
	// 审计载荷：old/new level 与操作者同载（卡面②）。
	var actor, updatedBy, oldLevel, newLevel, auditTask string
	if err := m.pg.QueryRow(`SELECT actor, payload::jsonb->>'updated_by',
payload::jsonb->>'old_level', payload::jsonb->>'new_level', payload::jsonb->>'task_id'
FROM audit_events WHERE action='run_profile.changed' ORDER BY seq DESC LIMIT 1`).Scan(
		&actor, &updatedBy, &oldLevel, &newLevel, &auditTask); err != nil {
		t.Fatalf("读变更审计: %v", err)
	}
	if actor != "ARTEX" || updatedBy != "ARTEX" {
		t.Fatalf("审计 Actor/updated_by 应为人工账号 ARTEX，实际 actor=%s updated_by=%s", actor, updatedBy)
	}
	if oldLevel != db.RunProfileL3 || newLevel != db.RunProfileL2 {
		t.Fatalf("审计应含新旧档位 L3→L2，实际 %s→%s", oldLevel, newLevel)
	}
	if auditTask != taskID {
		t.Fatalf("审计 payload.task_id 应为 %s，实际 %s", taskID, auditTask)
	}

	// 不存在的任务 → 404（FK 之前先由 handler 挡）。
	if code, _ := do(http.MethodGet, "/api/tasks/999999/profile", "", true); code != 404 {
		t.Fatalf("不存在任务 GET 应 404，实际 %d", code)
	}
	if code, _ := do(http.MethodPost, "/api/tasks/999999/profile", `{"level":"L1","version":0}`, true); code != 404 {
		t.Fatalf("不存在任务 POST 应 404，实际 %d", code)
	}

	// 方法不允许：PUT → 405（Allow 头）。
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/tasks/%s/profile", taskID), nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 405 {
		t.Fatalf("PUT 应 405，实际 %d", rec.Code)
	}
}

// TestRunProfileAPIFlagOnL2L3Effective：flag 开 + L3 → GET 的 effective_level=L3
// （与 flag 关的只落库不生效对照——前端「能力未开」提示的数据源）。
func TestRunProfileAPIFlagOnL2L3Effective(t *testing.T) {
	_, m, _, do := newRunProfileAPITest(t)
	code, out := do(http.MethodPost, "/api/tasks", `{"description":"d03w3-flag","goal":"flag 开生效面"}`, true)
	if code != 201 {
		t.Fatalf("建任务: %d %v", code, out)
	}
	taskID, _ := out["id"].(string)
	if err := m.pg.SetSetting(RunProfileL2L3SettingKey, "true"); err != nil {
		t.Fatalf("开 flag: %v", err)
	}
	// 同上：删任务不留残留；flag 回 false 已有 Cleanup。
	t.Cleanup(func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) })
	t.Cleanup(func() { _ = m.pg.SetSetting(RunProfileL2L3SettingKey, "false") })
	code, out = do(http.MethodPost, fmt.Sprintf("/api/tasks/%s/profile", taskID), `{"level":"L3","version":0}`, true)
	if code != 200 {
		t.Fatalf("首建 L3: %d %v", code, out)
	}
	if out["flag_enabled"] != true || out["effective_level"] != db.RunProfileL3 {
		t.Fatalf("flag 开时 L3 应生效（flag_enabled=true/effective=L3）: %v", out)
	}
	code, out = do(http.MethodGet, fmt.Sprintf("/api/tasks/%s/profile", taskID), "", true)
	if code != 200 {
		t.Fatalf("GET: %d %v", code, out)
	}
	if out["effective_level"] != db.RunProfileL3 || fmt.Sprint(out["version"]) != "1" {
		t.Fatalf("GET 应读到 effective=L3/version=1: %v", out)
	}
}
