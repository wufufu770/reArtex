package server

// H-10 三门接线钉证（server 侧）：propose_task_escalation 每次提交附带
// agent.ShouldSpawn 的 advisory 裁决（payload 的 spawn_gate/spawn_gate_verdict
// + govRecord 留痕），**永不阻断提交**；人工 approve 不受三门约束（人工决策
// 高于确定性门，卡面验收 2 后半）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func gateEscalationDecide(t *testing.T, s *Server, id int64, action string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/task-escalations/{id}/decide", s.taskEscalationDecide)
	req := httptest.NewRequest("POST", "/api/task-escalations/"+strconv.FormatInt(id, 10)+"/decide",
		strings.NewReader(`{"action":"`+action+`"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// escalationIDBaseline 取提议表当前最大 id（共享库基线：本测试只认自己新建的）。
func escalationIDBaseline(t *testing.T, pg *db.DB) int64 {
	t.Helper()
	var baseline int64
	if err := pg.QueryRow(`SELECT COALESCE(MAX(id),0) FROM task_escalation_proposals`).Scan(&baseline); err != nil {
		t.Fatal(err)
	}
	return baseline
}

// TestEscalationSpawnGateAdvisory：三门裁决随提议留痕且不阻断；人工批准路径
// 在「门成立」的提议上照常建任务（不受门约束）。
func TestEscalationSpawnGateAdvisory(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = testCompanyScope(t, pg) // 人工批准按唯一企业快照归属（P1-7 fail-closed）
	tool := s.toolProposeTaskEscalation()
	baseline := escalationIDBaseline(t, pg) // H-3 修正：全量回归里其它测试会留 pending 残留，只认 id>baseline 的新提议

	// ① needs_isolated_verify=true ⇒ advisory 裁决 = independent_verify 允许派生。
	res, err := tool.Call(context.Background(), json.RawMessage(`{
		"description":"veto 复核专项",
		"goal":"对主循环结论做与主循环隔离的独立复核",
		"needs_isolated_verify":true
	}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "submitted") {
		t.Fatalf("门成立也不得阻断提交: %s", resultText(res))
	}
	p := gateProposal(t, pg, baseline)
	if got := payloadStr(p.Payload, "spawn_gate"); got != "independent_verify" {
		t.Fatalf("payload.spawn_gate = %q, want independent_verify", got)
	}
	if verdict := payloadStr(p.Payload, "spawn_gate_verdict"); !strings.Contains(verdict, "subagent_gate[independent_verify] 允许派生") {
		t.Fatalf("payload.spawn_gate_verdict 应为允许派生裁决: %q", verdict)
	}

	// 人工批准照常通过（门不约束人工路径）→ 提议转任务。
	if rec := gateEscalationDecide(t, s, p.ID, "approve"); rec.Code != 200 {
		t.Fatalf("门成立的提议人工批准应照常通过: %d %s", rec.Code, rec.Body.String())
	}

	// ② 未声明任何门信号 ⇒ 裁决 = 三门均不成立（advisory），提交照常成功。
	res, err = tool.Call(context.Background(), json.RawMessage(`{
		"description":"常规专项",
		"goal":"单循环内排队即可完成的常规工作"
	}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "submitted") {
		t.Fatalf("三门不成立同样只留痕不阻断: %s", resultText(res))
	}
	p2 := gateProposal(t, pg, baseline) // 上一张已 approve 出 pending，本测试剩余新增只有这张
	if got := payloadStr(p2.Payload, "spawn_gate"); got != "" {
		t.Fatalf("未声明信号时 spawn_gate 应为空: %q", got)
	}
	verdict := payloadStr(p2.Payload, "spawn_gate_verdict")
	if !strings.Contains(verdict, "subagent_gate[none] 不派生") || !strings.Contains(verdict, "三门均不成立") {
		t.Fatalf("不派生裁决应留痕（门名 none + 三门均不成立）: %q", verdict)
	}
	if payloadStr(p2.Payload, "description") != "常规专项" {
		t.Fatalf("payload 应保留原始 spawn 参数（重放不受影响）")
	}
}

// gateProposal 取本测试基线之后新增的唯一 pending 提议（全量回归里其它测试
// 会留 pending 残留——共享库，按 id>baseline 过滤）。
func gateProposal(t *testing.T, pg *db.DB, baseline int64) *db.TaskEscalationProposal {
	t.Helper()
	items, err := pg.ListTaskEscalationProposals("pending", 100)
	if err != nil {
		t.Fatal(err)
	}
	var mine *db.TaskEscalationProposal
	for _, it := range items {
		if it.ID > baseline {
			if mine != nil {
				t.Fatalf("本测试应恰好新增 1 张 pending 提议, got ≥2（id=%d,%d…）", mine.ID, it.ID)
			}
			mine = it
		}
	}
	if mine == nil {
		t.Fatalf("本测试的新提议不在 pending 列表（共 %d 张残留）", len(items))
	}
	p, err := pg.GetTaskEscalationProposal(mine.ID)
	if err != nil || p == nil {
		t.Fatalf("读提议失败: %v", err)
	}
	return p
}

// payloadStr 从提议 payload JSON 里取字符串字段。
func payloadStr(payload []byte, key string) string {
	m := map[string]any{}
	_ = json.Unmarshal(payload, &m)
	v, _ := m[key].(string)
	return v
}
