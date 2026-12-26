package db

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// CARD-03：llm_usage 索引存在且与新谓词数值完全等价（含 NULL/空 task_id 边界）。
func TestLLMUsageIndexesAndPredicateParity(t *testing.T) {
	d := openTestDB(t)
	wantIdx := []string{
		"idx_llm_usage_ts", "idx_llm_usage_task_ts",
		"idx_llm_usage_prof_ts", "idx_llm_usage_work_ts",
	}
	rows, err := d.Query(`SELECT indexname FROM pg_indexes WHERE tablename='llm_usage'`)
	if err != nil {
		t.Skipf("llm_usage 不可用: %v", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		have[name] = true
	}
	rows.Close()
	for _, name := range wantIdx {
		if !have[name] {
			t.Fatalf("缺少 CARD-03 索引 %s（现有 %v）", name, have)
		}
	}

	const taskKey = "card03-parity-task"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, taskKey) })
	// NULL task_id / 空串 / 目标任务三态，核对新谓词与旧 COALESCE 口径逐位一致。
	for _, u := range []*LLMUsage{
		{TaskID: taskKey, Worker: "worker", Model: "m1", ProfileName: "p1", InputTokens: 1000, OutputTokens: 200, CacheRead: 300, Status: "ok"},
		{TaskID: taskKey, Worker: "judge", Model: "m2", ProfileName: "p2", InputTokens: 500, OutputTokens: 100, Status: "ok"},
		{TaskID: "", Worker: "worker", Model: "m3", InputTokens: 777, Status: "ok"},
		{Worker: "worker", Model: "m4", InputTokens: 888, Status: "ok"}, // NULL task_id
	} {
		if err := d.InsertLLMUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	var wantTotal int64
	if err := d.QueryRow(`SELECT COALESCE(SUM(input_tokens),0)+COALESCE(SUM(output_tokens),0)
FROM llm_usage WHERE COALESCE(task_id,'')=$1`, taskKey).Scan(&wantTotal); err != nil {
		t.Fatal(err)
	}
	gotTotal, err := d.TotalTokensForTask(taskKey)
	if err != nil || gotTotal != wantTotal {
		t.Fatalf("TotalTokensForTask 口径漂移: got=%d want=%d err=%v", gotTotal, wantTotal, err)
	}
	var wantCalls int64
	if err := d.QueryRow(`SELECT count(*) FROM llm_usage WHERE COALESCE(task_id,'')=$1`, taskKey).Scan(&wantCalls); err != nil {
		t.Fatal(err)
	}
	share, err := d.CacheShareByTask(taskKey)
	if err != nil || share.Calls != wantCalls {
		t.Fatalf("CacheShareByTask 口径漂移: got=%+v want calls=%d err=%v", share, wantCalls, err)
	}
	byModel, err := d.TokenByModel(taskKey)
	if err != nil || len(byModel) != 2 {
		t.Fatalf("TokenByModel 口径漂移: rows=%+v err=%v", byModel, err)
	}

	// 规划器可用性证明：谓词 (task_id, ts) 可命中 idx_llm_usage_task_ts。
	tx, err := d.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`SET LOCAL enable_seqscan=off`); err != nil {
		t.Fatal(err)
	}
	var planJSON []byte
	if err := tx.QueryRowContext(context.Background(), `EXPLAIN (FORMAT JSON)
SELECT count(*) FROM llm_usage WHERE task_id=$1 AND ts >= now() - interval '7 days'`, taskKey).Scan(&planJSON); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(planJSON), "idx_llm_usage_task_ts") {
		var parsed any
		_ = json.Unmarshal(planJSON, &parsed)
		t.Fatalf("(task_id, ts) 谓词未命中 idx_llm_usage_task_ts: %s", planJSON)
	}
}
