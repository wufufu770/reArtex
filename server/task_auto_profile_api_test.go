package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestTaskAutoProfileAPI 钉住 AUTO-06 的创建/修改契约：
//   - 创建面：execution_depth / execution_topology 显式给值=锁定（mode=manual、
//     resolved 同值）；不给=standard/auto 起步等判定；非法值 400。
//   - 修改面：PATCH 显式覆盖翻锁定；拓扑 auto=交回解析（resolved 维持原值）。
//   - 审计：AUTO 档位真的变化写 task_auto_profile_changed（old/new/source）；
//     无变化的 PATCH 不写。
//   - 响应：创建/修改响应回显判定档（卡面 3.2 返回值要求）。
func TestTaskAutoProfileAPI(t *testing.T) {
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
	// ARCH-3.3：createTask 强制 scope；本用例测档位/评级契约，补显式企业范围。
	scopeCID := arch33HTTPScopeCompany(t, m.pg)
	injectScope := func(method, path, body string) string {
		if method != http.MethodPost || path != "/api/tasks" || body == "" || strings.Contains(body, "company_ids") {
			return body
		}
		return strings.TrimSuffix(body, "}") + fmt.Sprintf(`,"company_ids":[%d]}`, scopeCID)
	}
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		body = injectScope(method, path, body)
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	autoAudits := func(id string) int {
		t.Helper()
		var n int
		if err := m.pg.QueryRow(`SELECT count(*) FROM audit_events WHERE action='task_auto_profile_changed' AND payload::jsonb->>'task_id'=$1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// ① 默认腿：不传深度/拓扑 → standard/auto/single 起步，difficulty_mode=auto。
	code, out := do(http.MethodPost, "/api/tasks", `{"description":"auto06-plain","goal":"默认档起步"}`)
	if code != 201 {
		t.Fatalf("plain create: %d %v", code, out)
	}
	id1, _ := out["id"].(string)
	if out["execution_depth"] != db.TaskExecutionDepthStandard || out["execution_topology"] != db.TaskExecutionTopologyAuto {
		t.Fatalf("默认响应档 = %v/%v, want standard/auto", out["execution_depth"], out["execution_topology"])
	}
	if out["difficulty_mode"] != db.TaskAutoModeAuto || out["auto_fallback"] != false {
		t.Fatalf("默认判定面 = %v/%v", out["difficulty_mode"], out["auto_fallback"])
	}
	row1 := s.taskRowOf(id1)
	if row1 == nil || row1.ExecutionDepthMode != db.TaskAutoModeAuto || row1.ResolvedTopology != db.TaskResolvedTopologySingle {
		t.Fatalf("默认落库 = %+v", row1)
	}

	// ② 锁定腿：显式 deep + delegated → manual 锁定 + resolved 同值回显。
	code, out = do(http.MethodPost, "/api/tasks", `{"description":"auto06-locked","goal":"锁定档","execution_depth":"deep","execution_topology":"delegated"}`)
	if code != 201 {
		t.Fatalf("locked create: %d %v", code, out)
	}
	id2, _ := out["id"].(string)
	if out["execution_depth"] != db.TaskExecutionDepthDeep || out["execution_depth_mode"] != db.TaskAutoModeManual {
		t.Fatalf("锁定深度回显 = %v/%v", out["execution_depth"], out["execution_depth_mode"])
	}
	if out["execution_topology"] != db.TaskExecutionTopologyDelegated || out["resolved_topology"] != db.TaskResolvedTopologyDelegated {
		t.Fatalf("锁定拓扑回显 = %v/%v", out["execution_topology"], out["resolved_topology"])
	}
	row2 := s.taskRowOf(id2)
	if row2 == nil || row2.ExecutionDepthMode != db.TaskAutoModeManual || row2.DifficultyMode != db.TaskAutoModeAuto {
		t.Fatalf("锁定落库判定面 = %+v", row2)
	}

	// ③ 非法值 400（创建面）。
	if code, out := do(http.MethodPost, "/api/tasks", `{"description":"x","goal":"y","execution_depth":"exhaustive"}`); code != 400 {
		t.Fatalf("非法深度应 400: %d %v", code, out)
	}
	if code, out := do(http.MethodPost, "/api/tasks", `{"description":"x","goal":"y","execution_topology":"swarm"}`); code != 400 {
		t.Fatalf("非法拓扑应 400: %d %v", code, out)
	}

	// ④ 修改腿：PATCH 显式覆盖 → 锁定；拓扑 auto=交回解析（resolved 维持原值）。
	n0 := autoAudits(id1)
	code, out = do(http.MethodPatch, "/api/tasks/"+id1, `{"execution_depth":"quick","execution_topology":"auto"}`)
	if code != 200 {
		t.Fatalf("patch auto profile: %d %v", code, out)
	}
	if out["execution_depth"] != db.TaskExecutionDepthQuick || out["execution_depth_mode"] != db.TaskAutoModeManual {
		t.Fatalf("patch 深度回显 = %v/%v", out["execution_depth"], out["execution_depth_mode"])
	}
	row1 = s.taskRowOf(id1)
	if row1.ExecutionTopology != db.TaskExecutionTopologyAuto {
		t.Fatalf("patch 后拓扑 = %s, want auto", row1.ExecutionTopology)
	}
	if row1.ResolvedTopology != db.TaskResolvedTopologySingle {
		t.Fatalf("auto 语义下 resolved 应维持原值 single: %s", row1.ResolvedTopology)
	}
	if n1 := autoAudits(id1); n1 != n0+1 {
		t.Fatalf("AUTO 档位审计未写: %d → %d", n0, n1)
	}

	// ⑤ 无 AUTO 档位变化的 PATCH 不写该事件（只改名字）。
	n1 := autoAudits(id1)
	if code, out := do(http.MethodPatch, "/api/tasks/"+id1, `{"name":"auto06-改名"}`); code != 200 {
		t.Fatalf("rename patch: %d %v", code, out)
	}
	if n2 := autoAudits(id1); n2 != n1 {
		t.Fatalf("无关 PATCH 写了 AUTO 审计: %d → %d", n1, n2)
	}

	// ⑥ 非法值 400（修改面；尾随空格按既有惯例 TrimSpace 规范化不算非法）+
	// 重复同值 PATCH 不再追加事件。
	if code, out := do(http.MethodPatch, "/api/tasks/"+id1, `{"execution_depth":"exhaustive"}`); code != 400 {
		t.Fatalf("非法 patch 深度应 400: %d %v", code, out)
	}
	n2 := autoAudits(id1)
	if code, out := do(http.MethodPatch, "/api/tasks/"+id1, `{"execution_depth":"quick"}`); code != 200 {
		t.Fatalf("同值 patch: %d %v", code, out)
	}
	if n3 := autoAudits(id1); n3 != n2 {
		t.Fatalf("同值 PATCH 追加了审计: %d → %d", n2, n3)
	}
}
