package server

// G-01（0.15.186）：度量以 llm_usage 为准——/api/llm/records/stats 的来源从
// 门控调试录制 llm_records 切到常开账本。本测试钉死来源切换：llm_records 里
// 的行不得进统计，llm_usage 的行必须进（成功与失败都计量）。

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestLLMStatsSourcesUsageLedger(t *testing.T) {
	s, pg := taskHallTestServer(t)
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func() map[string]any {
		t.Helper()
		r := httptest.NewRequest("GET", "/api/llm/records/stats", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("stats 应 200: %d %s", w.Code, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	before := do()
	baseCalls := int64(before["total_calls"].(float64))
	baseInput := int64(before["input_tokens"].(float64))

	// 门控调试行：大额 token，若被统计进来说明来源切错了。
	if _, err := pg.Exec(`INSERT INTO llm_records(session_id, model, task_id, worker, input_tokens, output_tokens, cache_read, status)
		VALUES ('llmstats-fix','m','llmstats-fix','worker',100000,1,1,'ok')`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM llm_records WHERE session_id='llmstats-fix'`) })

	// 常开账本两行：一行命中缓存 + 一行失败（失败也计量）。profile 唯一定位清理。
	prof := "llmstats-test-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	for _, u := range []db.LLMUsage{
		{TaskID: "llmstats-fix", Model: "m", ProfileName: prof, Worker: "worker", InputTokens: 100, CacheRead: 60, Status: "ok"},
		{TaskID: "llmstats-fix", Model: "m", ProfileName: prof, Worker: "worker", InputTokens: 40, Status: "error", OutputTokens: 2},
	} {
		if err := pg.InsertLLMUsage(&u); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, prof) })

	after := do()
	if got := int64(after["total_calls"].(float64)); got != baseCalls+2 {
		t.Fatalf("调用量应恰好 +2（llm_records 行不计）: %d → %d", baseCalls, got)
	}
	if got := int64(after["input_tokens"].(float64)); got != baseInput+140 {
		t.Fatalf("input 应恰好 +140（llm_records 的 100000 不计）: %d → %d", baseInput, got)
	}
	// 来源与派生度量字段（G-01 新增 shared_read_*）
	if src, _ := after["source"].(string); src == "" {
		t.Fatal("stats 应声明来源")
	}
	if _, ok := after["shared_read_ratio"]; !ok {
		t.Fatal("缺 G-01 派生度量 shared_read_ratio")
	}
	// 调试口径标注：llm_records 列表带 debug_only
	r := httptest.NewRequest("GET", "/api/llm/records?page=0&size=1", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("records 列表应 200: %d", w.Code)
	}
	var list map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if _, ok := list["debug_only"]; !ok {
		t.Fatal("llm_records 列表应带 debug_only 标注")
	}
}
