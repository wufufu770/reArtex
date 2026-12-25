package traffic

// TF-5 FTS5 真实索引 + SuggestSteps 渐进收敛回归：
// ftsFilter 必须产出限定的 ex_fts.rowid 条件（不能在 JOIN 中报歧义），
// 正文关键词命中必须给候选加 10 分并体现在 reason/score 中；
// FTS 查询失败必须向上传播，不得静默伪装成零命中。

import (
	"encoding/json"
	"strings"
	"testing"
)

const fixAFTSKeyword = "secretmarker123"

// seedFTSExchange 插入一条 exchanges + exchange_bodies + ex_fts（真实 FTS5 trigram 索引），
// 返回 exchanges.rowid，确保三张表按 rowid 对齐。
func seedFTSExchange(t *testing.T, tr *Traffic, id string, ts int64, status int, bodyText string) int64 {
	t.Helper()
	url := "https://fts.example.test/112233/445566?k=999"
	res, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id,egress_decision)
VALUES(?,?,?,?,?,?,?,?,?,?,'',0,'')`,
		id, ts, "fts.example.test", "GET", "/112233/445566", url, status, "text/plain", 0, len(bodyText))
	if err != nil {
		t.Fatal(err)
	}
	rowid, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,req_body,resp_head,resp_body) VALUES(?,'GET / HTTP/1.1','',?,?)`,
		id, "HTTP/1.1 200 OK\n", []byte(bodyText)); err != nil {
		t.Fatal(err)
	}
	indexed := strings.Join([]string{url, "GET /112233/445566?k=999 HTTP/1.1\n", "", "HTTP/1.1 200 OK\n", bodyText}, "\n")
	if _, err := tr.DB().Exec(`INSERT INTO ex_fts(rowid,content) VALUES(?,?)`, rowid, indexed); err != nil {
		t.Fatal(err)
	}
	return rowid
}

func fixARepro() json.RawMessage {
	// 路径/query 段都是纯数字（被 suggestVarSegRe 跳过），唯一可搜索词是 proves 中的
	// 正文关键词；两条候选元数据完全一致，只有真实 FTS5 命中能把分数拉开 > 歧义带。
	return json.RawMessage(`{"entry_point":"https://fts.example.test/112233/445566?k=999","steps":[
		{"request":"GET /112233/445566?k=999 HTTP/1.1\r\nHost: fts.example.test","response":"HTTP/1.1 200 OK","expected":"200 ok","proves":"` + fixAFTSKeyword + `"}
	]}`)
}

func TestFTS5SuggestStepsBodyKeywordBoost(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	if !tr.fts {
		t.Fatal("当前 SQLite 驱动未启用 FTS5，无法做真实索引回归")
	}

	seedFTSExchange(t, tr, "fts-hit", 100, 200, "response body carries "+fixAFTSKeyword+" here")
	seedFTSExchange(t, tr, "fts-miss", 200, 200, "response body carries nothing relevant")

	cond, arg, ok := tr.ftsFilter(fixAFTSKeyword)
	if !ok || !strings.HasPrefix(cond, "ex_fts.rowid IN (") || arg != `"`+fixAFTSKeyword+`"` {
		t.Fatalf("ftsFilter 应产出限定的 ex_fts.rowid 条件，得到 %q %v %t", cond, arg, ok)
	}

	// JOIN 场景下 ftsHitsForTerm 不得因歧义 rowid 失败/静默返回零命中。
	hits, err := tr.ftsHitsForTerm([]string{"fts-hit", "fts-miss"}, fixAFTSKeyword)
	if err != nil {
		t.Fatalf("ftsHitsForTerm 失败: %v", err)
	}
	if len(hits) != 1 || !hits["fts-hit"] {
		t.Fatalf("FTS 应只命中含关键词的正文，得到 %+v", hits)
	}

	// Page 的 Query / Body 两条 FTS 路径也必须正常工作（JOIN ex_fts）。
	for _, q := range []PageQuery{
		{Query: fixAFTSKeyword, RespMin: -1, RespMax: -1},
		{Body: fixAFTSKeyword, RespMin: -1, RespMax: -1},
	} {
		rows, total, err := tr.Page(q, 0, 10)
		if err != nil {
			t.Fatalf("Page(%+v) 失败: %v", q, err)
		}
		if total != 1 || len(rows) != 1 || rows[0].ID != "fts-hit" {
			t.Fatalf("Page(%+v) 应只返回 fts-hit，得到 total=%d rows=%+v", q, total, rows)
		}
	}
	rows, err := tr.query("fts.example.test", "", fixAFTSKeyword, 0, 10)
	if err != nil || len(rows) != 1 || rows[0].ID != "fts-hit" {
		t.Fatalf("query(bodyContains) 应只返回 fts-hit，得到 %+v %v", rows, err)
	}

	// 关键回归：正文关键词命中加分，使原本同分的歧义候选收敛到 fts-hit。
	got, err := tr.SuggestSteps([]string{"fts-hit", "fts-miss"}, fixARepro(), 5)
	if err != nil {
		t.Fatalf("SuggestSteps 失败: %v", err)
	}
	if len(got) != 1 || got[0].ExchangeID != "fts-hit" {
		t.Fatalf("正文关键词命中应使 fts-hit 胜出，得到 %+v", got)
	}
	if !strings.Contains(got[0].Reason, "正文关键词命中") || got[0].Score < suggestMinScore+10 {
		t.Fatalf("候选应带正文关键词命中加分（≥%v），得到 %+v", suggestMinScore+10, got[0])
	}

	// FTS 查询失败不得被静默吞掉。
	if _, err := tr.DB().Exec(`DROP TABLE ex_fts`); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.SuggestSteps([]string{"fts-hit", "fts-miss"}, fixARepro(), 5); err == nil {
		t.Fatal("FTS 表缺失时 SuggestSteps 必须返回错误，不得静默返回零命中")
	}
}

func TestSuggestParseHTTPRequestSkipsLeadingBlankLines(t *testing.T) {
	method, path, query, ok := suggestParseHTTPRequest("\r\n\r\nGET /api/orders/42?debug=1 HTTP/1.1\r\nHost: fts.example.test")
	if !ok || method != "GET" || path != "/api/orders/42" || query != "debug=1" {
		t.Fatalf("应跳过前置空行解析请求行，得到 (%q,%q,%q,%t)", method, path, query, ok)
	}
	if _, _, _, ok := suggestParseHTTPRequest("\r\n\r\ncurl https://fts.example.test"); ok {
		t.Fatal("前置空行后的非 HTTP 命令仍须判非 HTTP")
	}
}
