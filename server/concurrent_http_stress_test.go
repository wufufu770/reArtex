package server

// 步骤 2 压力测试：模拟多用户并发浏览与轻量任务操作，检查无 5xx、无 panic、
// 无状态错乱；配合 -race 可捕捉 handler 层数据竞争。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestConcurrentUserHTTPStress(t *testing.T) {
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

	do := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code, rec.Body.String()
	}

	const workers, rounds = 8, 6
	errs := make(chan string, workers*rounds*4)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				// 每个 worker 建一个自己的任务，读自己的详情，再删掉（不共享写目标）。
				code, raw := do(http.MethodPost, "/api/tasks", fmt.Sprintf(`{"description":"stress-%d-%d","goal":"并发压力","company_ids":[%d]}`, w, i, scopeCID))
				if code != 201 {
					errs <- fmt.Sprintf("create %d/%d: %d %s", w, i, code, raw)
					continue
				}
				var out map[string]any
				_ = json.Unmarshal([]byte(raw), &out)
				id, _ := out["id"].(string)
				for _, path := range []string{
					"/api/tasks/" + id,
					"/api/agents",
					"/api/exploration/findings?task=" + id,
					"/api/sod/circuit",
				} {
					code, raw := do(http.MethodGet, path, "")
					if code != 200 {
						errs <- fmt.Sprintf("GET %s: %d %s", path, code, raw)
					}
				}
				code, raw = do(http.MethodDelete, "/api/tasks/"+id, "")
				if code != 200 && code != 204 {
					errs <- fmt.Sprintf("delete %s: %d %s", id, code, raw)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
