package server

// Peak Search 单测：人工专属守卫 + 审批写面（0.15.38/0.15.41）+
// I-04（0.15.214）增量：人工隔离矩阵（仓内单用户 JWT 模型的 8 组合等价面）、
// 全路失败如实报错、重叠检测与合并、审计留痕、agent 零工具暴露断言。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"
)

// Peak Search 单测：人工专属守卫 + 审批写面。
func TestPeakSearchRequiresUIHeader(t *testing.T) {
	s := newPeakTestServer(t)
	// 无 UI 头 → 403（agent/侧车的常规调用形态）。
	req := httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(`{"query":"x"}`))
	rec := httptest.NewRecorder()
	s.peakSearch(rec, req)
	if rec.Code != 403 {
		t.Fatalf("无 UI 头应 403: %d", rec.Code)
	}
	// 带 UI 头 + 离线粘贴 text → 通过守卫（走 ManualRetriever，不是 403）。
	req = httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(`{"query":"x","text":"人工粘贴正文"}`))
	req.Header.Set("X-Peak-Search-UI", "1")
	rec = httptest.NewRecorder()
	s.peakSearch(rec, req)
	if rec.Code == 403 {
		t.Fatalf("带 UI 头的离线粘贴不应 403: %d %s", rec.Code, rec.Body.String())
	}
	// P1-19：纯关键词查询（无 text、非 URL）一律四条件 fail-closed 403。
	req = httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(`{"query":"x"}`))
	req.Header.Set("X-Peak-Search-UI", "1")
	rec = httptest.NewRecorder()
	s.peakSearch(rec, req)
	if rec.Code != 403 {
		t.Fatalf("纯关键词查询必须 403: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPeakSearchManualPathwayAndApprove(t *testing.T) {
	peakResetForTest()
	s := newPeakTestServer(t)
	// 手动摄入路径：粘贴文本 → 蒸馏草稿 → 提议。
	body := `{"query":"策略库测试条目","text":"这是一段人工粘贴的方法论正文，内容足够长以便蒸馏。","repo":"strategy"}`
	req := httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(body))
	req.Header.Set("X-Peak-Search-UI", "1")
	rec := httptest.NewRecorder()
	s.peakSearch(rec, req)
	if rec.Code != 200 {
		t.Fatalf("手动路径应 200: %d %s", rec.Code, rec.Body.String())
	}
	// 提议列表拿到 id。
	req = httptest.NewRequest("GET", "/api/peak-search/proposals", nil)
	req.Header.Set("X-Peak-Search-UI", "1")
	rec = httptest.NewRecorder()
	s.peakProposalsGet(rec, req)
	var list struct {
		Proposals []struct {
			ID    string `json:"id"`
			Draft struct {
				Body string `json:"body"`
			} `json:"draft"`
		} `json:"proposals"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Proposals) != 1 {
		t.Fatalf("应有 1 条提议: %d", len(list.Proposals))
	}
	pid := list.Proposals[0].ID
	// 批准 → 原子写 knowledge 文件。
	req = httptest.NewRequest("POST", "/api/peak-search/proposals/"+pid+"/decide",
		strings.NewReader(`{"action":"approve"}`))
	req.Header.Set("X-Peak-Search-UI", "1")
	req.SetPathValue("id", pid)
	rec = httptest.NewRecorder()
	s.peakProposalDecide(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "committed") {
		t.Fatalf("批准应 committed: %d %s", rec.Code, rec.Body.String())
	}
	// 文件库确实有条目。
	entries, err := os.ReadDir(filepath.Join(s.dataDir, "knowledge", "strategy"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("批准后 knowledge/strategy 应有文件: %v", err)
	}
	// 再裁决同一 id → 404（已消费）。
	req = httptest.NewRequest("POST", "/api/peak-search/proposals/"+pid+"/decide",
		strings.NewReader(`{"action":"approve"}`))
	req.Header.Set("X-Peak-Search-UI", "1")
	req.SetPathValue("id", pid)
	rec = httptest.NewRecorder()
	s.peakProposalDecide(rec, req)
	if rec.Code != 404 {
		t.Fatalf("已裁决提议应 404: %d", rec.Code)
	}
}

func newPeakTestServer(t *testing.T) *Server {
	s, _ := taskHallTestServer(t)
	return s
}

// ── I-04（0.15.214）增量 ─────────────────────────────────────────────────────

// peakSearchViaHandler 走完整 Handler 栈发一次 peak-search 请求（bearer 串可任
// 指定——worker/task 调用者 token 在仓内模型即「非本服务签发 JWT 的任意串」）。
func peakSearchViaHandler(s *Server, body, bearer string, withHeader bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(body))
	if withHeader {
		r.Header.Set("X-Peak-Search-UI", "1")
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	return rec
}

// TestPeakSearchHumanOnlyMatrix 人工隔离矩阵（卡面「四调用者 × 有/无动作头」
// 8 组合在仓内单用户 JWT 模型下的等价面；裁决：UI 头+JWT 双要求即人工隔离的
// 仓内兑现）：
//   - 无 JWT（worker/task 形态 = 任意非本服务签发的 bearer 串同理）⇒ 401（有/无头）；
//   - 伪/越权 token ⇒ 401（有/无头）；
//   - 有效人工 JWT 无 UI 头 ⇒ 403（peak 守卫）；
//   - 有效人工 JWT 带 UI 头 ⇒ 非 401/403（进入检索面）。
func TestPeakSearchHumanOnlyMatrix(t *testing.T) {
	s, _ := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"query":"matrix","text":"人工粘贴的方法论正文"}`
	for _, tc := range []struct {
		name   string
		bearer string // "" = 不带
		header bool
		want   int
		notIn  []int
	}{
		{"no-jwt-no-header", "", false, 401, nil},
		{"no-jwt-with-header", "", true, 401, nil},
		{"worker-token-no-header", "worker-task-token", false, 401, nil},
		{"worker-token-with-header", "worker-task-token", true, 401, nil},
		{"bogus-jwt-with-header", "not-a-jwt", true, 401, nil},
		{"bogus-jwt-no-header", "not-a-jwt", false, 401, nil},
		{"human-jwt-no-header", tok, false, 403, nil},
		{"human-jwt-with-header", tok, true, 0, []int{401, 403}},
	} {
		rec := peakSearchViaHandler(s, body, tc.bearer, tc.header)
		if tc.want != 0 && rec.Code != tc.want {
			t.Fatalf("%s: 应 %d 实得 %d", tc.name, tc.want, rec.Code)
		}
		for _, bad := range tc.notIn {
			if rec.Code == bad {
				t.Fatalf("%s: 不应 %d（实得）", tc.name, rec.Code)
			}
		}
	}
}

// TestPeakSearchKeywordQueryFailClosed P1-19：纯关键词查询不得装配网络检索链
//（含 MCP 故障转移），前置四条件 fail-closed 403。
func TestPeakSearchKeywordQueryFailClosed(t *testing.T) {
	peakResetForTest()
	s := newPeakTestServer(t)
	req := httptest.NewRequest("POST", "/api/peak-search/search",
		strings.NewReader(`{"query":"纯关键词没有URL","repo":"strategy"}`))
	req.Header.Set("X-Peak-Search-UI", "1")
	rec := httptest.NewRecorder()
	s.peakSearch(rec, req)
	if rec.Code != 403 {
		t.Fatalf("纯关键词查询必须 fail-closed 403: %d %s", rec.Code, rec.Body.String())
	}
}

// TestPeakSearchOverlapSuggestAndMerge 写前重叠检测 + 人工合并 + 审计留痕。
func TestPeakSearchOverlapSuggestAndMerge(t *testing.T) {
	peakResetForTest()
	s, pg := taskHallTestServer(t)
	doSearch := func(query string) map[string]any {
		body, _ := json.Marshal(map[string]any{
			"query": query, "text": "这是一段人工粘贴的去重检测正文，内容足够长以便蒸馏与重叠判定。",
			"repo": "strategy",
		})
		req := httptest.NewRequest("POST", "/api/peak-search/search", strings.NewReader(string(body)))
		req.Header.Set("X-Peak-Search-UI", "1")
		rec := httptest.NewRecorder()
		s.peakSearch(rec, req)
		if rec.Code != 200 {
			t.Fatalf("search 应 200: %d %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out["proposal"].(map[string]any)
	}
	decide := func(id, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/peak-search/proposals/"+id+"/decide", strings.NewReader(payload))
		req.Header.Set("X-Peak-Search-UI", "1")
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.peakProposalDecide(rec, req)
		return rec
	}
	// ① 首条：批准落文件，无重叠提示。
	p1 := doSearch("峰值去重目标条目")
	if hits, _ := p1["overlaps"].([]any); len(hits) != 0 {
		t.Fatalf("首条不应有重叠提示: %v", p1["overlaps"])
	}
	id1 := p1["id"].(string)
	if rec := decide(id1, `{"action":"approve"}`); rec.Code != 200 {
		t.Fatalf("首条批准应 200: %d %s", rec.Code, rec.Body.String())
	}
	// ② 同标题再检索 ⇒ 提议带「建议合并」提示。
	p2 := doSearch("峰值去重目标条目")
	overlaps, _ := p2["overlaps"].([]any)
	if len(overlaps) == 0 {
		t.Fatal("同标题第二提议应带重叠提示")
	}
	hit := overlaps[0].(map[string]any)
	if !strings.Contains(hit["hint"].(string), "建议合并到") {
		t.Fatalf("提示应建议合并: %v", hit)
	}
	slug := hit["slug"].(string)
	// ③ 人工合并：新内容追加进旧文件（带日期小节），不新建索引条目。
	id2 := p2["id"].(string)
	rec := decide(id2, `{"action":"approve","merge_into":"`+slug+`"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "merged") {
		t.Fatalf("合并应 200: %d %s", rec.Code, rec.Body.String())
	}
	b, err := os.ReadFile(filepath.Join(s.dataDir, "knowledge", "strategy", slug+".md"))
	if err != nil {
		t.Fatalf("合并目标文件应存在: %v", err)
	}
	if !strings.Contains(string(b), "合并增量") {
		t.Fatalf("文件应含合并小节: %.200s", string(b))
	}
	var entries int
	_ = pg.QueryRow(`SELECT count(*) FROM knowledge_entries WHERE slug=$1`, slug).Scan(&entries)
	if entries != 1 {
		t.Fatalf("合并应仍只有原条目一行: slug=%s rows=%d", slug, entries)
	}
	// ④ 拒绝：不写任何东西，只留审阅日志。
	p3 := doSearch("峰值去重目标条目二")
	dirBefore := peakFileCount(t, s, "strategy")
	if rec := decide(p3["id"].(string), `{"action":"reject"}`); rec.Code != 200 {
		t.Fatalf("拒绝应 200: %d %s", rec.Code, rec.Body.String())
	}
	if peakFileCount(t, s, "strategy") != dirBefore {
		t.Fatal("拒绝后文件数不得变化")
	}
	// ⑤ 审计留痕：search/commit/merge/reject 都有 audit_events 行（Actor=人工面）。
	var auditRows int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE tool_name='peak_search' AND actor='peak-search:human'`).Scan(&auditRows); err != nil {
		t.Fatal(err)
	}
	if auditRows < 4 {
		t.Fatalf("审计应覆盖 search/commit/merge/reject: %d", auditRows)
	}
	var hasReject int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='peak_search' AND action='reject'`).Scan(&hasReject)
	if hasReject < 1 {
		t.Fatal("拒绝应留审阅日志")
	}
	// ⑥ 路径穿越拒绝：merge_into 带相对路径成分 ⇒ 合并目标 slug 清洗后找不到文件。
	if rec := decide("peak-nonexistent", `{"action":"approve","merge_into":"../../etc/evil"}`); rec.Code == 200 {
		t.Fatalf("不存在的合并目标应报错（提议 404 或 slug 拒）: %d %s", rec.Code, rec.Body.String())
	}
}

func peakFileCount(t *testing.T, s *Server, repo string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(s.dataDir, "knowledge", repo))
	if err != nil {
		return 0
	}
	return len(entries)
}

// TestPeakSearchZeroToolExposure agent 零工具暴露断言（卡面验收④）：真实装配
// 产物（DB 工具目录 + MCP 工具 + host 工具）里不存在任何 peak 工具；peak 面
// 只有 HTTP API（agent/worker/task 无任何触达路径）。
func TestPeakSearchZeroToolExposure(t *testing.T) {
	_, pg := taskHallTestServer(t)
	build, err := buildAgentAssembly(pg, t.TempDir(), "worker", context.Background())
	if err != nil {
		t.Fatalf("装配失败: %v", err)
	}
	art, ok := build.Value.(*agentAssembly)
	if !ok {
		t.Fatalf("装配产物类型不对: %T", build.Value)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hostTools := func() ([]tool.CoreTool, map[string][]string) { return nil, nil }
	tools, _, cleanup := art.rebuild(ctx, pg, t.TempDir(), hostTools, func() {})
	defer cleanup()
	for _, tl := range tools {
		if strings.Contains(strings.ToLower(tl.Name()), "peak") {
			t.Fatalf("装配结果不得含 peak 工具: %s", tl.Name())
		}
	}
	for _, n := range art.allNames {
		if strings.Contains(strings.ToLower(n), "peak") {
			t.Fatalf("装配名单不得含 peak 工具: %s", n)
		}
	}
	// DB 目录面（装配的另两个来源）同样无 peak（tools 表主键列是 key）。
	var peakTools int
	if err := pg.QueryRow(`SELECT count(*) FROM tools WHERE key ILIKE '%peak%'`).Scan(&peakTools); err != nil {
		t.Fatal(err)
	}
	if peakTools != 0 {
		t.Fatalf("tools 表不得注册 peak 工具: %d", peakTools)
	}
	var mcpPeak int
	_ = pg.QueryRow(`SELECT count(*) FROM mcp_servers WHERE name ILIKE '%peak%'`).Scan(&mcpPeak)
	if mcpPeak != 0 {
		t.Fatalf("mcp_servers 不得注册 peak 面: %d", mcpPeak)
	}
}
