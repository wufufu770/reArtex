package agent

// H-09 Skill 速查表测试：1 行/技能渲染、trigger_intent/related_cwe 自解析、
// description 回退、<400 tokens 上限报错不静默、空输入零注入、确定性排序。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeCheatSkill 在临时目录写一个 SKILL.md 夹具，返回其目录路径。
func writeCheatSkill(t *testing.T, name, frontmatter string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: " + name + "\n" + frontmatter + "---\nbody"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBuildSkillCheatSheetRendersFrontmatterKeys(t *testing.T) {
	d1 := writeCheatSkill(t, "audit-taint",
		"description: 污点追踪\ndefault_desc_key: x\ntrigger_intent: 污点追踪、注入检查\nrelated_cwe: [CWE-20, CWE-89]\n")
	d2 := writeCheatSkill(t, "api-recon", "description: API 侦察与端点枚举手册\n---")

	sheet, err := BuildSkillCheatSheet([]SkillCheatEntry{
		{Name: "audit-taint", Dir: d1},
		{Name: "api-recon", Dir: d2, Description: strings.Repeat("API 侦察手册，", 30)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sheet, "- audit-taint：污点追踪、注入检查（CWE：CWE-20, CWE-89）") {
		t.Fatalf("trigger_intent/related_cwe 应被自解析渲染:\n%s", sheet)
	}
	// 无 trigger_intent ⇒ description 截断回退（60 字符 + 省略号）。
	if !strings.Contains(sheet, "- api-recon：") || !strings.Contains(sheet, "…") {
		t.Fatalf("无 trigger_intent 应回退 description 截断:\n%s", sheet)
	}
	if !strings.Contains(sheet, "按需加载") {
		t.Fatalf("速查表应带按需加载指令:\n%s", sheet)
	}
	// 确定性：按名排序（api-recon 在 audit-taint 前）。
	if strings.Index(sheet, "api-recon") > strings.Index(sheet, "audit-taint") {
		t.Fatalf("应按技能名排序:\n%s", sheet)
	}
}

func TestBuildSkillCheatSheetOverLimitErrors(t *testing.T) {
	var entries []SkillCheatEntry
	for i := 0; i < 30; i++ { // 30 个长 trigger_intent 技能 ⇒ 必超 400 tokens（1600 字符）
		d := writeCheatSkill(t, "s"+string(rune('a'+i%26))+string(rune('a'+i/26)),
			"trigger_intent: "+strings.Repeat("很长的触发意图描述", 10)+"\n")
		entries = append(entries, SkillCheatEntry{Name: filepath.Base(d), Dir: d})
	}
	if _, err := BuildSkillCheatSheet(entries); err == nil {
		t.Fatal("超限应报错（不许静默超限）")
	}
}

func TestBuildSkillCheatSheetEmpty(t *testing.T) {
	if sheet, err := BuildSkillCheatSheet(nil); err != nil || sheet != "" {
		t.Fatalf("空输入应返回空串: %q %v", sheet, err)
	}
}

func TestParseCheatFrontmatterRobustness(t *testing.T) {
	// 坏文件（不存在）静默空回。
	if intent, cwes := parseCheatFrontmatter("/nonexistent-dir-xyz"); intent != "" || cwes != nil {
		t.Fatalf("坏文件应静默空回: %q %v", intent, cwes)
	}
	// 无 frontmatter 的文件。
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("no frontmatter"), 0o644); err != nil {
		t.Fatal(err)
	}
	if intent, _ := parseCheatFrontmatter(dir); intent != "" {
		t.Fatalf("无 frontmatter 应空回: %q", intent)
	}
}
