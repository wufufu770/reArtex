package server

// 会话任务入口（POST /api/sessions/{id}/task-intake）的 HTTP 面回归。
//
// 钉住四条边界：
//   - 无 token → 401（入口在 requireAuth 之内）；
//   - scope 缺失 → 400 且**一个任务都不建**（唯一不可猜的前置）；
//   - 正常腿 → 201 + 绑定落库 + 内存播报路由登记 + 判定落库（规则回退面，
//     生产无 ClassifierModel 实现）+ 播报写进会话；
//   - 复用腿 → 200 + 不重复建任务 + 不重启（started=false）。
// 以及两个 400/404 前置：goal 空、侧问题会话、会话不存在。

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestSessionTaskIntakeHTTP(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	mux := http.NewServeMux()
	s.RegisterSessionRoutes(mux)
	h := cors(s.requireAuth(mux))
	pg := m.pg

	companyID, _, err := pg.Companies().UpsertCompany("intake-api-co", "")
	if err != nil {
		t.Fatalf("建公司失败: %v", err)
	}
	countTasks := func() int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE deleted_at IS NULL`).Scan(&n); err != nil {
			t.Fatalf("数任务失败: %v", err)
		}
		return n
	}

	sessID, err := pg.CreateSession(&db.Session{Name: "intake-api", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	path := "/api/sessions/" + strconv.FormatInt(sessID, 10) + "/task-intake"

	// ① 无 token → 401（写接口在 requireAuth 之后）。
	if code, body := tmpDo(t, h, "", http.MethodPost, path, map[string]any{"goal": "x"}); code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401，实际 %d %s", code, body)
	}

	// ② 会话不存在 → 404。
	if code, body := tmpDo(t, h, tok, http.MethodPost, "/api/sessions/99999999/task-intake",
		map[string]any{"goal": "x", "company_ids": []int64{companyID}}); code != http.StatusNotFound {
		t.Fatalf("会话不存在应 404，实际 %d %s", code, body)
	}

	// ③ goal 空 → 400。
	if code, body := tmpDo(t, h, tok, http.MethodPost, path,
		map[string]any{"goal": "   ", "company_ids": []int64{companyID}}); code != http.StatusBadRequest {
		t.Fatalf("goal 空应 400，实际 %d %s", code, body)
	}

	// ④ scope 缺失 → 400 且不建任务（scope 是唯一不可猜的前置）。
	before := countTasks()
	code, body := tmpDo(t, h, tok, http.MethodPost, path, map[string]any{"goal": "黑盒一把"})
	if code != http.StatusBadRequest {
		t.Fatalf("scope 缺失应 400，实际 %d %s", code, body)
	}
	if after := countTasks(); after != before {
		t.Fatalf("scope 门拦住了却建了任务: %d → %d", before, after)
	}

	// ⑤ 侧问题会话 → 400。
	sideID, err := pg.CreateSession(&db.Session{Name: "intake-api-side", Kind: db.SessionKindSideQuestion})
	if err != nil {
		t.Fatalf("建侧问题会话失败: %v", err)
	}
	if code, body := tmpDo(t, h, tok, http.MethodPost,
		"/api/sessions/"+strconv.FormatInt(sideID, 10)+"/task-intake",
		map[string]any{"goal": "x", "company_ids": []int64{companyID}}); code != http.StatusBadRequest {
		t.Fatalf("侧问题会话应 400，实际 %d %s", code, body)
	}

	// ⑥ 正常腿：建任务 + 绑定 + 判定落库（规则回退）+ 播报 + 开工。
	code, body = tmpDo(t, h, tok, http.MethodPost, path, map[string]any{
		"description":       "intake api 正常腿",
		"goal":              "验证会话任务入口",
		"company_ids":       []int64{companyID},
		"features":          map[string]any{"standard_web_api": true},
		"parallel_branches": -3,
	})
	if code != http.StatusCreated {
		t.Fatalf("正常腿应 201，实际 %d %s", code, body)
	}
	var out struct {
		TaskID   int64  `json:"task_id"`
		Reused   bool   `json:"reused"`
		Bound    bool   `json:"bound"`
		Decided  bool   `json:"decided"`
		Fallback bool   `json:"fallback"`
		Started  bool   `json:"started"`
		Warning  string `json:"warning"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("解响应失败: %v（%s）", err, body)
	}
	if out.TaskID == 0 || out.Reused || !out.Bound || !out.Decided || !out.Fallback || !out.Started || out.Warning != "" {
		t.Fatalf("正常腿状态流不符: %+v（want task_id>0 reused=false bound=true decided=true fallback=true started=true）", out)
	}
	if gotID, ok, _ := pg.SessionTaskID(sessID); !ok || gotID != out.TaskID {
		t.Fatalf("绑定未落库: session %d → %d (ok=%v)，want %d", sessID, gotID, ok, out.TaskID)
	}
	// 内存播报路由登记（本模块补的缺口）：任务→会话缓存必须命中本会话。
	if got, ok := s.sessionForTask(out.TaskID); !ok || got != sessID {
		t.Fatalf("内存播报路由未登记: sessionForTask(%d)=%d ok=%v，want %d", out.TaskID, got, ok, sessID)
	}
	var notes int
	if err := pg.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id=$1`, sessID).Scan(&notes); err != nil {
		t.Fatalf("数会话消息失败: %v", err)
	}
	if notes == 0 {
		t.Fatal("会话里没有任务播报")
	}
	// 授权面来源留痕：operator 归一成 manual + [operator] 前缀。
	var scopeSource, scopeReason string
	if err := pg.QueryRow(`SELECT source, reason FROM task_scope WHERE task_id=$1 AND kind='company' LIMIT 1`,
		out.TaskID).Scan(&scopeSource, &scopeReason); err != nil {
		t.Fatalf("读 task_scope 失败: %v", err)
	}
	if scopeSource != "manual" || len(scopeReason) < 11 || scopeReason[:11] != "[operator] " {
		t.Fatalf("授权面来源留痕不符: source=%q reason=%q", scopeSource, scopeReason)
	}

	// ⑦ 复用腿：同一会话再来一次 → 200 + 同一任务 + 不重复建 + 不重启。
	beforeReuse := countTasks()
	code, body = tmpDo(t, h, tok, http.MethodPost, path, map[string]any{
		"goal":        "验证会话任务入口",
		"company_ids": []int64{companyID},
	})
	if code != http.StatusOK {
		t.Fatalf("复用腿应 200，实际 %d %s", code, body)
	}
	var out2 struct {
		TaskID  int64 `json:"task_id"`
		Reused  bool  `json:"reused"`
		Started bool  `json:"started"`
	}
	if err := json.Unmarshal([]byte(body), &out2); err != nil {
		t.Fatalf("解复用响应失败: %v（%s）", err, body)
	}
	if !out2.Reused || out2.TaskID != out.TaskID || out2.Started {
		t.Fatalf("复用腿状态流不符: %+v（want reused=true task_id=%d started=false）", out2, out.TaskID)
	}
	if after := countTasks(); after != beforeReuse {
		t.Fatalf("复用腿重复建了任务: %d → %d", beforeReuse, after)
	}
}
