package traffic

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// seedSnippetExchange inserts one exchange + body directly so tests control
// status, timestamp and egress_task_id without going through record().
func seedSnippetExchange(t *testing.T, tr *Traffic, id, host, url, taskID string, status, ts int64, reqBody, respBody string) {
	t.Helper()
	_, err := tr.DB().Exec(`INSERT INTO exchanges
(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id)
VALUES(?,?,?,'POST',?,?,?,'application/json',?,?,'',?)`,
		id, ts, host, url, url, status, len(reqBody), len(respBody), taskID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body)
VALUES(?,'POST / HTTP/1.1','HTTP/1.1 200 OK',?,?)`,
		id, []byte(reqBody), []byte(respBody))
	if err != nil {
		t.Fatal(err)
	}
	if tr.fts {
		idx := strings.Join([]string{url, "POST / HTTP/1.1", reqBody, "HTTP/1.1 200 OK", respBody}, "\n")
		if _, err := tr.DB().Exec(`INSERT INTO ex_fts(rowid,content) VALUES((SELECT rowid FROM exchanges WHERE id=?),?)`, id, idx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBodyMatchSnippetsMarksBodyHits(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.fts {
		t.Skip("驱动未启用 FTS5")
	}
	const id = "snip-hit-1"
	seedSnippetExchange(t, tr, id, "api.example.com", "http://api.example.com/login", "0", 200, 1000,
		`{"user":"admin","password":"P@ssw0rd"}`, `{"token":"abc123","note":"内网测试账号"}`)

	// 大小写不敏感的 ASCII 子串命中，窗口带 \x01/\x02 标记。
	snips, err := tr.BodyMatchSnippets([]string{id}, "ssw0r")
	if err != nil {
		t.Fatal(err)
	}
	snip := snips[id]
	if !strings.Contains(snip, "\x01ssw0r\x02") {
		t.Fatalf("请求体命中未标记：%q", snip)
	}
	if !strings.Contains(snip, `P@`) || !strings.Contains(snip, `d"`) {
		t.Fatalf("命中窗口缺少上下文：%q", snip)
	}
	// CJK + 响应体命中。
	snips, err = tr.BodyMatchSnippets([]string{id}, "内网测试")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snips[id], "\x01内网测试\x02") {
		t.Fatalf("响应体 CJK 命中未标记：%q", snips[id])
	}
	// 关键词太短（trigram 下限）→ 空结果，避免伪造片段。
	if got, err := tr.BodyMatchSnippets([]string{id}, "ab"); err != nil || len(got) != 0 {
		t.Fatalf("短关键词应返回空：%v", got)
	}
	// 元数据命中但正文无此字面串 → 不返回片段。
	if got, err := tr.BodyMatchSnippets([]string{id}, "example"); err != nil || len(got) != 0 {
		t.Fatalf("仅 URL 命中不应产生正文片段：%v", got)
	}
}

func TestBodyMatchSnippetsCapsLength(t *testing.T) {
	tr, _ := openTraffic(t)
	if !tr.fts {
		t.Skip("驱动未启用 FTS5")
	}
	seedSnippetExchange(t, tr, "snip-long", "big.example.com", "http://big.example.com/", "0", 200, 1000,
		"", "PREFIX"+strings.Repeat("x", 4000)+"NEEDLE"+strings.Repeat("y", 4000)+"SUFFIX")
	snips, err := tr.BodyMatchSnippets([]string{"snip-long"}, "NEEDLE")
	if err != nil {
		t.Fatal(err)
	}
	snip := snips["snip-long"]
	if !strings.Contains(snip, "\x01NEEDLE\x02") {
		t.Fatalf("长正文未命中：%q", snip)
	}
	plain := strings.ReplaceAll(strings.ReplaceAll(snip, "\x01", ""), "\x02", "")
	if got := utf8.RuneCountInString(strings.Trim(plain, "…")); got > snippetMaxLen {
		t.Fatalf("片段超出长度上限：%d > %d", got, snippetMaxLen)
	}
	if !strings.HasPrefix(snip, "…") || !strings.HasSuffix(snip, "…") {
		t.Fatalf("截断片段应带省略号：%q", snip)
	}
}

func TestStatusCountsFullStoreAndTaskScope(t *testing.T) {
	tr, _ := openTraffic(t)
	// 25 行横跨 2/3/4/5xx，超过任何单页，验证是全量聚合而非当前页样本。
	for i := 0; i < 25; i++ {
		status := int64(200 + (i%4)*100)
		task := "0"
		if i < 5 {
			task = "42" // 精确归属
		}
		seedSnippetExchange(t, tr, "bucket-"+string(rune('a'+i)), "scope.example.com",
			"http://scope.example.com/", task, status, int64(1000+i),
			`{"hit":"秘密参数"}`, "")
	}
	// 另造一条无 task 归属的旧流量，仅落在 fallback 主机与时间窗内。
	seedSnippetExchange(t, tr, "bucket-legacy", "legacy.example.com",
		"http://legacy.example.com/", "0", 404, 1500, `{"hit":"秘密参数"}`, "")

	all, err := tr.StatusCounts(TaskScope{})
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, n := range all {
		sum += n
	}
	if sum != 26 {
		t.Fatalf("全量 status_buckets 合计应为 26，实际 %v (sum=%d)", all, sum)
	}

	exact := TaskScope{Active: true, ExactTaskID: 42}
	exactCounts, err := tr.StatusCounts(exact)
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := tr.Page(PageQuery{Task: exact}, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("首页只有 2 行（全量 5 行）：got %d", len(rows))
	}
	exactSum := 0
	for _, n := range exactCounts {
		exactSum += n
	}
	if exactSum != 5 {
		t.Fatalf("精确归属的 status_buckets 应覆盖全量 5 行而非当前页 2 行：%v", exactCounts)
	}
	// 同一 TaskScope 下 Page 的 total 与 StatusCounts 合计一致。
	_, total, err := tr.Page(PageQuery{Task: exact}, 0, 2)
	if err != nil || total != exactSum {
		t.Fatalf("Page total(%d) 与 StatusCounts(%d) 不一致：%v", total, exactSum, err)
	}

	// 未选任务时零值 TaskScope 与旧版 Page 行为逐条等价（含排序与总数）。
	plain, plainTotal, err := tr.Page(PageQuery{}, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if plainTotal != 26 || len(plain) != 10 {
		t.Fatalf("无条件分页：total=%d len=%d", plainTotal, len(plain))
	}
}

func TestResolveTaskScopePrefersExactThenFallsBack(t *testing.T) {
	tr, _ := openTraffic(t)
	seedSnippetExchange(t, tr, "exact-1", "exact.example.com", "http://exact.example.com/", "7", 200, 1000, "", "")
	seedSnippetExchange(t, tr, "fallback-1", "asset.example.com", "http://asset.example.com/", "0", 500, 2000, "", "")
	seedSnippetExchange(t, tr, "out-of-window", "asset.example.com", "http://asset.example.com/", "0", 200, 9000, "", "")

	sc := tr.ResolveTaskScope(7, []string{"asset.example.com"}, 1500, 3000)
	if !sc.Active || sc.ExactTaskID != 7 {
		t.Fatalf("存在精确归属时应优先精确匹配：%+v", sc)
	}
	sc = tr.ResolveTaskScope(8, []string{"asset.example.com"}, 1500, 3000)
	if !sc.Active || sc.ExactTaskID != 0 || len(sc.Hosts) != 1 || sc.TSMin != 1500 || sc.TSMax != 3000 {
		t.Fatalf("无精确归属时应回退主机+时间窗：%+v", sc)
	}
	rows, total, err := tr.Page(PageQuery{Task: sc}, 0, 50)
	if err != nil || total != 1 || len(rows) != 1 || rows[0].ID != "fallback-1" {
		t.Fatalf("回退过滤结果不符：rows=%v total=%d err=%v", rows, total, err)
	}
	counts, err := tr.StatusCounts(sc)
	if err != nil || counts[5] != 1 || len(counts) != 1 {
		t.Fatalf("回退 status_buckets 不符：%v err=%v", counts, err)
	}
	// 无范围主机的任务不得放宽成全库。
	empty := tr.ResolveTaskScope(9, nil, 0, 0)
	rows, total, err = tr.Page(PageQuery{Task: empty}, 0, 50)
	if err != nil || total != 0 || len(rows) != 0 {
		t.Fatalf("空范围任务应返回 0 条：rows=%v total=%d err=%v", rows, total, err)
	}
}

func TestMetaByIDsNeverReturnsBodies(t *testing.T) {
	tr, _ := openTraffic(t)
	seedSnippetExchange(t, tr, "meta-1", "api.example.com", "http://api.example.com/secret", "0", 200, 1000,
		`{"user":"admin","password":"P@ssw0rd"}`, `{"token":"supersecret"}`)
	metas, err := tr.MetaByIDs([]string{"meta-1", "missing"})
	if err != nil || len(metas) != 1 {
		t.Fatalf("MetaByIDs: %v %v", metas, err)
	}
	if metas[0].ID != "meta-1" || metas[0].Status != 200 || metas[0].Host != "api.example.com" {
		t.Fatalf("元数据不符：%+v", metas[0])
	}
	req, resp, _ := tr.Get("meta-1")
	if !strings.Contains(req+resp, "supersecret") {
		t.Fatal("测试前置：正文应可通过 Get 读取")
	}
}
