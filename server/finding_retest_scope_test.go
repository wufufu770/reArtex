package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// C-02 收尾（0.15.125）：发现列表按 finding 所属任务的执行画像现算「建议复测」。
// easy → key_only（只标 critical）；手动覆盖 super_heavy 后全标——覆盖立即生效，
// 不缓存快照；改回跟随难度/改难度也即时刻生效。只标记不拦截：响应里出现标记
// 不改变人工复测的可用性。
func TestFindingsRetestScopeSuggestion(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code >= 400 && out["error"] == nil {
			out["error"] = strings.TrimSpace(rec.Body.String())
		}
		return rec.Code, out
	}

	easy := "easy"
	created, err := m.CreateTaskWithOptions("c02-retest-scope", "复测范围", db.TaskCreateOptions{Difficulty: &easy})
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(created.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	evidence := "HTTP/1.1 500 Internal Server Error，响应体回显了注入语句的执行结果。"
	fcrit, err := m.pg.AddFinding(taskID, 0, "sqli", "严重注入", db.SeverityCritical, "可验证注入", evidence, "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	fmed, err := m.pg.AddFinding(taskID, 0, "misconfig", "中危配置项", db.SeverityMedium, "配置缺陷", evidence, "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.DeleteFinding(fcrit)
		_, _ = m.pg.DeleteFinding(fmed)
	})

	// severity→id 的取回器：分页响应 items 里按 finding id 找 retest_suggested。
	suggested := func() (bool, bool) {
		t.Helper()
		code, out := do(http.MethodGet, "/api/exploration/findings?task_id="+created.ID+"&page=1&limit=20", "")
		if code != 200 {
			t.Fatalf("列表应 200：%d %v", code, out)
		}
		items, _ := out["items"].([]any)
		get := func(fid int64) bool {
			for _, it := range items {
				row, _ := it.(map[string]any)
				if row == nil {
					continue
				}
				if idf, _ := row["finding_id"].(string); idf == strconv.FormatInt(fid, 10) {
					v, _ := row["retest_suggested"].(bool)
					return v
				}
			}
			t.Fatalf("列表缺 finding %d：%v", fid, out)
			return false
		}
		return get(fcrit), get(fmed)
	}

	// ① easy（不覆盖模式）→ key_only：critical 标，medium 不标。
	if crit, med := suggested(); !crit || med {
		t.Fatalf("easy/key_only：critical 应标 true、medium 应标 false，得到 crit=%v med=%v", crit, med)
	}

	// ② 手动覆盖 super_heavy（all）：两个都标——覆盖立即生效。
	if code, out := do(http.MethodPatch, "/api/tasks/"+created.ID, `{"task_execution_mode":"super_heavy"}`); code != 200 {
		t.Fatalf("PATCH execution_mode 应 200：%d %v", code, out)
	}
	if crit, med := suggested(); !crit || !med {
		t.Fatalf("super_heavy/all：两个都应标 true，得到 crit=%v med=%v", crit, med)
	}

	// ③ 改回空（跟随难度 easy）：恢复 key_only 口径。
	if code, out := do(http.MethodPatch, "/api/tasks/"+created.ID, `{"task_execution_mode":""}`); code != 200 {
		t.Fatalf("PATCH execution_mode 清空应 200：%d %v", code, out)
	}
	if crit, med := suggested(); !crit || med {
		t.Fatalf("改回跟随难度：critical 应标、medium 应不标，得到 crit=%v med=%v", crit, med)
	}

	// ④ 难度改 expert（不覆盖模式）→ super_heavy/all：两个都标——改难度即时刻生效。
	if code, out := do(http.MethodPatch, "/api/tasks/"+created.ID, `{"task_difficulty":"expert"}`); code != 200 {
		t.Fatalf("PATCH task_difficulty 应 200：%d %v", code, out)
	}
	if crit, med := suggested(); !crit || !med {
		t.Fatalf("expert/super_heavy：两个都应标 true，得到 crit=%v med=%v", crit, med)
	}
}
