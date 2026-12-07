package agent

// AUTO-42（Phase 3：渐进披露与能力合并）收口验收层。
//
// 卡面四条的承载面（现状盘点，引用不重复）：
//  1. H-02 核心工具清单 = singleloop_core.go LeanCoreTools 八席 + AUTO-15
//     八能力组核对表 LeanCoreCapabilityAudit，既有专测钉住（TestLeanCoreListPinned
//     清单钉面/TestStripToLeanCore 收敛行为/TestCapabilitySingleModeRetainsLeanCore
//     模式隔离）——本卡不复测格式，只做组合调用；
//  2. H-08 渗透测试 Skill 归并 = skills/audit-{taint,auth-access,config-hardening}
//     三个真目录的 frontmatter 双键（trigger_intent+related_cwe 由 H-08 写入，
//     仓库实际文件在）；
//  3. H-09 速查表+tool_search+deferred MCP = BuildSkillCheatSheet（既有
//     skillcheatsheet_test.go 四测用临时夹具钉格式面）+ norma SearchExtraTools
//     延迟发现通道（LeanCoreAuditSelfCheck 尾腿）+ DeferredInfo/Unlock 既有通道；
//  4. 旧 specialist 领域规则转 Skills = skills/ 11 个真目录（api-recon/
//     finding-synthesis/审计三件套/scopesentry/wechat-miniprogram/…），专属操作
//     不造薄壳（核对表 ④ 行 DeferredNote 明载「复用既有 ToolSet/延迟解锁」）。
//
// 实抓缺口：既有速查表测试全部是临时夹具——「主 agent 能按需发现所有已有
// 能力」没有真库组合腿：真实 skills/ 全量过 BuildSkillCheatSheet 的 400 token
// 预算、每个真技能名出表、H-08 双键从真文件出表、无双键技能走 description
// 回退——本腿补齐。完成条件「初始 prompt 与活跃工具 schema 显著减少」由
// LeanCore 八席硬上限+ActiveSchemaTargetMax<30 自检承载（⑤ 腿联合断言）。
// 「能力 eval 不下降」是 live golden eval 操作者面（AUTO-32 I-08 载体），
// 差异登记不落地为单测。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPhaseThreeRealCapabilityInventory(t *testing.T) {
	// ① 真库盘点：仓库 skills/ 目录逐个 SKILL.md 收进速查表输入（测试进程
	// CWD = agent 包目录，../skills 即仓库技能真库）。
	dirs, err := filepath.Glob(filepath.Join("..", "skills", "*"))
	if err != nil {
		t.Fatalf("扫描 skills 目录: %v", err)
	}
	var entries []SkillCheatEntry
	for _, dir := range dirs {
		md := filepath.Join(dir, "SKILL.md")
		if fi, err := os.Stat(md); err != nil || fi.IsDir() {
			continue
		}
		entries = append(entries, SkillCheatEntry{
			Name:        filepath.Base(dir),
			Dir:         dir,
			Description: skillDescriptionOf(t, md),
		})
	}
	if len(entries) < 8 {
		t.Fatalf("真库技能数 %d < 8，技能清单面缺失: %v", len(entries), skillNames(entries))
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[e.Name] = true
	}
	for _, want := range []string{"api-recon", "finding-synthesis", "audit-taint", "audit-auth-access", "audit-config-hardening"} {
		if !have[want] {
			t.Fatalf("真库缺关键技能 %q（H-08 审计三件套+H-09 代表面）: %v", want, skillNames(entries))
		}
	}

	// ② 全量真库速查表：全部真技能进表、不超 400 token 预算、每个真名都能
	// 被主 agent 按需发现（完成条件「能按需发现所有已有能力」的组合腿）。
	sheet, err := BuildSkillCheatSheet(entries)
	if err != nil {
		t.Fatalf("真库速查表超限/失败: %v", err)
	}
	if !strings.Contains(sheet, "[Skill 速查表") {
		t.Fatalf("速查表缺表头: %.60q", sheet)
	}
	for _, e := range entries {
		if !strings.Contains(sheet, "- "+e.Name+"：") {
			t.Fatalf("速查表缺真技能行 %q（按需发现断言）", e.Name)
		}
	}

	// ③ 双键真面：audit-taint 的 trigger_intent/related_cwe（H-08 写入）从
	// 真文件出表——速查表行携带 CWE 列。
	intent, cwes := parseCheatFrontmatter(filepath.Join("..", "skills", "audit-taint"))
	if !strings.Contains(intent, "污点") {
		t.Fatalf("audit-taint trigger_intent 应含污点语义: %q", intent)
	}
	sawCWE := false
	for _, c := range cwes {
		if c == "CWE-78" {
			sawCWE = true
		}
	}
	if !sawCWE {
		t.Fatalf("audit-taint related_cwe 应含 CWE-78: %v", cwes)
	}
	if !strings.Contains(sheet, "CWE：") {
		t.Fatalf("速查表应渲染审计技能 CWE 列（H-08 双键出表面）")
	}

	// ④ 无双键技能走 description 回退（api-recon 无 trigger_intent/related_cwe）。
	if intent, _ := parseCheatFrontmatter(filepath.Join("..", "skills", "api-recon")); intent != "" {
		t.Fatalf("api-recon 无 trigger_intent，应走 description 回退: %q", intent)
	}
	if !strings.Contains(sheet, "收集网站API接口") {
		t.Fatalf("api-recon 行应携带 description 回退文案")
	}

	// ⑤ 精益常驻自检联合（H-02/AUTO-35 既有面）：清单不超 8 席上限、活跃
	// schema 目标 < 30、能力组行与常驻名一致、SearchExtraTools 延迟通道在位。
	if err := LeanCoreAuditSelfCheck(); err != nil {
		t.Fatalf("LeanCore 自检: %v", err)
	}
	if len(LeanCoreTools) >= ActiveSchemaTargetMax {
		t.Fatalf("常驻 %d >= 活跃 schema 目标上限 %d", len(LeanCoreTools), ActiveSchemaTargetMax)
	}
}

// skillDescriptionOf 从 SKILL.md frontmatter 抽 description 一行（速查表
// description 回退的取材源；轻解析与 parseCheatFrontmatter 同纪律：坏文件/
// 坏行空串不报错——速查表是提示不是契约）。
func skillDescriptionOf(t *testing.T, md string) string {
	t.Helper()
	raw, err := os.ReadFile(md)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if s, ok := strings.CutPrefix(line, "description: "); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func skillNames(entries []SkillCheatEntry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}
