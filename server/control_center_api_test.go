package server

// 控制中心只读聚合 API 测试（D-10-W1，0.15.153）。
// 覆盖卡面要求：summary 各分区有值 / 单分区降级 null+errors / 未登录 401 / DAG 分页。
// 夹具复用 exceptionCenterFixture（共享派生库 + 每用例自建任务按 ExpID 隔离）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// ccInsertPlanNode 为测试任务插入一条 exploration_nodes 意图 + 对应 plan_nodes 镜像行。
func ccInsertPlanNode(t *testing.T, f *exceptionCenterFixture, title, status string) int64 {
	t.Helper()
	var nodeID int64
	if err := f.pg.QueryRow(
		`INSERT INTO exploration_nodes (exploration_id, kind, payload, state)
		 VALUES ($1, $2, jsonb_build_object('title', $3::text), 'open') RETURNING id`,
		f.task.ExpID, db.KindIntent, title,
	).Scan(&nodeID); err != nil {
		t.Fatalf("插入 exploration_nodes: %v", err)
	}
	var planID int64
	if err := f.pg.QueryRow(
		`INSERT INTO plan_nodes (exploration_id, node_id, kind, status, priority)
		 VALUES ($1, $2, 'step', $3, 1) RETURNING id`,
		f.task.ExpID, nodeID, status,
	).Scan(&planID); err != nil {
		t.Fatalf("插入 plan_nodes: %v", err)
	}
	return planID
}

// ── ① summary 各分区有值 ──────────────────────────────────────────────────────

func TestControlCenterSummaryAllSections(t *testing.T) {
	f := newExceptionCenterFixture(t, "控制中心汇总", "验证五分区聚合")

	// 1. Supervisor：落库版默认处于 PREPARING，直接验证读面。
	_ = f.server.m.Supervisor()

	// 2. Plan DAG：四态各插几条。
	ccInsertPlanNode(t, f, "n1", db.PlanNodePending)
	ccInsertPlanNode(t, f, "n2", db.PlanNodeInProgress)
	ccInsertPlanNode(t, f, "n3", db.PlanNodeCompleted)
	ccInsertPlanNode(t, f, "n4", db.PlanNodeCompleted)
	ccInsertPlanNode(t, f, "n5", db.PlanNodeFailed)

	// 3. Worker 池：注册能力 + 一条带租约的 running 意图。
	if err := f.pg.RegisterWorkerCapabilities(f.task.ExpID, "work#1", []string{"recon", "exploit"}); err != nil {
		t.Fatalf("RegisterWorkerCapabilities: %v", err)
	}
	var runningID int64
	if err := f.pg.QueryRow(
		`INSERT INTO exploration_nodes (exploration_id, kind, payload, state, claimed_by, lease_expires_at)
		 VALUES ($1, $2, '{"title":"active intent"}', 'running', 'work#1', now() + interval '120 seconds')
		 RETURNING id`,
		f.task.ExpID, db.KindIntent,
	).Scan(&runningID); err != nil {
		t.Fatalf("插入 running 意图: %v", err)
	}

	// 4. 预算：设置阈值（llm_usage 为 0 也应返回 approx=true）。
	if err := f.pg.SetSetting(TaskBudgetTokensSettingKey, "50000"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	t.Cleanup(func() { _ = f.pg.SetSetting(TaskBudgetTokensSettingKey, "0") })

	// 5. 异常：1 条 open + 1 条 pending_review。
	if _, err := f.pg.RaiseException(f.task.ExpID, db.ExceptionEnvFailure, json.RawMessage(`{"probe":"pg"}`), "system"); err != nil {
		t.Fatalf("RaiseException open: %v", err)
	}
	if _, err := f.pg.RaiseException(f.task.ExpID, db.ExceptionCannotJudgeSafely, json.RawMessage(`{"proposal":"x"}`), db.RaiseByLLMProposal); err != nil {
		t.Fatalf("RaiseException pending_review: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/control-center/summary?task="+f.task.ID, nil)
	rec := httptest.NewRecorder()
	f.server.controlCenterSummary(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d: %s", rec.Code, rec.Body.String())
	}

	var resp ccSummaryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if len(resp.Errors) != 0 {
		t.Fatalf("正常路径不应有分区错误: %v", resp.Errors)
	}
	if resp.Supervisor == nil || resp.Supervisor.State != SupPreparing {
		t.Fatalf("Supervisor 分区异常: %+v", resp.Supervisor)
	}
	if resp.DAG == nil || resp.DAG.Pending != 1 || resp.DAG.InProgress != 1 ||
		resp.DAG.Completed != 2 || resp.DAG.Failed != 1 || resp.DAG.Total != 5 {
		t.Fatalf("DAG 计数异常: %+v", resp.DAG)
	}
	if resp.WorkerPool == nil || resp.WorkerPool.ActiveCount != 1 || resp.WorkerPool.RunningCount != 1 {
		t.Fatalf("WorkerPool 异常: %+v", resp.WorkerPool)
	}
	w0 := resp.WorkerPool.Workers[0]
	if w0.WorkerName != "work#1" || len(w0.Capabilities) != 2 ||
		w0.RunningIntentID == nil || *w0.RunningIntentID != runningID ||
		w0.LeaseRemainingSec == nil || *w0.LeaseRemainingSec <= 0 {
		t.Fatalf("Worker 条目异常: %+v", w0)
	}
	if resp.Budget == nil || resp.Budget.TokenLimit != 50000 || !resp.Budget.Approx {
		t.Fatalf("Budget 分区异常: %+v", resp.Budget)
	}
	if resp.Exceptions == nil || resp.Exceptions.OpenCount != 1 || resp.Exceptions.PendingReviewCount != 1 {
		t.Fatalf("Exceptions 分区异常: %+v", resp.Exceptions)
	}
}

// ── ② 单分区降级（null + errors，其余分区正常，整体 200）────────────────────

func TestControlCenterSummaryPartialDegrade(t *testing.T) {
	f := newExceptionCenterFixture(t, "控制中心降级", "单分区故障不影响其余分区")

	ds := f.server.defaultCCDataSource()
	ds.readDAGCounts = func(_ context.Context, _ *Task) (*ccDAGCountsDTO, error) {
		return nil, errors.New("plan_nodes unavailable")
	}

	resp := f.server.buildControlCenterSummary(context.Background(), f.task, ds)
	if resp.DAG != nil {
		t.Fatalf("故障分区应为 nil，实际 %+v", resp.DAG)
	}
	if resp.Errors["dag"] == "" {
		t.Fatalf("故障分区应在 errors 留痕: %+v", resp.Errors)
	}
	if resp.Supervisor == nil || resp.WorkerPool == nil || resp.Budget == nil || resp.Exceptions == nil {
		t.Fatalf("其余四个分区应正常返回: sup=%v wp=%v budget=%v ex=%v",
			resp.Supervisor != nil, resp.WorkerPool != nil, resp.Budget != nil, resp.Exceptions != nil)
	}

	// 参数校验：缺 task → 400；未知 task → 404。
	rec400 := httptest.NewRecorder()
	f.server.controlCenterSummary(rec400, httptest.NewRequest(http.MethodGet, "/api/control-center/summary", nil))
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("缺 task 应 400，实际 %d", rec400.Code)
	}
	rec404 := httptest.NewRecorder()
	f.server.controlCenterSummary(rec404, httptest.NewRequest(http.MethodGet, "/api/control-center/summary?task=99999999", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("不存在 task 应 404，实际 %d", rec404.Code)
	}
}

// ── ③ 未登录 401（走 Server.Handler() 完整 requireAuth 链）────────────────────

func TestControlCenterUnauthorized(t *testing.T) {
	f := newExceptionCenterFixture(t, "控制中心鉴权", "未登录必须 401")
	h := f.server.Handler()

	// 初始化管理员密码以启用 JWT 鉴权。
	initBody := bytes.NewBufferString(`{"password":"StrongTestPassword!123"}`)
	initRec := httptest.NewRecorder()
	h.ServeHTTP(initRec, httptest.NewRequest(http.MethodPost, "/api/auth/init", initBody))
	if initRec.Code != http.StatusOK && initRec.Code != http.StatusConflict {
		t.Fatalf("auth/init 失败: %d %s", initRec.Code, initRec.Body.String())
	}

	for _, path := range []string{
		"/api/control-center/summary?task=" + f.task.ID,
		"/api/control-center/tasks/" + f.task.ID + "/dag",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("未登录访问 %s 应返回 401，实际 %d", path, rec.Code)
		}
	}
}

// ── ④ DAG 游标分页（ListByKindPage 语义：before + limit + has_more）───────────

func TestControlCenterDAGPagination(t *testing.T) {
	f := newExceptionCenterFixture(t, "控制中心DAG分页", "验证游标分页与状态过滤")

	ids := make([]int64, 0, 5)
	statuses := []string{
		db.PlanNodePending,
		db.PlanNodeInProgress,
		db.PlanNodeCompleted,
		db.PlanNodeCompleted,
		db.PlanNodeFailed,
	}
	for i, st := range statuses {
		ids = append(ids, ccInsertPlanNode(t, f, fmt.Sprintf("step-%d", i+1), st))
	}

	fetch := func(query string) ccDAGPageResponse {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/control-center/tasks/"+f.task.ID+"/dag"+query, nil)
		req.SetPathValue("id", f.task.ID)
		rec := httptest.NewRecorder()
		f.server.controlCenterTaskDAG(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET dag%s 期望 200，实际 %d: %s", query, rec.Code, rec.Body.String())
		}
		var page ccDAGPageResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("解析分页响应: %v", err)
		}
		return page
	}

	// 逐页翻完 5 条（每页 2 条：2 + 2 + 1），按 id 降序且无重复。
	var got []int64
	before := int64(0)
	for pageNo := 0; pageNo < 5; pageNo++ {
		q := "?limit=2"
		if before > 0 {
			q += "&before=" + strconv.FormatInt(before, 10)
		}
		p := fetch(q)
		if p.Total != 5 {
			t.Fatalf("total 应为 5，实际 %d", p.Total)
		}
		for _, it := range p.Items {
			got = append(got, it.ID)
		}
		if !p.HasMore {
			break
		}
		before = p.NextBefore
	}
	if len(got) != 5 {
		t.Fatalf("应翻出全部 5 条，实际 %d: %v", len(got), got)
	}
	for i := 0; i < 5; i++ {
		want := ids[4-i]
		if got[i] != want {
			t.Fatalf("第 %d 条应为 %d（降序），实际 %d（全序 %v）", i, want, got[i], got)
		}
	}

	// 状态过滤：completed 应仅 2 条。
	filtered := fetch("?status=completed&limit=10")
	if filtered.Total != 2 || len(filtered.Items) != 2 || filtered.HasMore {
		t.Fatalf("status=completed 过滤异常: %+v", filtered)
	}

	// 非法参数 → 400。
	for _, bad := range []string{"?status=bogus", "?limit=0", "?before=-1"} {
		req := httptest.NewRequest(http.MethodGet, "/api/control-center/tasks/"+f.task.ID+"/dag"+bad, nil)
		req.SetPathValue("id", f.task.ID)
		rec := httptest.NewRecorder()
		f.server.controlCenterTaskDAG(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法查询 %s 应 400，实际 %d", bad, rec.Code)
		}
	}
}

// ── ⑤ D-12-W3：异常列表 + 分层动作 + 处置审计回执 + 重复响应 409 ─────────────

func TestExceptionAPIListAndResolve(t *testing.T) {
	f := newExceptionCenterFixture(t, "异常API", "列表与处置回执")

	eid, err := f.pg.RaiseException(f.task.ExpID, db.ExceptionEnvFailure, json.RawMessage(`{"probe":"pg"}`), "system")
	if err != nil {
		t.Fatalf("RaiseException: %v", err)
	}

	// 1. GET /api/control-center/tasks/{id}/exceptions 返回 open 列表及分层动作。
	listReq := httptest.NewRequest(http.MethodGet, "/api/control-center/tasks/"+f.task.ID+"/exceptions", nil)
	listReq.SetPathValue("id", f.task.ID)
	listRec := httptest.NewRecorder()
	f.server.controlCenterTaskExceptions(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET exceptions 期望 200，实际 %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp ccExceptionListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("解析列表响应: %v", err)
	}
	if listResp.Total != 1 || len(listResp.Items) != 1 || listResp.Items[0].ID != eid {
		t.Fatalf("异常列表内容异常: %+v", listResp)
	}
	hasTier3 := false
	for _, a := range listResp.Items[0].Actions {
		if a.Tier >= 3 && !a.AutoAllowed {
			hasTier3 = true
		}
	}
	if !hasTier3 {
		t.Fatalf("env_failure 应包含 Tier 3 人工动作: %+v", listResp.Items[0].Actions)
	}

	// 2. POST resolve：合法动作 → 200 + 审计回执 + DB 落审计。
	resolve := func(action string) *httptest.ResponseRecorder {
		body := bytes.NewBufferString(fmt.Sprintf(`{"action":%q,"note":"ops"}`, action))
		req := httptest.NewRequest(http.MethodPost,
			fmt.Sprintf("/api/control-center/tasks/%s/exceptions/%d/resolve", f.task.ID, eid), body)
		req.SetPathValue("id", f.task.ID)
		req.SetPathValue("eid", strconv.FormatInt(eid, 10))
		rec := httptest.NewRecorder()
		f.server.controlCenterResolveException(rec, req)
		return rec
	}

	// 非法动作 → 400。
	if rec := resolve("not_a_real_action"); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法动作应 400，实际 %d", rec.Code)
	}

	rec1 := resolve("pause_task")
	if rec1.Code != http.StatusOK {
		t.Fatalf("首次处置期望 200，实际 %d: %s", rec1.Code, rec1.Body.String())
	}
	var receipt ccExceptionResolveReceipt
	if err := json.Unmarshal(rec1.Body.Bytes(), &receipt); err != nil {
		t.Fatalf("解析处置回执: %v", err)
	}
	if !receipt.OK || !receipt.AuditRecorded || receipt.ExceptionID != eid {
		t.Fatalf("处置回执异常: %+v", receipt)
	}

	// 3. 重复处置 → 409 Conflict（原子先响应锁）。
	rec2 := resolve("switch_target")
	if rec2.Code != http.StatusConflict {
		t.Fatalf("重复处置应 409，实际 %d: %s", rec2.Code, rec2.Body.String())
	}
}
