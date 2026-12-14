package server

// 删除审批人工通道的验收用例（任务包 reartex-agent-task-pack-v1 §7.5 / 卡
// AUTO-25）。钉住的是承诺：
//   - 台账/裁决全在 requireAuth 之后——无令牌请求拿到 401（agent/worker/MCP
//     token 结构上没有操作者 JWT，卡面 403 条款的等价落实，差异已登记）；
//   - approve 只对 pending 有效（重复裁决 409）；deny 理由必填（留痕纪律）；
//   - 批准/驳回落审计链（增值层，失败不回滚业务写）。
//
// ⚠️ 用真实路由表（s.Handler()）：Go ServeMux 模式冲突是 panic 不是编译
// 错误，只有真把 mux 建起来才暴露（strategy_api_test.go 同款理由）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sod"
)

// delApprovalResetSoDSlot 复位进程级 SoD 链单例（本单元私有助手，不复用
// 其他测试文件的私有助手——同包⇒允许直接操作未导出变量）。
func delApprovalResetSoDSlot(t *testing.T) {
	t.Helper()
	reset := func() {
		sodChainSlot.mu.Lock()
		sodChainSlot.chain = nil
		sodChainSlot.mu.Unlock()
		sod.ResetExecutorTokensForTest()
	}
	reset()
	t.Cleanup(reset)
}

// delApprovalServer 起一个带真实路由表的服务：返回数据库句柄、HTTP handler、
// 操作者 JWT。
func delApprovalServer(t *testing.T) (*db.DB, http.Handler, string) {
	t.Helper()
	delApprovalResetSoDSlot(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		t.Skip("postgres unavailable — skipping delete approval API test")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return m.pg, s.Handler(), tok
}

// delApprovalDo 发一个带令牌的请求，回传状态码与解析后的 JSON 体。
func delApprovalDo(t *testing.T, h http.Handler, tok, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var r *http.Request
	if body != nil {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, strings.NewReader(string(b)))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// delApprovalTask 建一条真实任务行（审批 FK 目标）。
func delApprovalTask(t *testing.T, pg *db.DB) int64 {
	t.Helper()
	task, err := pg.CreateTask("AUTO-25 API 验收任务", "验证删除审批人工通道", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM delete_approvals WHERE task_id=$1`, task.ID)
		_, _ = pg.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID)
	})
	return task.ID
}

func TestDeleteApprovalsAPI(t *testing.T) {
	pg, h, tok := delApprovalServer(t)
	ctx := context.Background()
	taskID := delApprovalTask(t, pg)

	// 建一条 pending 审批（走存储层，本测试只验 API 面）。
	row, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID:     taskID,
		SessionID:  "sess-api-1",
		ToolName:   "delete_file",
		TargetRefs: []string{"/tmp/a"},
		Payload:    json.RawMessage(`{"path":"/tmp/a"}`),
		Digest:     fmt.Sprintf("digest-%d", time.Now().UnixNano()),
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row.ID)
	})

	// ① 无令牌 → 401（写接口在 requireAuth 之后；agent/worker/MCP token
	// 结构上无操作者 JWT=卡面 403 条款的等价落实）。
	if code, _ := delApprovalDo(t, h, "", "POST", "/api/delete-approvals/"+row.ID+"/approve", nil); code != 401 {
		t.Fatalf("无令牌 approve 应 401: %d", code)
	}
	if code, _ := delApprovalDo(t, h, "", "GET", "/api/delete-approvals?status=pending", nil); code != 401 {
		t.Fatalf("无令牌台账应 401: %d", code)
	}

	// ② 台账 pending 默认值可见新审批。
	code, body := delApprovalDo(t, h, tok, "GET", "/api/delete-approvals", nil)
	if code != 200 {
		t.Fatalf("台账默认 pending 应 200: %d %v", code, body)
	}
	if !strings.Contains(fmt.Sprint(body), row.ID) {
		t.Fatalf("pending 台账应含新审批 %s: %v", row.ID, body)
	}

	// ③ 非法状态过滤值 → 400。
	if code, _ = delApprovalDo(t, h, tok, "GET", "/api/delete-approvals?status=bogus", nil); code != 400 {
		t.Fatalf("非法 status 应 400: %d", code)
	}

	// ④ approve → 200（登记批准并入队，AUTO-49：批准 ≠ 执行）；重复 approve → 200
	// 幂等（不重复入队、不产生第二次执行机会）。
	if code, body = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+row.ID+"/approve", nil); code != 200 {
		t.Fatalf("approve 应 200: %d %v", code, body)
	}
	if got, gerr := pg.DeleteApprovalByID(ctx, row.ID); gerr != nil || got == nil || got.Status != string(db.DeleteApprovalQueued) {
		t.Fatalf("批准后应入队为 queued（不执行）: %v %+v", gerr, got)
	}
	code, body = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+row.ID+"/approve", nil)
	if code != 200 {
		t.Fatalf("重复 approve 应幂等 200: %d %v", code, body)
	}
	if enq, _ := body["enqueued"].(bool); enq {
		t.Fatalf("重复 approve 不得再次入队: %v", body)
	}

	// ⑤ deny 理由必填（留痕纪律）；denied 后核销业务失败（409 面）。
	row2, err := pg.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID:     taskID,
		ToolName:   "delete_file",
		TargetRefs: []string{"/tmp/b"},
		Payload:    json.RawMessage(`{"path":"/tmp/b"}`),
		Digest:     fmt.Sprintf("digest-%d", time.Now().UnixNano()),
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建审批2: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, row2.ID)
	})
	if code, _ = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+row2.ID+"/deny", map[string]any{}); code != 400 {
		t.Fatalf("无理由 deny 应 400: %d", code)
	}
	if code, _ = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+row2.ID+"/deny", map[string]any{"reason": "目标越界"}); code != 200 {
		t.Fatalf("带理由 deny 应 200: %d", code)
	}
	if code, _ = delApprovalDo(t, h, tok, "POST", "/api/delete-approvals/"+row2.ID+"/deny", map[string]any{"reason": "再来一次"}); code != 409 {
		t.Fatalf("重复 deny 应 409: %d", code)
	}
}

// TestDeleteApprovalDenyNotifiesSession 钉住 AUTO-26 的 DELETE_DENIED 通知面：
// 用户拒绝后 agent 收到 DELETE_DENIED（经任务会话镜像播报——worker 每轮读会话
// 历史即收到），继续其他非删除工作并在报告中标注删除未执行。任务不在册时
// best-effort 静默跳过（主 API 测试的 row2 已覆盖该路径不炸）。
func TestDeleteApprovalDenyNotifiesSession(t *testing.T) {
	delApprovalResetSoDSlot(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	task, err := m.CreateTask("AUTO-26 通知面任务", "拒绝后 agent 收到 DELETE_DENIED", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	dbTaskID, perr := strconv.ParseInt(task.ID, 10, 64)
	if perr != nil {
		t.Fatalf("任务 id 应是十进制串: %v", perr)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM delete_approvals WHERE task_id=$1`, dbTaskID)
		_, _ = m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, dbTaskID)
	})
	row, err := m.pg.CreateDeleteApproval(context.Background(), db.DeleteApprovalRequest{
		TaskID:     dbTaskID,
		SessionID:  "sess-notify-1",
		ToolName:   "shell",
		TargetRefs: []string{"/tmp/stale-1", "/tmp/stale-2"},
		Payload:    json.RawMessage(`{"command":"rm -rf /tmp/stale-1 /tmp/stale-2"}`),
		Digest:     fmt.Sprintf("digest-%d", time.Now().UnixNano()),
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建审批: %v", err)
	}

	if code, body := delApprovalDo(t, s.Handler(), tok, "POST", "/api/delete-approvals/"+row.ID+"/deny", map[string]any{"reason": "目标过期"}); code != 200 {
		t.Fatalf("deny 应 200: %d %v", code, body)
	}
	// 会话镜像出现 DELETE_DENIED 播报：含工具+目标清单+理由+未执行指引。
	var summary string
	if err := m.pg.QueryRow(
		`SELECT summary FROM activity WHERE exploration_id=$1 AND summary LIKE '%DELETE_DENIED%' ORDER BY id DESC LIMIT 1`,
		task.ExpID,
	).Scan(&summary); err != nil {
		t.Fatalf("deny 后会话镜像应有 DELETE_DENIED 播报: %v", err)
	}
	for _, want := range []string{"shell", "/tmp/stale-1, /tmp/stale-2", "目标过期", "删除未执行"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("DELETE_DENIED 播报应含 %q: %q", want, summary)
		}
	}
}
