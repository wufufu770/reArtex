package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// hasSkillTool reports whether the packed tool set contains the Skill meta-tool.
func hasSkillTool(tools []actool.CoreTool) bool {
	for _, t := range tools {
		if t.Name() == "Skill" {
			return true
		}
	}
	return false
}

// TestAssembleVisibleSkill verifies a filesystem skill made visible to an agent is
// packed into that agent's tool set (as the single Skill meta-tool) via the wired
// ToolAugment hook. Skills live on disk under skillDir; visibility is a per-agent
// (agent × skill_name) row keyed by the skill's directory name.
func TestAssembleVisibleSkill(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer pg.Close()

	// Filesystem skill fixture: <skillDir>/t-assemble/SKILL.md. The directory name
	// (t-assemble) is the visibility key matched against AgentSkillNames.
	skillDir := t.TempDir()
	const skillName = "t-assemble"
	if err := os.MkdirAll(filepath.Join(skillDir, skillName), 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: t-assemble\ndescription: do the thing\n---\ndo the thing"
	if err := os.WriteFile(filepath.Join(skillDir, skillName, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}

	wireAgentAugment(pg, skillDir, nil)
	// wireAgentAugment 只装 ToolAugment；前序 New(...) 用例遗留的 ToolResolve
	// 闭包持有已关闭的 pg，会让 AugmentTools 读到 sql: database is closed 并
	// 降级为 0 工具。本用例只验 Skill meta-tool 装配，显式清空悬垂解析全局。
	agent.ToolResolve = nil
	t.Cleanup(func() {
		agent.ToolAugment = nil
		agent.ToolResolve = nil
	})

	ag, _ := pg.GetAgentByKey("planner")
	if ag == nil {
		t.Fatal("planner agent missing")
	}

	// Isolate this test from whatever skill visibility the planner already has in the
	// shared DB: clear it now, restore it on cleanup.
	orig, _ := pg.AgentSkillNames(ag.ID)
	if err := pg.SetAgentSkillVisibility(ag.ID, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.SetAgentSkillVisibility(ag.ID, orig) })

	// before: skill not visible → no Skill meta-tool
	extra, _, cleanup := agent.ToolAugment(context.Background(), "planner")
	cleanup()
	if hasSkillTool(extra) {
		t.Fatalf("expected no Skill meta-tool before the skill is made visible")
	}

	// make the skill visible to planner
	if err := pg.ToggleSkillVisibility(ag.ID, skillName, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.ToggleSkillVisibility(ag.ID, skillName, false) })

	// after: the Skill meta-tool is packed in
	extra, _, cleanup = agent.ToolAugment(context.Background(), "planner")
	defer cleanup()
	if !hasSkillTool(extra) {
		t.Fatalf("expected the Skill meta-tool after making the skill visible")
	}

	// AugmentTools appends extra to base without filtering base
	combined, _, c2 := agent.AugmentTools(context.Background(), "planner", nil)
	defer c2()
	if !hasSkillTool(combined) {
		t.Fatalf("AugmentTools should surface the Skill meta-tool")
	}
}

// TestAssemblyCheatSheetAndUnlockIsolation（H-09，0.15.205）钉两件事：
//  1. 可见 skill 的 agent 装配产物带 Skill 速查表（trigger_intent/related_cwe 自
//     解析进 DeferredInfo.SkillCheatSheet，chat 稳定段数据源）。
//  2. UnlockSet 每 run 重建：两次 AugmentTools 拿到不同实例——run A 解锁的名字
//     不泄漏进 run B（卡面「UnlockSet 会话隔离」的确定性保证在 rebuild 拷贝）。
func TestAssemblyCheatSheetAndUnlockIsolation(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer pg.Close()

	skillDir := t.TempDir()
	const skillName = "t-cheatsheet"
	if err := os.MkdirAll(filepath.Join(skillDir, skillName), 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: t-cheatsheet\ndescription: do the thing\ntrigger_intent: 专项核查手册\nrelated_cwe: [CWE-89]\n---\nbody"
	if err := os.WriteFile(filepath.Join(skillDir, skillName, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}

	wireAgentAugment(pg, skillDir, nil)
	t.Cleanup(func() { agent.ToolAugment = nil })

	ag, _ := pg.GetAgentByKey("planner")
	if ag == nil {
		t.Fatal("planner agent missing")
	}
	orig, _ := pg.AgentSkillNames(ag.ID)
	if err := pg.SetAgentSkillVisibility(ag.ID, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.SetAgentSkillVisibility(ag.ID, orig) })
	if err := pg.ToggleSkillVisibility(ag.ID, skillName, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.ToggleSkillVisibility(ag.ID, skillName, false) })

	_, def1, c1 := agent.ToolAugment(context.Background(), "planner")
	defer c1()
	if !strings.Contains(def1.SkillCheatSheet, "t-cheatsheet：专项核查手册（CWE：CWE-89）") {
		t.Fatalf("速查表应随装配产物带 trigger_intent/related_cwe:\n%q", def1.SkillCheatSheet)
	}
	if def1.Unlock == nil {
		t.Fatal("有可见技能的 agent 应有 UnlockSet")
	}
	// run 间隔离：第二次装配的 UnlockSet 是全新实例——run A 后续 Add 的名字
	// 不会出现在 run B 的集合里。
	_, def2, c2 := agent.ToolAugment(context.Background(), "planner")
	defer c2()
	if def2.Unlock == nil || def2.Unlock == def1.Unlock {
		t.Fatal("两次装配应各自重建 UnlockSet（不共享实例）")
	}
	def1.Unlock.Add("run-a-only-tool")
	if def2.Unlock.Has("run-a-only-tool") {
		t.Fatal("run A 解锁的名字不应泄漏进 run B（UnlockSet 会话隔离）")
	}
}
