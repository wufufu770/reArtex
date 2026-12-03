package server

// 控制中心写操作 API 测试（D-10-W3，0.15.156）。
// 覆盖卡面要求：profile/pause/resume/abort 四操作各 200 + 审计一条；
// abort 不同步 Supervisor ABORTED（决策 #3-B）；重复响应「已被处理」409；未登录 401。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func ccAuditCountByTask(t *testing.T, f *exceptionCenterFixture, action string) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM audit_events WHERE action=$1 AND payload::jsonb->>'task_id'=$2`,
		action, f.task.ID,
	).Scan(&n); err != nil {
		t.Fatalf("查询审计 %s 失败: %v", action, err)
	}
	return n
}

// ── ① 四写操作各 200 + 审计一条 + abort 不同步 Supervisor ABORTED ─────────────

func TestControlCenterWriteActionsAndAudit(t *testing.T) {
	f := newExceptionCenterFixture(t, "控制中心写操作", "四写操作与审计验证")

	// 1. profile 改档（L1 → L2，期望乐观锁 version=0）。
	profReq := httptest.NewRequest(http.MethodPost,
		"/api/control-center/tasks/"+f.task.ID+"/profile",
		bytes.NewBufferString(`{"level":"L2","version":0,"reason":"ops-test"}`),
	)
	profReq.SetPathValue("id", f.task.ID)
	profRec := httptest.NewRecorder()
	f.server.controlCenterTaskProfile(profRec, profReq)
	if profRec.Code != http.StatusOK {
		t.Fatalf("POST profile 期望 200，实际 %d: %s", profRec.Code, profRec.Body.String())
	}

	// 2. pause → 200 + control_center.task_paused 审计 1 条。
	pauseReq := httptest.NewRequest(http.MethodPost, "/api/control-center/tasks/"+f.task.ID+"/pause", nil)
	pauseReq.SetPathValue("id", f.task.ID)
	pauseRec := httptest.NewRecorder()
	f.server.controlCenterTaskPause(pauseRec, pauseReq)
	if pauseRec.Code != http.StatusOK {
		t.Fatalf("POST pause 期望 200，实际 %d: %s", pauseRec.Code, pauseRec.Body.String())
	}
	if n := ccAuditCountByTask(t, f, "control_center.task_paused"); n != 1 {
		t.Fatalf("pause 应落审计 1 条，实际 %d", n)
	}

	// 3. resume → 200 + control_center.task_resumed 审计 1 条。
	resumeReq := httptest.NewRequest(http.MethodPost, "/api/control-center/tasks/"+f.task.ID+"/resume", nil)
	resumeReq.SetPathValue("id", f.task.ID)
	resumeRec := httptest.NewRecorder()
	f.server.controlCenterTaskResume(resumeRec, resumeReq)
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("POST resume 期望 200，实际 %d: %s", resumeRec.Code, resumeRec.Body.String())
	}
	if n := ccAuditCountByTask(t, f, "control_center.task_resumed"); n != 1 {
		t.Fatalf("resume 应落审计 1 条，实际 %d", n)
	}

	// 4. abort → 200 + control_center.task_aborted 审计 1 条 + Supervisor 不变 ABORTED（决策 #3-B）。
	abortReq := httptest.NewRequest(http.MethodPost, "/api/control-center/tasks/"+f.task.ID+"/abort", nil)
	abortReq.SetPathValue("id", f.task.ID)
	abortRec := httptest.NewRecorder()
	f.server.controlCenterTaskAbort(abortRec, abortReq)
	if abortRec.Code != http.StatusOK {
		t.Fatalf("POST abort 期望 200，实际 %d: %s", abortRec.Code, abortRec.Body.String())
	}
	if n := ccAuditCountByTask(t, f, "control_center.task_aborted"); n != 1 {
		t.Fatalf("abort 应落审计 1 条，实际 %d", n)
	}
	supState, err := f.server.m.Supervisor().Current(context.Background(), f.task.ID)
	if err != nil {
		t.Fatalf("Supervisor.Current: %v", err)
	}
	if supState == SupAborted {
		t.Fatal("人工 abort 不得同步 Supervisor ABORTED（决策 #3-B）")
	}
}

// ── ② 重复响应返回「已被处理」409 ─────────────────────────────────────────────

func TestControlCenterWriteDuplicateResolveConflict(t *testing.T) {
	f := newExceptionCenterFixture(t, "重复响应锁", "多端响应仅首次生效")
	eid, err := f.pg.RaiseException(f.task.ExpID, db.ExceptionCannotJudgeSafely,
		json.RawMessage(fmt.Sprintf(`{"task_id":%q,"tool_key":"Bash"}`, f.task.ID)), "system")
	if err != nil {
		t.Fatalf("RaiseException: %v", err)
	}

	call := func(action string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost,
			fmt.Sprintf("/api/control-center/tasks/%s/exceptions/%d/resolve", f.task.ID, eid),
			bytes.NewBufferString(fmt.Sprintf(`{"action":%q}`, action)),
		)
		req.SetPathValue("id", f.task.ID)
		req.SetPathValue("eid", strconv.FormatInt(eid, 10))
		rec := httptest.NewRecorder()
		f.server.controlCenterResolveException(rec, req)
		return rec
	}

	if rec1 := call("reject_action"); rec1.Code != http.StatusOK {
		t.Fatalf("首次响应应 200，实际 %d: %s", rec1.Code, rec1.Body.String())
	}
	rec2 := call("one_time_grant")
	if rec2.Code != http.StatusConflict || !strings.Contains(rec2.Body.String(), "已被处理") {
		t.Fatalf("重复响应应 409 且提示「已被处理」，实际 %d: %s", rec2.Code, rec2.Body.String())
	}
}

// ── ③ 未登录 401（走 Server.Handler() 完整 requireAuth 链）────────────────────

func TestControlCenterWriteUnauthorized(t *testing.T) {
	f := newExceptionCenterFixture(t, "写接口鉴权", "未登录必须 401")
	h := f.server.Handler()

	initRec := httptest.NewRecorder()
	h.ServeHTTP(initRec, httptest.NewRequest(http.MethodPost, "/api/auth/init",
		bytes.NewBufferString(`{"password":"StrongTestPassword!123"}`)))
	if initRec.Code != http.StatusOK && initRec.Code != http.StatusConflict && initRec.Code != http.StatusForbidden {
		t.Fatalf("auth/init 失败: %d %s", initRec.Code, initRec.Body.String())
	}

	paths := []string{
		"/api/control-center/tasks/" + f.task.ID + "/profile",
		"/api/control-center/tasks/" + f.task.ID + "/pause",
		"/api/control-center/tasks/" + f.task.ID + "/resume",
		"/api/control-center/tasks/" + f.task.ID + "/abort",
		"/api/control-center/tasks/" + f.task.ID + "/exceptions/1/resolve",
	}
	for _, p := range paths {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, bytes.NewBufferString(`{}`)))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("未登录 POST %s 应返回 401，实际 %d", p, rec.Code)
		}
	}
}
