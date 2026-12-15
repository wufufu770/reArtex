package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// TestReseedExistingDBPromptsAndToolDescriptions 验证 0.18.52/0.18.53 落地的提示词与
// 探索工具描述纠偏在【存量库】上真正生效：
//   - 存量库已有旧版 planner/goals 提示词，且旧 reseed flag 已为 true；
//   - 存量库已有旧描述的探索工具行（且带用户自定义绑定/禁用态），旧 refresh flag 已为 true；
//   - 触发新版本 flag 对应的 reseed/refresh 路径后：提示词切到代码默认（旧版本留历史）、
//     5 个探索工具描述刷成代码默认、用户绑定与 enabled 不改；
//   - 非白名单工具的自定义描述不被全量覆盖；
//   - 新 flag 置 true 后再次调用幂等（不重复追加版本）。
func TestReseedExistingDBPromptsAndToolDescriptions(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("open test postgres: %v", err)
	}

	flags := []string{
		"planner_prompt_compact_realistic_v2", // 旧 flag
		"goals_prompt_constraint_step_v1",     // 旧 flag
		"tool_schema_refresh_v8_spawn_task_category",
		"planner_prompt_compact_realistic_v3", // 新 flag
		"goals_prompt_constraint_step_v2",     // 新 flag
		"tool_schema_refresh_v9_exploration_desc",
	}
	type settingSnap struct {
		val string
		ok  bool
	}
	oldSettings := map[string]settingSnap{}
	for _, k := range flags {
		v, ok, err := pg.GetSetting(k)
		if err != nil {
			pg.Close()
			t.Fatalf("read setting %s: %v", k, err)
		}
		oldSettings[k] = settingSnap{v, ok}
	}
	beforeTools, err := pg.ListTools()
	if err != nil {
		pg.Close()
		t.Fatalf("list tools: %v", err)
	}
	beforeByKey := map[string]*db.Tool{}
	for _, tl := range beforeTools {
		beforeByKey[tl.Key] = tl
	}

	planner, err := pg.GetAgentByKey("planner")
	if err != nil || planner == nil {
		pg.Close()
		t.Fatalf("planner agent missing: %v", err)
	}
	goals, err := pg.GetAgentByKey("goals")
	if err != nil || goals == nil {
		pg.Close()
		t.Fatalf("goals agent missing: %v", err)
	}
	// 记录提示词基线，用例结束清理本用例追加的版本/恢复当前指针。
	type promptSnap struct {
		maxID   int64
		current sql.NullInt64
	}
	snapPrompt := func(agentID int64) promptSnap {
		var s promptSnap
		if err := pg.QueryRow(`SELECT COALESCE(max(id),0) FROM agent_prompts WHERE agent_id=$1`, agentID).Scan(&s.maxID); err != nil {
			t.Fatalf("snapshot prompt max id: %v", err)
		}
		if err := pg.QueryRow(`SELECT current_prompt_id FROM agents WHERE id=$1`, agentID).Scan(&s.current); err != nil {
			t.Fatalf("snapshot current_prompt_id: %v", err)
		}
		return s
	}
	plannerPromptSnap := snapPrompt(planner.ID)
	goalsPromptSnap := snapPrompt(goals.ID)

	explorationTools := []string{"graph_overview", "list_findings", "list_facts", "node_detail", "expand_digest"}
	const customControlTool = "record_fact"
	seeds := map[string]agent.ToolSeed{}
	for _, sd := range agent.BuiltinToolSeeds() {
		seeds[sd.Key] = sd
	}
	for _, k := range append(append([]string{}, explorationTools...), customControlTool) {
		if _, ok := seeds[k]; !ok {
			pg.Close()
			t.Fatalf("BuiltinToolSeeds 缺少 %s", k)
		}
	}

	// 清理：恢复提示词版本/指针、settings、工具行，然后关库。
	t.Cleanup(func() {
		for _, k := range flags {
			if snap := oldSettings[k]; snap.ok {
				_ = pg.SetSetting(k, snap.val)
			} else {
				_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, k)
			}
		}
		for _, tl := range beforeTools {
			_ = pg.UpdateTool(tl.Key, tl.Description, tl.Schema, mustJSON(tl.Agents), tl.Enabled)
		}
		for _, k := range append(append([]string{}, explorationTools...), customControlTool) {
			if _, existed := beforeByKey[k]; !existed {
				_, _ = pg.Exec(`DELETE FROM tools WHERE key=$1`, k)
			}
		}
		for _, ps := range []struct {
			id   int64
			snap promptSnap
		}{{planner.ID, plannerPromptSnap}, {goals.ID, goalsPromptSnap}} {
			_, _ = pg.Exec(`DELETE FROM agent_prompts WHERE agent_id=$1 AND id>$2`, ps.id, ps.snap.maxID)
			if ps.snap.current.Valid {
				_, _ = pg.Exec(`UPDATE agents SET current_prompt_id=$1 WHERE id=$2`, ps.snap.current.Int64, ps.id)
			} else {
				_, _ = pg.Exec(`UPDATE agents SET current_prompt_id=NULL WHERE id=$1`, ps.id)
			}
		}
		pg.Close()
	})

	// ---------- 构造存量形态 ----------
	// 1) 旧版 planner/goals 提示词 + 旧 flag 已置 true，新 flag 不存在。
	const oldPlannerPrompt = "OLD PLANNER PROMPT (pre-0.18.53 contract)"
	const oldGoalsPrompt = "OLD GOALS PROMPT (pre-0.18.52 no acceptance section)"
	if _, err := pg.SavePrompt(planner.ID, oldPlannerPrompt, "旧版", "user"); err != nil {
		t.Fatalf("write old planner prompt: %v", err)
	}
	if _, err := pg.SavePrompt(goals.ID, oldGoalsPrompt, "旧版", "user"); err != nil {
		t.Fatalf("write old goals prompt: %v", err)
	}
	for _, k := range []string{
		"planner_prompt_compact_realistic_v2",
		"goals_prompt_constraint_step_v1",
		"tool_schema_refresh_v8_spawn_task_category",
	} {
		if err := pg.SetSetting(k, "true"); err != nil {
			t.Fatalf("set old flag %s: %v", k, err)
		}
	}
	for _, k := range []string{
		"planner_prompt_compact_realistic_v3",
		"goals_prompt_constraint_step_v2",
		"tool_schema_refresh_v9_exploration_desc",
	} {
		if _, err := pg.Exec(`DELETE FROM settings WHERE key=$1`, k); err != nil {
			t.Fatalf("clear new flag %s: %v", k, err)
		}
	}

	// 2) 5 个探索工具旧描述 + 用户自定义绑定 + enabled=false；再加一个非白名单对照工具。
	oldSchema := json.RawMessage(`{"type":"object","properties":{"stale":{"type":"string"}}}`)
	userAgents := json.RawMessage(`["custom-agent-a","custom-agent-b"]`)
	for _, k := range explorationTools {
		if err := pg.SeedTool(k, "OLD DESC "+k, oldSchema, mustJSON([]string{"worker"})); err != nil {
			t.Fatalf("seed old tool %s: %v", k, err)
		}
		if err := pg.UpdateTool(k, "OLD DESC "+k, oldSchema, userAgents, false); err != nil {
			t.Fatalf("set old tool %s: %v", k, err)
		}
	}
	const customDesc = "USER CUSTOM DESCRIPTION — 非白名单工具不得被覆盖"
	if err := pg.SeedTool(customControlTool, customDesc, oldSchema, mustJSON([]string{"worker"})); err != nil {
		t.Fatalf("seed custom control tool: %v", err)
	}
	if err := pg.UpdateTool(customControlTool, customDesc, oldSchema, json.RawMessage(`["worker"]`), true); err != nil {
		t.Fatalf("set custom control tool: %v", err)
	}

	// ---------- 触发服务启动时的 reseed / refresh 路径 ----------
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{ctx: ctx, m: &Manager{pg: pg, dir: t.TempDir(), tasks: map[string]*Task{}},
		chatBusy: map[string]bool{}, chatCancel: map[string]context.CancelCauseFunc{}}
	s.reseedPlannerPrompt()
	s.reseedGoalsPrompt()
	s.refreshBuiltinToolSchemas()

	// ---------- 断言：提示词切到代码默认，旧版本仍在历史 ----------
	builtins := agent.BuiltinPromptSeeds()
	for _, tc := range []struct {
		key  string
		ag   *db.Agent
		old  string
		want string
	}{
		{"planner", planner, oldPlannerPrompt, builtins["planner"]},
		{"goals", goals, oldGoalsPrompt, builtins["goals"]},
	} {
		cur, err := pg.CurrentPrompt(tc.ag.ID)
		if err != nil {
			t.Fatalf("%s CurrentPrompt: %v", tc.key, err)
		}
		if cur != tc.want {
			t.Errorf("%s 当前提示词未刷成代码默认（len got %d want %d）", tc.key, len(cur), len(tc.want))
		}
		vers, err := pg.ListPromptVersions(tc.ag.ID)
		if err != nil {
			t.Fatalf("%s ListPromptVersions: %v", tc.key, err)
		}
		foundOld := false
		for _, v := range vers {
			if v.Template == tc.old {
				foundOld = true
			}
		}
		if !foundOld {
			t.Errorf("%s 旧版提示词未保留在历史版本中", tc.key)
		}
		if len(vers) < 2 {
			t.Errorf("%s 应至少有两个版本（旧版 + 新默认），got %d", tc.key, len(vers))
		}
	}

	// ---------- 断言：5 个探索工具描述/schema 刷成代码默认，绑定与 enabled 不变 ----------
	for _, k := range explorationTools {
		got, err := pg.GetTool(k)
		if err != nil || got == nil {
			t.Fatalf("get tool %s: %v", k, err)
		}
		sd := seeds[k]
		if got.Description != sd.Desc {
			t.Errorf("%s 描述未刷成代码默认（got %q... want %q...）", k, truncate(got.Description, 60), truncate(sd.Desc, 60))
		}
		if !jsonEqual(t, got.Schema, mustJSON(sd.Schema)) {
			t.Errorf("%s schema 未刷成代码默认（got %s）", k, string(got.Schema))
		}
		if !reflect.DeepEqual(got.Agents, []string{"custom-agent-a", "custom-agent-b"}) {
			t.Errorf("%s 用户绑定被改动：got %v", k, got.Agents)
		}
		if got.Enabled {
			t.Errorf("%s enabled 被改动：got true want false", k)
		}
	}

	// ---------- 断言：非白名单工具的自定义描述保持原样 ----------
	ctrl, err := pg.GetTool(customControlTool)
	if err != nil || ctrl == nil {
		t.Fatalf("get control tool: %v", err)
	}
	if ctrl.Description != customDesc {
		t.Errorf("非白名单工具 %s 描述被全量刷新覆盖：got %q", customControlTool, ctrl.Description)
	}

	// ---------- 断言：新 flag 已 true，再次调用不重复追加版本（幂等） ----------
	for _, k := range []string{
		"planner_prompt_compact_realistic_v3",
		"goals_prompt_constraint_step_v2",
		"tool_schema_refresh_v9_exploration_desc",
	} {
		v, ok, err := pg.GetSetting(k)
		if err != nil || !ok || v != "true" {
			t.Errorf("新 flag %s 未落 true：v=%q ok=%v err=%v", k, v, ok, err)
		}
	}
	plannerVersBefore, _ := pg.ListPromptVersions(planner.ID)
	goalsVersBefore, _ := pg.ListPromptVersions(goals.ID)
	s.reseedPlannerPrompt()
	s.reseedGoalsPrompt()
	s.refreshBuiltinToolSchemas()
	plannerVersAfter, _ := pg.ListPromptVersions(planner.ID)
	goalsVersAfter, _ := pg.ListPromptVersions(goals.ID)
	if len(plannerVersAfter) != len(plannerVersBefore) {
		t.Errorf("planner 重复调用后版本数变化：%d -> %d", len(plannerVersBefore), len(plannerVersAfter))
	}
	if len(goalsVersAfter) != len(goalsVersBefore) {
		t.Errorf("goals 重复调用后版本数变化：%d -> %d", len(goalsVersBefore), len(goalsVersAfter))
	}
}

func jsonEqual(t *testing.T, raw json.RawMessage, want json.RawMessage) bool {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(raw, &a); err != nil {
		t.Fatalf("unmarshal got json: %v (%s)", err, string(raw))
	}
	if err := json.Unmarshal(want, &b); err != nil {
		t.Fatalf("unmarshal want json: %v (%s)", err, string(want))
	}
	return reflect.DeepEqual(a, b)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
