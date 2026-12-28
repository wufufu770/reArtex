package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// B-1 红断言：agent 工具面不得以模型入参自选企业 scope / 自确认唯一企业快照，
// 不得借他人任务继承企业 scope；list_companies 只枚举当前任务已授权企业。
func TestB1SpawnTaskRejectsModelSuppliedScopeAndForeignSources(t *testing.T) {
	s, pg := taskHallTestServer(t)
	cidA := testCompanyScope(t, pg)
	cidB := testCompanyScope(t, pg)
	caller := drainTestTaskWithScope(t, s, "B-1 调用方任务", cidA)
	foreign := drainTestTaskWithScope(t, s, "B-1 他企业任务", cidB)

	ctx := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: taskIDNum(t, caller.ID)}), "auto")
	spawn := s.toolSpawnTask()
	call := func(in map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(in)
		r, err := spawn.Call(ctx, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.Flatten()
	}
	base := map[string]any{"goal": "B-1 派生目标", "description": "B-1 派生"}

	// ① 模型自报 company_ids / confirm_company_scope 一律拒绝（schema 容忍未知字段）。
	for _, extra := range []map[string]any{
		{"company_ids": []int64{cidB}},
		{"confirm_company_scope": true},
	} {
		in := map[string]any{}
		for k, v := range base {
			in[k] = v
		}
		for k, v := range extra {
			in[k] = v
		}
		if out := call(in); !strings.Contains(out, "不接受模型自报") {
			t.Fatalf("应拒绝模型自报企业 scope: %s", out)
		}
	}
	// ② source_task_ids 借他企业任务继承 scope 必须拒绝。
	in := map[string]any{}
	for k, v := range base {
		in[k] = v
	}
	in["source_task_ids"] = []string{foreign.ID}
	if out := call(in); !strings.Contains(out, "超出调用方授权范围") {
		t.Fatalf("应拒绝跨企业 scope 继承: %s", out)
	}
	// ③ 合法同企业来源应通过。
	in["source_task_ids"] = []string{caller.ID}
	if out := call(in); !strings.Contains(out, "task created") {
		t.Fatalf("同企业来源派生应通过: %s", out)
	}
}
