package server

// BATCH-DELETE-1：批量删除任务与单删共用同一流水线，逐项返回成功/失败，
// 单项非法或失败不阻断其余任务；输入上限与批量控制一致。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestBatchDeleteTasksPartialSuccess(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	scopeCID := arch33HTTPScopeCompany(t, m.pg)
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, []byte) {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code, rec.Body.Bytes()
	}
	create := func(name string) string {
		t.Helper()
		code, raw := do(http.MethodPost, "/api/tasks", `{"description":"`+name+`","goal":"批量删除测试","company_ids":[`+itoa(scopeCID)+`]}`)
		if code != 201 {
			t.Fatalf("create %s: %d %s", name, code, raw)
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out["id"].(string)
	}
	ids := []string{create("bd-1"), create("bd-2"), create("bd-3")}
	for _, id := range ids {
		t.Cleanup(func() { _, _ = m.DeleteTask(id, DeleteTaskOptions{}) })
	}

	body, _ := json.Marshal(map[string]any{
		"task_ids":        []string{ids[0], "not-a-number", ids[1], ids[2]},
		"delete_assets":   false,
		"delete_findings": false,
	})
	code, raw := do(http.MethodPost, "/api/tasks/delete/batch", string(body))
	if code != 200 {
		t.Fatalf("batch delete 期望 200，实际 %d: %s", code, raw)
	}
	var out struct {
		Items []struct {
			ID     string            `json:"id"`
			OK     bool              `json:"ok"`
			Error  string            `json:"error"`
			Result *DeleteTaskResult `json:"result"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 4 {
		t.Fatalf("items 长度应为 4（含非法项），实际 %d: %s", len(out.Items), raw)
	}
	okCount, errCount := 0, 0
	for _, it := range out.Items {
		if it.OK {
			okCount++
			if it.Result == nil || it.Result.Deleted != it.ID {
				t.Fatalf("成功项 %s 缺删除结果: %+v", it.ID, it.Result)
			}
		} else {
			errCount++
			if it.Error == "" {
				t.Fatalf("失败项 %s 缺错误文案", it.ID)
			}
		}
	}
	if okCount != 3 || errCount != 1 {
		t.Fatalf("期望 3 成功 1 失败，实际 %d/%d: %s", okCount, errCount, raw)
	}
	// 成功删除的任务 DB 行不再存在（与单删同口径）。
	numID, err := strconv.ParseInt(ids[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := m.pg.GetTask(numID)
	if err != nil || stored != nil {
		t.Fatalf("批量删除后任务 %s 仍存在: %v", ids[0], err)
	}

	// 空列表与重复 id 口径：空 → 400；重复 id 归一（第二项会报 task not found）。
	code, _ = do(http.MethodPost, "/api/tasks/delete/batch", `{"task_ids":[]}`)
	if code != 400 {
		t.Fatalf("空 task_ids 应 400，实际 %d", code)
	}
}
