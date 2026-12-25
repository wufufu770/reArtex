package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/traffic"
)

// trafficListFixture reuses the isolated traffic manager harness so HTTP
// handlers are exercised through the real s.Handler() route table.
func trafficListFixture(t *testing.T) (*Server, func(string, string) *httptest.ResponseRecorder) {
	t.Helper()
	s, do := trafficStorageServer(t)
	return s, func(method, path string) *httptest.ResponseRecorder {
		return do(method, path, "")
	}
}

// seedListExchange inserts one indexed exchange + body (and FTS row when the
// driver supports FTS5) with explicit status/timestamp/task attribution.
func seedListExchange(t *testing.T, s *Server, id, host string, ts, status, taskID int64, body string) {
	t.Helper()
	db := s.m.traffic.DB()
	_, err := db.Exec(`INSERT INTO exchanges
(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id)
VALUES(?,?,?,'GET',?,?,?,'text/plain',?,?,'',?)`,
		id, ts, host, "/probe", "http://"+host+"/probe", status, 0, len(body), taskID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body)
VALUES(?,'GET /probe HTTP/1.1','HTTP/1.1 200 OK','',?)`, id, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	// Only seed ex_fts when the table exists (FTS5 driver build).
	if _, err := db.Exec(`INSERT INTO ex_fts(rowid,content)
VALUES((SELECT rowid FROM exchanges WHERE id=?),?)`, id, "http://"+host+"/probe\n"+body); err != nil {
		if !strings.Contains(err.Error(), "no such table") {
			t.Fatal(err)
		}
	}
}

type tfListResp struct {
	Enabled       bool           `json:"enabled"`
	Count         int            `json:"count"`
	Total         int            `json:"total"`
	Task          int64          `json:"task"`
	StatusBuckets map[string]int `json:"status_buckets"`
	Exchanges     []struct {
		ID           string `json:"id"`
		Status       int    `json:"status"`
		MatchSnippet string `json:"match_snippet"`
	} `json:"exchanges"`
}

func parseTFList(t *testing.T, raw []byte) tfListResp {
	t.Helper()
	var r tfListResp
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("解析 GET /api/traffic 响应失败: %v (%s)", err, raw)
	}
	return r
}

func TestTrafficListSnippetBucketsAndMeta(t *testing.T) {
	s, req := trafficListFixture(t)
	now := time.Now().Unix() - 100
	for i := 0; i < 12; i++ {
		status := int64(200)
		body := fmt.Sprintf(`{"hit":"SECRET_TOKEN","i":%d}`, i)
		switch i % 3 {
		case 1:
			status = 404
			body = fmt.Sprintf(`{"miss":"nothing_here","i":%d}`, i)
		case 2:
			status = 500
		}
		seedListExchange(t, s, fmt.Sprintf("tf-%02d", i), "tf.example.com", now+int64(i), status, 0, body)
	}
	var ftsRows int
	if err := s.m.traffic.DB().QueryRow(`SELECT count(*) FROM ex_fts`).Scan(&ftsRows); err != nil {
		t.Skip("驱动未启用 FTS5")
	}

	// size=2 只取当前页；status_buckets 仍须覆盖全量 12 行。
	w := req("GET", "/api/traffic?page=0&size=2&body=SECRET_TOKEN")
	if w.Code != 200 {
		t.Fatalf("GET traffic: %d %s", w.Code, w.Body)
	}
	got := parseTFList(t, w.Body.Bytes())
	if got.Total != 8 || len(got.Exchanges) != 2 {
		t.Fatalf("正文命中应 8 条、当前页 2 条：total=%d len=%d", got.Total, len(got.Exchanges))
	}
	for _, e := range got.Exchanges {
		if !strings.Contains(e.MatchSnippet, "\x01SECRET_TOKEN\x02") {
			t.Fatalf("行 %s 缺少命中标记片段：%q", e.ID, e.MatchSnippet)
		}
	}
	bucketSum := 0
	for _, n := range got.StatusBuckets {
		bucketSum += n
	}
	if bucketSum != 12 {
		t.Fatalf("status_buckets 应为全量 12 条而非当前页/命中页：%v", got.StatusBuckets)
	}

	// 通用搜索 q 命中正文时同样给出片段反馈。
	w = req("GET", "/api/traffic?page=0&size=2&q=SECRET_TOKEN")
	qgot := parseTFList(t, w.Body.Bytes())
	if len(qgot.Exchanges) == 0 || qgot.Exchanges[0].MatchSnippet == "" {
		t.Fatalf("通用搜索应携带正文命中片段：%s", w.Body)
	}

	// GET /api/traffic/meta?id= 只返元数据、不返正文，且能取到不在当前页的记录。
	w = req("GET", "/api/traffic/meta?id=tf-11")
	if w.Code != 200 {
		t.Fatalf("GET traffic/meta: %d %s", w.Code, w.Body)
	}
	var meta map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["id"] != "tf-11" || meta["host"] != "tf.example.com" {
		t.Fatalf("深链元数据不符：%v", meta)
	}
	for _, forbidden := range []string{"SECRET_TOKEN", `"req":`, `"resp":`} {
		if strings.Contains(w.Body.String(), forbidden) {
			t.Fatalf("meta 端点不得泄露正文字段 %q：%s", forbidden, w.Body)
		}
	}
	if w = req("GET", "/api/traffic/meta?id=does-not-exist"); w.Code != 404 {
		t.Fatalf("不存在 id 应 404：%d", w.Code)
	}
	if w = req("GET", "/api/traffic/meta"); w.Code != 400 {
		t.Fatalf("缺少 id 应 400：%d", w.Code)
	}
}

func TestTrafficListTaskFilterExactFallbackAndNoTaskEquivalence(t *testing.T) {
	s, req := trafficListFixture(t)
	created, err := s.m.CreateTask("tf-task", "task filter", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(created.ID, 10, 64)
	if err != nil || taskID <= 0 {
		t.Fatalf("任务 id 非法：%q %v", created.ID, err)
	}
	t.Cleanup(func() { _ = s.m.pg.DeleteTask(taskID) })

	// 任务活动时间窗 [1700000000, 1700000100]；用固定秒便于断言精确边界。
	if _, err := s.m.pg.Exec(`UPDATE tasks SET first_run_at=to_timestamp(1699999900),
completed_at=to_timestamp(1700000100) WHERE id=$1`, taskID); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"exact.example.com", "fallback.example.com"} {
		if _, err := s.m.pg.Exec(`INSERT INTO assets(type,domain,root_domain,last_seen)
VALUES('subdomain',$1,$1,now()) ON CONFLICT DO NOTHING`, host); err != nil {
			t.Fatal(err)
		}
		if err := s.m.Assets().AddAutoScope(taskID, "subdomain", host, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	// 前置：平台范围入口确实返回这两个资产主机。
	scopeHosts, err := s.m.pg.TrafficScopeHosts(taskID)
	if err != nil || len(scopeHosts) != 2 {
		t.Fatalf("TrafficScopeHosts 应返回 2 个资产主机：%v %v", scopeHosts, err)
	}

	const win = int64(1700000000)
	seedListExchange(t, s, "exact-1", "exact.example.com", win, 200, taskID, "a")
	seedListExchange(t, s, "exact-2", "exact.example.com", win+1, 404, taskID, "b")
	seedListExchange(t, s, "exact-old", "exact.example.com", win+99999, 200, taskID, "c")
	seedListExchange(t, s, "fallback-in", "fallback.example.com", win+2, 500, 0, "d")
	seedListExchange(t, s, "fallback-out", "fallback.example.com", win+99999, 200, 0, "e")
	seedListExchange(t, s, "unrelated", "other.example.com", win+3, 200, 0, "f")

	// ① 精确归属优先：只返回 egress_task_id=taskID 的 3 条（含窗外），buckets 联动。
	w := req("GET", "/api/traffic?task="+created.ID+"&size=50")
	if w.Code != 200 {
		t.Fatalf("GET traffic?task: %d %s", w.Code, w.Body)
	}
	got := parseTFList(t, w.Body.Bytes())
	if got.Task != taskID || got.Total != 3 || got.Count != 3 || len(got.Exchanges) != 3 {
		t.Fatalf("精确 task 过滤结果不符：%s", w.Body)
	}
	if got.StatusBuckets["2"] != 2 || got.StatusBuckets["4"] != 1 {
		t.Fatalf("精确 task 的 status_buckets 联动不符：%v", got.StatusBuckets)
	}
	for _, e := range got.Exchanges {
		if !strings.HasPrefix(e.ID, "exact-") {
			t.Fatalf("精确 task 混入非归属流量：%s", e.ID)
		}
	}

	// ② 不选任务时行为与现版等价（与直接 Page/StatusCounts 逐条一致）。
	baseline := req("GET", "/api/traffic?size=50")
	base := parseTFList(t, baseline.Body.Bytes())
	pageRows, pageTotal, err := s.m.traffic.Page(traffic.PageQuery{RespMin: -1, RespMax: -1}, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	buckets, err := s.m.traffic.StatusCounts(traffic.TaskScope{})
	if err != nil {
		t.Fatal(err)
	}
	if base.Task != 0 || base.Total != pageTotal || base.Count != len(pageRows) || len(base.Exchanges) != len(pageRows) {
		t.Fatalf("未选任务时 total/count/rows 应与旧版 Page 等价：resp=%s pageTotal=%d rows=%d", baseline.Body, pageTotal, len(pageRows))
	}
	for i, row := range pageRows {
		if base.Exchanges[i].ID != row.ID {
			t.Fatalf("未选任务时顺序不等价：第 %d 行 %s != %s", i, base.Exchanges[i].ID, row.ID)
		}
	}
	if len(base.StatusBuckets) != len(buckets) {
		t.Fatalf("未选任务时 status_buckets 不等价：%v vs %v", base.StatusBuckets, buckets)
	}

	// ③ 无精确归属时回退「任务资产主机集 + first_run_at..completed_at」窗口。
	if _, err := s.m.traffic.DB().Exec(`DELETE FROM exchanges WHERE egress_task_id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	w = req("GET", "/api/traffic?task="+created.ID+"&size=50")
	fb := parseTFList(t, w.Body.Bytes())
	if fb.Total != 1 || len(fb.Exchanges) != 1 || fb.Exchanges[0].ID != "fallback-in" {
		t.Fatalf("回退窗口过滤结果不符：%s", w.Body)
	}
	if fb.StatusBuckets["5"] != 1 || len(fb.StatusBuckets) != 1 {
		t.Fatalf("回退 status_buckets 联动不符：%v", fb.StatusBuckets)
	}
}

// TestTrafficOperatorTaskFilterDoesNotWidenAgentScopeGate pins the hard boundary:
// the operator task view filter must not relax agent-side ScopeGate (which still
// refuses calls without a task context and restricts hosts to the task's scope).
func TestTrafficOperatorTaskFilterDoesNotWidenAgentScopeGate(t *testing.T) {
	s, req := trafficListFixture(t)
	gate := trafficScopeGate{pg: s.m.pg}

	if _, err := gate.AllowedHosts(context.Background()); err == nil {
		t.Fatal("无任务上下文的 agent 流量读取必须继续被 ScopeGate 拒绝")
	}
	ctx := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: 424242})
	hosts, err := gate.AllowedHosts(ctx)
	if err != nil {
		t.Fatalf("带任务上下文的 ScopeGate 不应报错：%v", err)
	}
	// 这个任务没有资产 ⇒ 允许集为空，不会因 operator 页面 task 视图而放宽。
	if len(hosts) != 0 {
		t.Fatalf("无授权资产的任务不应读到任何 host：%v", hosts)
	}
	// operator 带 task 参数查看不存在的任务应 404（不 fail-open 成全局流量），
	// 且绝不改变 agent 侧判定。
	w := req("GET", "/api/traffic?task=424242")
	if w.Code != 404 {
		t.Fatalf("不存在的 task 应 404 而非全局流量：%d %s", w.Code, w.Body)
	}
	if _, err := gate.AllowedHosts(context.Background()); err == nil {
		t.Fatal("operator 访问不得放宽 agent ScopeGate")
	}
}
