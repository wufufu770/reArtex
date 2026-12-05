package agent

// skillcheatsheet（H-09，0.15.205）—— Skill 速查表：1 行/技能，注入系统提示词
// 稳定段（G-02 缓存友好：同一 agentKey + 同一批技能 ⇒ 会话内不变 ⇒ 缓存命中）。
//
// 数据源与缓存：装配期由可见 skills 生成（buildAgentAssembly，产物随 Assembly
// Cache 缓存——技能增删改变 AgentSkillNames ⇒ fresh() 探针失效 ⇒ 下一会话重建，
// G-03 指纹同链路）；skill 内容（trigger_intent 文案）修改不改变名字单，速查表
// 到下次增删才刷新——登记为已知边界（内容热改请用工具页重存可见性行触发失效）。
//
// frontmatter 双键的来源：norma skill.go 只解析 8 个键（name/description/license/
// compatibility/whenToUse/mcps），trigger_intent/related_cwe 会被静默丢弃——Tier-0
// 不可扩，本文件对 SKILL.md 做轻量自解析（仅这两键，坏行忽略不报错）。
// 这两个键由 H-08 写入四个审计 Skill（其余 skill 无此键 ⇒ 回退 description）。

import (
	"fmt"
	"os"
	"sort"
	"strings"
)

// skillCheatMaxTokens 速查表总量上限（卡面 <400 tokens，~4 chars/token 粗算）。
const skillCheatMaxTokens = 400

// skillCheatDescFallback 无 trigger_intent 时的 description 截断长度。
const skillCheatDescFallback = 60

// SkillCheatEntry 是速查表的单技能输入（Name = skill 名；Dir = skill 目录路径，
// 用于读取 trigger_intent/related_cwe；Description = 无 trigger_intent 时的回退源）。
type SkillCheatEntry struct {
	Name        string
	Dir         string
	Description string
}

// BuildSkillCheatSheet 生成速查表文本（稳定段注入）。行格式（卡面）：
// `- <name>：<trigger_intent>（CWE：<cwe1, cwe2>）`；总量超 skillCheatMaxTokens
// ⇒ 返回错误（不许静默超限：超限说明技能太多或描述太长，需精简 trigger_intent）。
// 空输入返回空串（无技能的 agent 不注入任何文本）。
func BuildSkillCheatSheet(entries []SkillCheatEntry) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	sorted := make([]SkillCheatEntry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	var sb strings.Builder
	sb.WriteString("[Skill 速查表（按需加载：需要某专项时调 Skill 工具载入全文，不要预载）]\n")
	for _, e := range sorted {
		intent, cwes := parseCheatFrontmatter(e.Dir)
		if intent == "" {
			intent = truncateRunes(e.Description, skillCheatDescFallback)
		}
		line := "- " + e.Name + "：" + intent
		if len(cwes) > 0 {
			line += "（CWE：" + strings.Join(cwes, ", ") + "）"
		}
		sb.WriteString(line + "\n")
	}
	out := sb.String()
	if est := len(out) / 4; est > skillCheatMaxTokens {
		return "", fmt.Errorf("skill 速查表超限：估算 %d tokens > %d（技能太多或描述太长，需精简 trigger_intent 后重存可见性触发重建）", est, skillCheatMaxTokens)
	}
	return out, nil
}

// parseCheatFrontmatter 读 <dir>/SKILL.md 的 trigger_intent 与 related_cwe
// （轻解析：frontmatter 内逐行前缀匹配；YAML 列表只认 `[a, b]` 行内形态——
// H-08 写入的就是这个形态；坏文件/坏行静默忽略，速查表是提示不是契约）。
func parseCheatFrontmatter(dir string) (intent string, cwes []string) {
	raw, err := os.ReadFile(dir + "/SKILL.md")
	if err != nil {
		return "", nil
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", nil
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return "", nil
	}
	for _, ln := range lines[1:end] {
		trimmed := strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(trimmed, "trigger_intent:"):
			intent = strings.TrimSpace(strings.TrimPrefix(trimmed, "trigger_intent:"))
		case strings.HasPrefix(trimmed, "related_cwe:"):
			list := strings.TrimSpace(strings.TrimPrefix(trimmed, "related_cwe:"))
			list = strings.TrimPrefix(strings.TrimSuffix(list, "]"), "[")
			for _, c := range strings.Split(list, ",") {
				if c = strings.TrimSpace(c); c != "" {
					cwes = append(cwes, c)
				}
			}
		}
	}
	return intent, cwes
}

// truncateRunes 按字符截断（中文友好），加省略号。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
