package server

// 步骤 3 审计修复 HTTP 级回归（独立派生库）：
// - TF-5 孤儿 finding（task_id 为 NULL）不再触发 NULL 扫描错误，按 fail-closed 403 处理；
// - 范围门数据源故障返回 500 通用文案，不回显内部错误；
// - 新流量 ?task= 非法参数一律 400，pg/索引库故障一律 500，不再 fail-open 返全局流量；
// - 未传 task 时流量响应与旧版字段/语义逐字节等价；
// - findings 导出时间由最大 CreatedAt 确定性派生（同批导出产物字节一致）。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

type fixAHarness struct {
	s   *Server
	pg  *db.DB
	tr  *traffic.Traffic
	h   http.Handler
	tok string
}

func (f *fixAHarness) do(method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+f.tok)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}

func newFixAHarness(t *testing.T) *fixAHarness {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("无隔离测试库: %v", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := traffic.Open(filepath.Join(t.TempDir(), "traffic"), ":0")
	if err != nil {
		pg.Close()
		t.Fatal(err)
	}
	dir := t.TempDir()
	s := &Server{
		m:      &Manager{dir: dir, pg: pg, traffic: tr},
		jwtKey: []byte("fix-a-isolated-http-test-key"),
	}
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tr.Close()
		_ = pg.Close()
	})
	return &fixAHarness{s: s, pg: pg, tr: tr, h: s.Handler(), tok: tok}
}

func fixASeedExchange(t *testing.T, tr *traffic.Traffic, id string, ts int64, status int, taskID int64) {
	t.Helper()
	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id,egress_decision)
VALUES(?,?,?,?,?,?,?,?,?,?,'',?,?)`,
		id, ts, "fixa.example.test", "GET", "/probe", "http://fixa.example.test/probe", status, "text/plain", 0, 0, taskID, "allow"); err != nil {
		t.Fatal(err)
	}
}

func fixAInsertFinding(t *testing.T, pg *db.DB, taskID *int64, name string) int64 {
	t.Helper()
	var id int64
	if err := pg.QueryRow(`INSERT INTO findings(task_id,name) VALUES($1,$2) RETURNING id`, taskID, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, id) })
	return id
}

func TestFixASuggestOrphanFindingFailClosed(t *testing.T) {
	f := newFixAHarness(t)
	id := fixAInsertFinding(t, f.pg, nil, "fix-a-orphan-finding")

	w := f.do(http.MethodGet, "/api/exploration/findings/"+strconv.FormatInt(id, 10)+"/traffic/suggest", "")
	if w.Code != 403 {
		t.Fatalf("孤儿 finding 应 fail-closed 403，实际 %d: %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "缺少任务范围上下文") {
		t.Fatalf("403 应为固定文案，实际 %s", w.Body)
	}
	// 不得回显 NULL 扫描 / SQL 内部错误。
	for _, leak := range []string{"converting NULL", "Scan", "sql:", "pq:", "ERROR:"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("响应回显内部错误 %q: %s", leak, w.Body)
		}
	}
}

func TestFixASuggestGateFailureNoErrorEcho(t *testing.T) {
	f := newFixAHarness(t)
	task, err := f.pg.CreateTaskWithOptions("fix-a-gate-task", "gate failure regression", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pg.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID) })
	id := fixAInsertFinding(t, f.pg, &task.ID, "fix-a-gate-finding")

	// 只破坏 TrafficScopeHosts 读取的 assets 表；findingTrafficAccess 不触 assets，
	// 使请求必然走到 gate.AllowedHosts 的数据源故障分支。
	if _, err := f.pg.Exec(`ALTER TABLE assets RENAME TO assets_fix_a_gate_hidden`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pg.Exec(`ALTER TABLE assets_fix_a_gate_hidden RENAME TO assets`) })

	w := f.do(http.MethodGet, "/api/exploration/findings/"+strconv.FormatInt(id, 10)+"/traffic/suggest", "")
	if w.Code != 500 {
		t.Fatalf("范围门数据源故障应 500，实际 %d: %s", w.Code, w.Body)
	}
	for _, leak := range []string{"assets_fix_a_gate_hidden", "does not exist", "SQLSTATE", "pq:", "SELECT DISTINCT"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("500 响应回显内部错误 %q: %s", leak, w.Body)
		}
	}
}

func TestFixAGetTrafficTaskValidationAndLegacyEquivalence(t *testing.T) {
	f := newFixAHarness(t)
	fixASeedExchange(t, f.tr, "fixa-1", 100, 200, 0)
	fixASeedExchange(t, f.tr, "fixa-2", 200, 404, 0)

	// 未传 task：逐字段与旧版一致（全局 count=2、total=2、task=0、status_buckets 全额）。
	w := f.do(http.MethodGet, "/api/traffic", "")
	if w.Code != 200 {
		t.Fatalf("GET /api/traffic: %d %s", w.Code, w.Body)
	}
	var got struct {
		Enabled       bool             `json:"enabled"`
		Count         int              `json:"count"`
		Total         int              `json:"total"`
		Page          int              `json:"page"`
		Size          int              `json:"size"`
		Task          int64            `json:"task"`
		StatusBuckets map[string]int   `json:"status_buckets"`
		Exchanges     []map[string]any `json:"exchanges"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Count != 2 || got.Total != 2 || got.Page != 0 || got.Size != 100 || got.Task != 0 {
		t.Fatalf("未传 task 的旧版语义被改变: %+v", got)
	}
	if len(got.Exchanges) != 2 || got.Exchanges[0]["id"] != "fixa-2" || got.Exchanges[1]["id"] != "fixa-1" {
		t.Fatalf("未传 task 的排序/条数被改变: %+v", got.Exchanges)
	}
	if got.StatusBuckets["2"] != 1 || got.StatusBuckets["4"] != 1 || len(got.StatusBuckets) != 2 {
		t.Fatalf("未传 task 的状态分布被改变: %+v", got.StatusBuckets)
	}

	// 非法 task 参数一律 400，绝不返回全局全量流量。
	for _, raw := range []string{"abc", "0", "-1", "1.5"} {
		w = f.do(http.MethodGet, "/api/traffic?task="+raw, "")
		if w.Code != 400 {
			t.Fatalf("?task=%s 应 400，实际 %d: %s", raw, w.Code, w.Body)
		}
	}

	// pg 不可用（或任务不存在）时范围查询失败 → 500，不得 fail-open。
	w = f.do(http.MethodGet, "/api/traffic?task=999999999", "")
	if w.Code != 404 {
		t.Fatalf("不存在的 task 应 404（不 fail-open 成全局流量），实际 %d: %s", w.Code, w.Body)
	}
	_ = f.pg.Close()
	w = f.do(http.MethodGet, "/api/traffic?task=1", "")
	if w.Code != 500 {
		t.Fatalf("pg 不可用时应 500，实际 %d: %s", w.Code, w.Body)
	}
}

func TestFixAGetTrafficValidTaskScopedAndDBError500(t *testing.T) {
	f := newFixAHarness(t)
	task, err := f.pg.CreateTaskWithOptions("fix-a-traffic-task", "task scope regression", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pg.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID) })
	fixASeedExchange(t, f.tr, "fixa-owned", 100, 200, task.ID)
	fixASeedExchange(t, f.tr, "fixa-global", 200, 200, 0)

	w := f.do(http.MethodGet, "/api/traffic?task="+strconv.FormatInt(task.ID, 10), "")
	if w.Code != 200 {
		t.Fatalf("有效 task 应 200，实际 %d: %s", w.Code, w.Body)
	}
	var got struct {
		Count     int              `json:"count"`
		Total     int              `json:"total"`
		Task      int64            `json:"task"`
		Exchanges []map[string]any `json:"exchanges"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Task != task.ID || got.Count != 1 || got.Total != 1 || len(got.Exchanges) != 1 || got.Exchanges[0]["id"] != "fixa-owned" {
		t.Fatalf("task 视图应按精确归属收敛，不得泄漏全局流量: %+v", got)
	}

	// 索引库故障（Page/Count/StatusCounts 任一失败）→ 500，不再伪装成 0 条。
	_ = f.tr.Close()
	w = f.do(http.MethodGet, "/api/traffic", "")
	if w.Code != 500 {
		t.Fatalf("索引库不可用时应 500，实际 %d: %s", w.Code, w.Body)
	}
}

func TestFixAFindingsExportDeterministicTime(t *testing.T) {
	f := newFixAHarness(t)
	fixAInsertFinding(t, f.pg, nil, "fix-a-export-finding")

	first := f.do(http.MethodGet, "/api/exploration/findings/export?scope=all&format=md-single", "")
	if first.Code != 200 {
		t.Fatalf("导出应 200，实际 %d: %s", first.Code, first.Body)
	}
	second := f.do(http.MethodGet, "/api/exploration/findings/export?scope=all&format=md-single", "")
	if second.Code != 200 {
		t.Fatalf("再次导出应 200，实际 %d: %s", second.Code, second.Body)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("同批 findings 的导出产物必须字节可复现")
	}
}
