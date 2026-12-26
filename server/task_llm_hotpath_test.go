package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// CARD-01：窄联查 + raw JSON memo 下，role_policy 直写 DB 热改仍即时生效
// （不依赖 InvalidateAssembly/invalidateTaskAgents），且故障转移 revision 前进后
// current() 必全量重同步到新 active profile。
func TestCurrentRolePolicyHotReloadAndFailoverRevision(t *testing.T) {
	s, pg := taskHallTestServer(t)
	suffix := fmt.Sprintf("hotpath-%d", time.Now().UnixNano())
	p1, err := pg.SaveProfile(&db.LLMProfile{Name: suffix + "-p1", Format: "openai", Model: "m1", APIKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := pg.SaveProfile(&db.LLMProfile{Name: suffix + "-p2", Format: "openai", Model: "m2", APIKey: "k2"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.m.CreateTaskWithOptions("llm hotpath", "revision + role policy", db.TaskCreateOptions{
		LLMProfileIDs: []int64{p1, p2},
	})
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := parseTaskID(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = pg.DeleteTask(taskID)
		_ = pg.DeleteProfile(p2)
		_ = pg.DeleteProfile(p1)
		_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, RolePolicySettingKey)
	})
	// normalizer 是 role_policy 白名单 lane，且通常无显式 agent 绑定，避免绑定优先掩盖策略档。
	const lane = "normalizer"
	if _, _, ok := s.agentBindingProvider(lane); ok {
		t.Skipf("lane %s 在共享库有显式绑定，跳过策略热改断言", lane)
	}
	rt := &taskLLMRuntime{s: s, taskID: task.ID, agentKey: lane}
	sel, err := rt.current()
	if err != nil || sel.profileID != p1 {
		t.Fatalf("初始应走链首 profile #%d: sel=%+v err=%v", p1, sel, err)
	}
	rev0 := sel.revision

	// revision 前进：必须触发全量 GetTask + syncTaskLLMState，看到新 active profile。
	if _, err := pg.MarkTaskLLMProfileQuotaExhausted(taskID, p1, "insufficient_quota"); err != nil {
		t.Fatal(err)
	}
	sel, err = rt.current()
	if err != nil || sel.profileID != p2 || sel.revision <= rev0 {
		t.Fatalf("revision 前进后应切到 #%d（rev>%d）: sel=%+v err=%v", p2, rev0, sel, err)
	}

	// 直写 settings 热改 role_policy（不调任何 Invalidate*）：下一次 current() 立即生效。
	raw := fmt.Sprintf(`{%q:{"primary":%d}}`, lane, p1)
	if err := pg.SetSetting(RolePolicySettingKey, raw); err != nil {
		t.Fatal(err)
	}
	sel, err = rt.current()
	if err != nil || sel.lanePolicy == nil || sel.lanePolicy.PrimaryID != p1 {
		t.Fatalf("role_policy 热改未即时生效: sel=%+v err=%v", sel, err)
	}
	// decision 类 lane 显式禁止 backup；raw 键 memo 不得绕过形状校验。
	if _, perr := ParseRolePolicy(`{"planner":{"primary":1,"backup":2}}`, func(int64) bool { return true }); perr == nil {
		t.Fatal("决策槽位 backup 形状必须被拒")
	}
}

// CARD-01：解析 memo 有界且以 raw JSON 为键，坏 JSON 不进缓存。
func TestRolePolicyParsedMemoBoundedAndKeyedByRaw(t *testing.T) {
	s, pg := taskHallTestServer(t)
	rolePolicyMemoMu.Lock()
	rolePolicyParsedMemo = map[string]map[string]RoleLanePolicy{}
	rolePolicyMemoMu.Unlock()
	t.Cleanup(func() {
		rolePolicyMemoMu.Lock()
		rolePolicyParsedMemo = map[string]map[string]RoleLanePolicy{}
		rolePolicyMemoMu.Unlock()
	})
	pid, err := pg.SaveProfile(&db.LLMProfile{
		Name:   fmt.Sprintf("role-memo-%d", time.Now().UnixNano()),
		Format: "openai", Model: "m", APIKey: "k",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteProfile(pid) })
	available := func(id int64) bool { _, _, ok := s.providerForProfile(id); return ok }
	for i := 0; i < rolePolicyParsedMemoMax+16; i++ {
		raw := fmt.Sprintf(`{"worker":{"primary":%d,"primary_model":"m-%d"}}`, pid, i)
		if _, perr := ParseRolePolicy(raw, available); perr != nil {
			t.Fatalf("解析失败 raw=%s: %v", raw, perr)
		}
		_, _ = s.roleLanePolicyFromRaw("worker", raw)
	}
	rolePolicyMemoMu.Lock()
	n := len(rolePolicyParsedMemo)
	rolePolicyMemoMu.Unlock()
	if n > rolePolicyParsedMemoMax {
		t.Fatalf("role_policy 解析 memo 无界增长: %d > %d", n, rolePolicyParsedMemoMax)
	}
	if _, ok := s.roleLanePolicyFromRaw("worker", `{bad json`); ok {
		t.Fatal("坏 JSON 不得命中/缓存为有效策略")
	}
}
