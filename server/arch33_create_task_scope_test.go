package server

// ARCH-3.3 createTask 强制 scope 红→绿断言：
// 无 company_ids 且无继承/企业快照来源时 400；有来源时 0 Token 自动归属并保留
// insertTaskCompanies / task_asset_links 快照语义。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

type arch33CreateTaskResp struct {
	ID            string  `json:"id"`
	ExplorationID int64   `json:"exploration_id"`
	CompanyIDs    []int64 `json:"company_ids"`
}

func arch33PostCreateTask(t *testing.T, h http.Handler, tok, body string) (int, arch33CreateTaskResp, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewReader([]byte(body)))
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	var out arch33CreateTaskResp
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out, rec.Body.String()
}

// arch33HTTPScopeCompany 为既有 HTTP 创建面用例提供显式企业 scope，
// 校准它们对 createTask 强制 scope 的旧假设（不放宽任何安全判定）。
func arch33HTTPScopeCompany(t *testing.T, pg *db.DB) int64 {
	t.Helper()
	cid, _, err := pg.Companies().UpsertCompany("arch33-http-scope-"+itoa(time.Now().UnixNano()), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM companies WHERE id=$1`, cid) })
	return cid
}

func arch33ParseTaskID(t *testing.T, id string) int64 {
	t.Helper()
	var n int64
	if _, err := fmt.Sscanf(id, "%d", &n); err != nil || n <= 0 {
		t.Fatalf("非法任务 id %q", id)
	}
	return n
}

func arch33CreateTaskHTTPFixture(t *testing.T) (*Server, http.Handler, string, *db.DB) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, h, tok, pg
}

func TestArch33CreateTaskRejectsEmptyScope(t *testing.T) {
	_, h, tok, pg := arch33CreateTaskHTTPFixture(t)
	marker := fmt.Sprintf("arch33-no-scope-%d", time.Now().UnixNano())
	code, _, raw := arch33PostCreateTask(t, h, tok,
		fmt.Sprintf(`{"description":%q,"goal":"无 scope 必须拒绝"}`, marker))
	if code != http.StatusBadRequest {
		t.Fatalf("无 scope 建任务必须 400（与 TaskIntake fail-closed 对齐），实际 %d: %s", code, raw)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE description=$1`, marker).Scan(&n); err != nil || n != 0 {
		t.Fatalf("400 不得留下孤儿任务: n=%d err=%v", n, err)
	}
}

func TestArch33CreateTaskInheritsSourceTaskScopeSnapshot(t *testing.T) {
	s, h, tok, pg := arch33CreateTaskHTTPFixture(t)
	cid, _, err := pg.Companies().UpsertCompany("arch33-scope-company-"+itoa(time.Now().UnixNano()), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM companies WHERE id=$1`, cid) })
	domain := fmt.Sprintf("arch33-scope-%d.example.test", time.Now().UnixNano())
	var assetID int64
	if err := pg.QueryRow(`
INSERT INTO assets(type, domain, root_domain, company_id, company_source)
VALUES ('root_domain',$1,$1,$2,'explicit') RETURNING id`, domain, cid).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Assets().DeleteByIDs([]int64{assetID}) })
	source, err := s.m.CreateTaskWithOptions("arch33 源任务", "有企业范围", db.TaskCreateOptions{CompanyIDs: []int64{cid}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(arch33ParseTaskID(t, source.ID)) })

	body := fmt.Sprintf(`{"description":"arch33 继承任务","goal":"继承源范围","source_task_ids":[%q]}`, source.ID)
	code, out, raw := arch33PostCreateTask(t, h, tok, body)
	if code != http.StatusCreated {
		t.Fatalf("按源任务继承 scope 建任务应 201，实际 %d: %s", code, raw)
	}
	childID := arch33ParseTaskID(t, out.ID)
	t.Cleanup(func() { _ = pg.DeleteTask(childID) })
	var scopeCount, linkCount int
	if err := pg.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND kind='company' AND company_id=$2`,
		childID, cid).Scan(&scopeCount); err != nil {
		t.Fatal(err)
	}
	if scopeCount != 1 {
		t.Fatalf("继承的公司 scope 必须落 task_scope: n=%d", scopeCount)
	}
	if err := pg.QueryRow(`SELECT count(*) FROM task_asset_links WHERE task_id=$1 AND asset_id=$2`,
		childID, assetID).Scan(&linkCount); err != nil {
		t.Fatal(err)
	}
	if linkCount != 1 {
		t.Fatalf("0 Token 企业资产快照必须落 task_asset_links: n=%d", linkCount)
	}
}

func TestArch33CreateTaskSingleCompanySnapshotRequiresConfirmation(t *testing.T) {
	_, h, tok, pg := arch33CreateTaskHTTPFixture(t)
	// 清掉夹具里可能存在的其它企业，使快照唯一（仅本用例临时表状态）。
	if _, err := pg.Exec(`DELETE FROM companies`); err != nil {
		t.Fatal(err)
	}
	cid, _, err := pg.Companies().UpsertCompany("arch33-unique-company", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM companies WHERE id=$1`, cid) })

	marker := "arch33-unconfirmed-" + itoa(time.Now().UnixNano())
	code, _, raw := arch33PostCreateTask(t, h, tok,
		fmt.Sprintf(`{"description":%q,"goal":"未显式确认不得自动归属"}`, marker))
	if code != http.StatusBadRequest {
		t.Fatalf("唯一企业但未显式确认时不得静默归属，应 400，实际 %d: %s", code, raw)
	}

	body := fmt.Sprintf(`{"description":"arch33-confirmed","goal":"显式确认企业快照","confirm_company_scope":true}`)
	code, out, raw := arch33PostCreateTask(t, h, tok, body)
	if code != http.StatusCreated {
		t.Fatalf("显式确认单企业快照应 201，实际 %d: %s", code, raw)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(arch33ParseTaskID(t, out.ID)) })
	var gotCID int64
	if err := pg.QueryRow(`SELECT company_id FROM task_scope WHERE task_id=$1 AND kind='company'`, out.ID).Scan(&gotCID); err != nil {
		t.Fatal(err)
	}
	if gotCID != cid {
		t.Fatalf("企业快照归属错误: got=%d want=%d", gotCID, cid)
	}
}
