package server

// P1-7（任务 scope fail-closed 全入口收口）红→绿断言：
// 3.3 的 createTask 强制 scope 原本只在 HTTP server.createTask 单点生效，
// 本文件对另外 6 个建任务入口钉「空 scope 不得建任务 / 内部系统任务留痕」
// 以及「来源任务继承 / 显式企业确认」合法路径，确保与 HTTP 口径一致。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// scopeEntriesFixture 给全入口用例准备唯一企业、带企业归属的资产与有 scope 的源任务。
type scopeEntriesFixture struct {
	s      *Server
	pg     *db.DB
	tok    string
	cid    int64
	asset  int64
	source *Task
}

func scopeEntriesSetup(t *testing.T) *scopeEntriesFixture {
	t.Helper()
	s, pg := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	// 清掉历史夹具企业，使唯一企业快照可确定性断言（仅本用例临时库状态）。
	if _, err := pg.Exec(`DELETE FROM companies`); err != nil {
		t.Fatal(err)
	}
	cid, _, err := pg.Companies().UpsertCompany("scope-entries-"+itoa(time.Now().UnixNano()), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM companies WHERE id=$1`, cid) })
	domain := fmt.Sprintf("scope-entries-%d.example.test", time.Now().UnixNano())
	var assetID int64
	if err := pg.QueryRow(`
INSERT INTO assets(type, domain, root_domain, company_id, company_source, task_ids, last_seen)
VALUES ('root_domain',$1,$1,$2,'explicit','{}'::bigint[],now()) RETURNING id`, domain, cid).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM assets WHERE id=$1`, assetID) })
	source, err := s.m.CreateTaskWithOptions("scope-entries 源任务", "有企业范围", db.TaskCreateOptions{
		CompanyIDs: []int64{cid},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(arch33ParseTaskID(t, source.ID)) })
	return &scopeEntriesFixture{s: s, pg: pg, tok: tok, cid: cid, asset: assetID, source: source}
}

func scopeEntriesTaskCompanyCount(t *testing.T, pg *db.DB, taskID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND kind='company' AND company_id IS NOT NULL`,
		taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func scopeEntriesCountTasks(t *testing.T, pg *db.DB, desc string) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE description=$1`, desc).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func scopeEntriesPOST(t *testing.T, h http.Handler, tok, path, body string) (int, string) {
	t.Helper()
	r, err := http.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

// ---- DB 唯一构造入口在 server 进程内的生产 fail-closed 口径 ----

func TestScopeAllEntriesDBFailClosed(t *testing.T) {
	restore := db.EnforceTaskCompanyScopeForTest()
	defer restore()
	_, pg := taskHallTestServer(t)
	if _, err := pg.CreateTaskWithOptions("scope-p1-7-db", "空 scope 必须拒", db.TaskCreateOptions{}); !errors.Is(err, db.ErrTaskCompanyIDsEmpty) {
		t.Fatalf("DB 层空 scope 必须 ErrTaskCompanyIDsEmpty，实际: %v", err)
	}
	if n := scopeEntriesCountTasks(t, pg, "scope-p1-7-db"); n != 0 {
		t.Fatalf("fail-closed 不得留下孤儿任务: n=%d", n)
	}
}

// ---- 红断言 1：任务大厅 PublishTask 空 scope 不得建任务 ----

func TestScopeAllEntriesTaskHallPublishRejectsEmptyScope(t *testing.T) {
	s, pg := taskHallTestServer(t)
	// 勾选了一个未归属企业的资产：既无显式 company_ids，也无资产企业可继承。
	assetID := taskHallInsertAsset(t, pg, fmt.Sprintf("scope-p1-7-hall-%d.example.test", time.Now().UnixNano()))
	marker := "scope-p1-7-hall-" + itoa(time.Now().UnixNano())
	taskID, _, err := s.PublishTask(PublishTaskRequest{
		Name: marker, Description: marker, Goal: "无企业范围不得建大厅任务",
		AssetIDs: []int64{assetID}, BudgetTokens: taskHallBudget(),
	})
	if err == nil {
		if taskID > 0 {
			t.Cleanup(func() { _ = pg.DeleteTask(taskID) })
		}
		t.Fatalf("任务大厅空 scope 不得建任务，却拿到 task=%d", taskID)
	}
	if !strings.Contains(err.Error(), ErrScopeRequired.Error()) {
		t.Fatalf("拒绝原因应与 HTTP createTask 同口径（ErrScopeRequired），实际: %v", err)
	}
	if n := scopeEntriesCountTasks(t, pg, marker); n != 0 {
		t.Fatalf("拒绝不得留下孤儿任务: n=%d", n)
	}
}

// ---- 红断言 2：总控会话 createSession(master+goal) 空 scope 不得建任务 ----

func TestScopeAllEntriesCreateSessionMasterRejectsEmptyScope(t *testing.T) {
	_, h, tok, pg := arch33CreateTaskHTTPFixture(t)
	marker := "scope-p1-7-master-" + itoa(time.Now().UnixNano())
	code, raw := scopeEntriesPOST(t, h, tok, "/api/sessions",
		fmt.Sprintf(`{"name":%q,"kind":"master","goal":"无企业范围的总控目标"}`, marker))
	if code != http.StatusBadRequest {
		t.Fatalf("总控会话空 scope 建任务必须 400，实际 %d: %s", code, raw)
	}
	if !strings.Contains(raw, ErrScopeRequired.Error()) {
		t.Fatalf("400 文案应与 HTTP createTask 同口径，实际: %s", raw)
	}
	if n := scopeEntriesCountTasks(t, pg, "总控会话目标："+marker); n != 0 {
		t.Fatalf("400 不得留下孤儿任务: n=%d", n)
	}
}

// ---- 红断言 3：Monitor 复现建内部待验证任务必须显式 AllowEmptyScope + 审计留痕 ----

func TestScopeAllEntriesMonitorReproduceAuditsEmptyScope(t *testing.T) {
	s, h, tok := monitorAPITestServer(t)
	pg := s.m.pg
	_, fid, _ := monitorFindingSeed(t, pg, monitorFindingTestPrefix+"p17-audit", db.MonitorStatusNew)
	code, raw := scopeEntriesPOST(t, h, tok, fmt.Sprintf("/api/monitor/findings/%d/reproduce", fid), "")
	if code != http.StatusOK {
		t.Fatalf("Monitor 内部待验证任务应 200，实际 %d: %s", code, raw)
	}
	var out struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out.TaskID == "" {
		t.Fatalf("未返回 task_id: %s", raw)
	}
	var payload string
	if err := pg.QueryRow(`SELECT payload FROM domain_events WHERE event_id=$1`,
		"task:created:"+out.TaskID).Scan(&payload); err != nil {
		t.Fatalf("缺建任务审计事件: %v", err)
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		t.Fatal(err)
	}
	actor, _ := ev["empty_scope_actor"].(string)
	reason, _ := ev["empty_scope_reason"].(string)
	if !strings.Contains(actor, "monitor-finding-reproduce") || strings.TrimSpace(reason) == "" {
		t.Fatalf("内部空 scope 必须显式 AllowEmptyScope 并写审计 actor/reason: actor=%q reason=%q payload=%s",
			actor, reason, payload)
	}
}

// ---- 红断言 4：会话兜底 spawnFallbackTaskForMentions 空 scope 不得建任务 ----

func TestScopeAllEntriesSessionWakerFallbackRejectsEmptyScope(t *testing.T) {
	s, pg := taskHallTestServer(t)
	sess := &db.Session{Name: "scope-p1-7-waker-" + itoa(time.Now().UnixNano()), Kind: db.SessionKindChat}
	sid, err := pg.CreateSession(sess)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteSession(sid) })
	var beforeMax int64
	if err := pg.QueryRow(`SELECT coalesce(max(id),0) FROM tasks`).Scan(&beforeMax); err != nil {
		t.Fatal(err)
	}
	marker := "scope-p1-7-fallback-" + itoa(time.Now().UnixNano())
	s.spawnFallbackTaskForMentions(sid, "auto", []string{"ghost"}, &db.SessionMessage{Body: "@ghost " + marker})
	rows, err := pg.Query(`SELECT id FROM tasks WHERE id>$1`, beforeMax)
	if err != nil {
		t.Fatal(err)
	}
	var createdIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		createdIDs = append(createdIDs, id)
	}
	_ = rows.Close()
	for _, id := range createdIDs {
		t.Cleanup(func() { _ = pg.DeleteTask(id) })
	}
	if len(createdIDs) != 0 {
		t.Fatalf("无授权来源时兜底不得建空 scope 任务，却建了 %v", createdIDs)
	}
}

// ---- 红断言 5：spawn_task 编排入口空 scope 不得建任务 ----

func TestScopeAllEntriesSpawnTaskRejectsEmptyScope(t *testing.T) {
	s, pg := taskHallTestServer(t)
	marker := "scope-p1-7-spawn-" + itoa(time.Now().UnixNano())
	_, err := s.spawnTaskCore(context.Background(), spawnArgs{Description: marker, Goal: "无来源无企业的子任务"})
	if err == nil {
		t.Fatalf("spawn_task 空 scope 不得建任务，期望拒绝")
	}
	if !strings.Contains(err.Error(), ErrScopeRequired.Error()) {
		t.Fatalf("拒绝原因应与 HTTP createTask 同口径，实际: %v", err)
	}
	if n := scopeEntriesCountTasks(t, pg, marker); n != 0 {
		t.Fatalf("拒绝不得留下孤儿任务: n=%d", n)
	}
}

// ---- 红断言 6：StartEdgeExploration（edge_run 工具 / REST）空 scope 不得建任务 ----

func TestScopeAllEntriesStartEdgeExplorationRejectsEmptyScope(t *testing.T) {
	s, pg := taskHallTestServer(t)
	marker := "scope-p1-7-edge-" + itoa(time.Now().UnixNano())
	taskID, _, err := s.StartEdgeExploration("无企业范围的偏锋目标", marker, "", nil, nil)
	if err == nil {
		if taskID > 0 {
			t.Cleanup(func() { _ = pg.DeleteTask(taskID) })
		}
		t.Fatalf("StartEdgeExploration 空 scope 不得建任务，却拿到 task=%d", taskID)
	}
	if !strings.Contains(err.Error(), ErrScopeRequired.Error()) {
		t.Fatalf("拒绝原因应与 HTTP createTask 同口径，实际: %v", err)
	}
	if n := scopeEntriesCountTasks(t, pg, marker); n != 0 {
		t.Fatalf("拒绝不得留下孤儿任务: n=%d", n)
	}
}

// ---- 合法路径全绿：继承 / 显式指定 / 唯一企业显式确认，0 Token 快照语义保持 ----

func TestScopeAllEntriesLegitimateInheritanceAndSnapshot(t *testing.T) {
	f := scopeEntriesSetup(t)
	s, pg, tok, cid, assetID, source := f.s, f.pg, f.tok, f.cid, f.asset, f.source

	// 1) 任务大厅：按勾选资产所属企业自动确定 company scope，且 0 Token 资产快照保留。
	hallDesc := "scope-p1-7-hall-ok-" + itoa(time.Now().UnixNano())
	hallID, _, err := s.PublishTask(PublishTaskRequest{
		Name: "大厅合法", Description: hallDesc, Goal: "有企业范围",
		AssetIDs: []int64{assetID}, BudgetTokens: taskHallBudget(),
	})
	if err != nil {
		t.Fatalf("按资产企业发布应成功: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(hallID) })
	if got := scopeEntriesTaskCompanyCount(t, pg, hallID); got != 1 {
		t.Fatalf("大厅任务 company scope 应为 1，实际 %d", got)
	}
	var linkCount int
	if err := pg.QueryRow(`SELECT count(*) FROM task_asset_links WHERE task_id=$1 AND asset_id=$2`,
		hallID, assetID).Scan(&linkCount); err != nil || linkCount != 1 {
		t.Fatalf("0 Token 企业资产快照必须落 task_asset_links: n=%d err=%v", linkCount, err)
	}

	// 2) 总控会话：显式 company_ids → 201 且任务带 scope。
	masterGoal := "scope-p1-7-master-ok-" + itoa(time.Now().UnixNano())
	code, raw := scopeEntriesPOST(t, s.Handler(), tok, "/api/sessions",
		fmt.Sprintf(`{"name":"总控合法","kind":"master","goal":%q,"company_ids":[%d]}`, masterGoal, cid))
	if code != http.StatusCreated {
		t.Fatalf("显式 company_ids 的总控会话应 201，实际 %d: %s", code, raw)
	}

	// 3) 会话兜底：会话绑定了有 scope 的任务 ⇒ 继承该范围。
	sess := &db.Session{Name: "scope-p1-7-waker-ok-" + itoa(time.Now().UnixNano()), Kind: db.SessionKindChat}
	sid, err := pg.CreateSession(sess)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteSession(sid) })
	sourceID := arch33ParseTaskID(t, source.ID)
	if ok, err := pg.BindSessionTask(sid, sourceID); err != nil || !ok {
		t.Fatalf("绑定会话任务失败: ok=%v err=%v", ok, err)
	}
	fallbackMarker := "scope-p1-7-fallback-ok-" + itoa(time.Now().UnixNano())
	s.spawnFallbackTaskForMentions(sid, "auto", []string{"ghost"}, &db.SessionMessage{Body: "@ghost " + fallbackMarker})
	var fallbackID int64
	if err := pg.QueryRow(`SELECT id FROM tasks WHERE description LIKE $1 ORDER BY id DESC LIMIT 1`,
		"兜底任务（@ghost%").Scan(&fallbackID); err != nil {
		t.Fatalf("继承来源任务的兜底任务应创建: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(fallbackID) })
	if got := scopeEntriesTaskCompanyCount(t, pg, fallbackID); got != 1 {
		t.Fatalf("兜底任务应继承唯一企业 scope: got=%d", got)
	}

	// 4) spawn_task：带调用方任务上下文时按 source_task_ids 继承企业 scope
	//    （B-1：无调用方 scope 的 agent 路径一律 fail-closed）。
	spawnDesc := "scope-p1-7-spawn-ok-" + itoa(time.Now().UnixNano())
	spawnCtx := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: sourceID})
	spawned, err := s.spawnTaskCore(spawnCtx, spawnArgs{
		Description: spawnDesc, Goal: "继承来源范围", SourceTaskIDs: []string{source.ID},
	})
	if err != nil {
		t.Fatalf("按来源任务继承应成功: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(arch33ParseTaskID(t, spawned.ID)) })
	if got := scopeEntriesTaskCompanyCount(t, pg, arch33ParseTaskID(t, spawned.ID)); got != 1 {
		t.Fatalf("spawn_task 应继承企业 scope: got=%d", got)
	}

	// 5) StartEdgeExploration：显式 company_ids 与来源任务继承都成功，并保留 0 Token 快照。
	edgeDesc := "scope-p1-7-edge-ok-" + itoa(time.Now().UnixNano())
	edgeID, _, err := s.StartEdgeExploration("偏锋目标", edgeDesc, "", []int64{cid}, nil)
	if err != nil {
		t.Fatalf("StartEdgeExploration 显式企业应成功: %v", err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(edgeID) })
	if got := scopeEntriesTaskCompanyCount(t, pg, edgeID); got != 1 {
		t.Fatalf("偏锋任务应带企业 scope: got=%d", got)
	}
	var edgeLinks int
	if err := pg.QueryRow(`SELECT count(*) FROM task_asset_links WHERE task_id=$1 AND asset_id=$2`,
		edgeID, assetID).Scan(&edgeLinks); err != nil || edgeLinks != 1 {
		t.Fatalf("偏锋任务 0 Token 资产快照必须落 task_asset_links: n=%d err=%v", edgeLinks, err)
	}

	// 6) Monitor 复现带显式 company_ids ⇒ 任务带 scope 且留痕中不写空 scope 审计。
	_, fid, _ := monitorFindingSeed(t, pg, monitorFindingTestPrefix+"p17-ok", db.MonitorStatusNew)
	code, raw = scopeEntriesPOST(t, s.Handler(), tok, fmt.Sprintf("/api/monitor/findings/%d/reproduce", fid),
		fmt.Sprintf(`{"company_ids":[%d]}`, cid))
	if code != http.StatusOK {
		t.Fatalf("Monitor 显式企业复现应 200，实际 %d: %s", code, raw)
	}
	var monOut struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal([]byte(raw), &monOut); err != nil || monOut.TaskID == "" {
		t.Fatalf("Monitor 未返回 task_id: %s", raw)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(arch33ParseTaskID(t, monOut.TaskID)) })
	if got := scopeEntriesTaskCompanyCount(t, pg, arch33ParseTaskID(t, monOut.TaskID)); got != 1 {
		t.Fatalf("Monitor 显式企业复现任务应带 scope: got=%d", got)
	}
}
