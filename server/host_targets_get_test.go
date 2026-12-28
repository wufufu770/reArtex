package server

// HOST-TARGETS-GET-1：GET /api/tasks/{id}/host-targets 回显 PUT 保存的授权集合。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTaskHostTargetsGetRoundTrip(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	scopeCID := arch33HTTPScopeCompany(t, m.pg)
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, []byte) {
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		return rec.Code, rec.Body.Bytes()
	}
	code, raw := do(http.MethodPost, "/api/tasks", fmt.Sprintf(`{"description":"host-targets-get","goal":"回显授权集合","company_ids":[%d]}`, scopeCID))
	if code != 201 {
		t.Fatalf("create: %d %s", code, raw)
	}
	var created map[string]any
	_ = json.Unmarshal(raw, &created)
	id := created["id"].(string)
	defer func() { _, _ = m.DeleteTask(id, DeleteTaskOptions{}) }()

	code, raw = do(http.MethodGet, "/api/tasks/"+id+"/host-targets", "")
	if code != 200 {
		t.Fatalf("初始 GET 应 200，实际 %d: %s", code, raw)
	}
	var initOut struct {
		Targets []string `json:"targets"`
	}
	if err := json.Unmarshal(raw, &initOut); err != nil || len(initOut.Targets) != 0 {
		t.Fatalf("初始 targets 应为空数组: %s (%v)", raw, err)
	}
	want := []string{"app:微信", "win:订单系统"}
	body, _ := json.Marshal(map[string]any{"targets": want})
	code, raw = do(http.MethodPut, "/api/tasks/"+id+"/host-targets", string(body))
	if code != 200 {
		t.Fatalf("PUT 应 200，实际 %d: %s", code, raw)
	}
	code, raw = do(http.MethodGet, "/api/tasks/"+id+"/host-targets", "")
	if code != 200 {
		t.Fatalf("PUT 后 GET 应 200，实际 %d: %s", code, raw)
	}
	var got struct {
		Targets []string `json:"targets"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Targets) != len(want) || got.Targets[0] != want[0] || got.Targets[1] != want[1] {
		t.Fatalf("回显与保存不一致: %v vs %v", got.Targets, want)
	}
	code, _ = do(http.MethodGet, "/api/tasks/999999999/host-targets", "")
	if code != 404 {
		t.Fatalf("不存在任务应 404，实际 %d", code)
	}
}
