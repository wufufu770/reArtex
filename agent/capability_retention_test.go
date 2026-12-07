package agent

// AUTO-35（11.4 单 Agent 能力保留测试）——卡面 8 条的 agent 侧确定性腿。
// server 侧 E-03→E-05 链腿见 server/capability_retention_test.go；删除审批 API
// 的操作者独占面已由 delete_gate_matrix 行 10 与 server
// TestAcceptanceAgentCannotDriveApprovals 钉住（此处引用不重复）。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	llm "github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// TestCapabilitySingleModeRetainsLeanCore 钉卡面①③：specialist 职能在 single
// 模式由 Skill+常驻工具承接（skill_lookup 组常驻 Skill 元工具；tool_search 走
// norma SearchExtraTools 延迟发现），常驻能力不因单循环剥离而缺失。
func TestCapabilitySingleModeRetainsLeanCore(t *testing.T) {
	if err := LeanCoreAuditSelfCheck(); err != nil {
		t.Fatalf("精益核心自检: %v", err)
	}
	if err := MainLoopContractSelfCheck(); err != nil {
		t.Fatalf("主循环契约自检: %v", err)
	}
	// single 模式剥离后：LeanCore 常驻全保留，非常驻/派生工具出局。
	tools := []actool.CoreTool{}
	for _, n := range LeanCoreTools {
		tools = append(tools, &gateFakeTool{name: n})
	}
	tools = append(tools, &gateFakeTool{name: "spawn_task"}, &gateFakeTool{name: "list_facts_domain"})
	stripped := StripToLeanCore(tools, SessionModeSingleLoop)
	got := map[string]bool{}
	for _, tl := range stripped {
		got[tl.Name()] = true
	}
	for _, n := range LeanCoreTools {
		if !got[n] {
			t.Fatalf("single 模式常驻能力缺失: %s", n)
		}
	}
	if got["spawn_task"] || got["list_facts_domain"] {
		t.Fatalf("非常驻工具应被剥离: %v", got)
	}
	// 常驻清单与单循环硬锁清单不相交（能力永不自我剥离）。
	for _, n := range LeanCoreTools {
		for _, f := range SingleLoopForbiddenToolNames() {
			if n == f {
				t.Fatalf("常驻工具 %s 不得在单循环硬锁清单", n)
			}
		}
	}
	// 能力组核对表：skill_lookup 组有常驻 Skill；tool_search 组走延迟发现。
	var skillRow, searchRow bool
	for _, g := range LeanCoreCapabilityAudit {
		if g.Group == "skill_lookup" {
			skillRow = true
			for _, r := range g.Resident {
				if r == "Skill" {
					skillRow = true
				}
			}
		}
		if g.Group == "tool_search" && strings.Contains(g.DeferredNote, "SearchExtraTools") {
			searchRow = true
		}
	}
	if !skillRow {
		t.Fatal("skill_lookup 能力组应常驻 Skill 元工具（specialist 职能的 single 承接面）")
	}
	if !searchRow {
		t.Fatal("tool_search 能力组应载明 SearchExtraTools 延迟发现通道")
	}
	if actool.SearchExtraToolsName == "" {
		t.Fatal("延迟发现元工具名不得为空（未解锁工具的发现面）")
	}
}

// TestCapabilityCheatSheetDiscovery 钉卡面②：Skill 全文未加载时，主 agent 经
// 速查表发现（名字+触发意图+CWE 在表；全文不在表——发现≠加载）。
func TestCapabilityCheatSheetDiscovery(t *testing.T) {
	dir := t.TempDir()
	body := "---\ntrigger_intent: 登录口 SQL 注入Union 查询专用\nrelated_cwe: [CWE-89, CWE-943]\n---\n\n# 全文标记 SECRET-SKILL-BODY\n步骤全文……"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("写 SKILL.md: %v", err)
	}
	sheet, err := BuildSkillCheatSheet([]SkillCheatEntry{{Name: "sqli-union", Dir: dir, Description: "回退描述"}})
	if err != nil {
		t.Fatalf("速查表: %v", err)
	}
	if !strings.Contains(sheet, "sqli-union") || !strings.Contains(sheet, "SQL 注入") || !strings.Contains(sheet, "CWE-89") {
		t.Fatalf("速查表应载名字/触发意图/CWE: %s", sheet)
	}
	if strings.Contains(sheet, "SECRET-SKILL-BODY") {
		t.Fatal("速查表是发现面不是全文面（全文随 Skill 工具按需加载）")
	}
}

// TestCapabilityH07CompactPreserve 钉卡面⑤：压缩合并后活跃 finding、用户约束
// 原文保留；工具输出摘要（含证据引用）保留；摘要失败块落原文摘要（不丢原文）。
func TestCapabilityH07CompactPreserve(t *testing.T) {
	merged := MergeSummary([]compactSummary{
		{BlockID: "b1", ActiveFindings: []string{"CONFIRMED: /api/cmd 注入 RCE（evidence #12）"},
			UserConstraints: []string{"约束原文：只测 scope 内主机，不动生产网段"},
			ToolDigests:     []string{"curl /api/cmd?c=id → 200 uid=0（原文证据存 activity #88）"},
			Narrative:       "枚举并确认一处命令注入"},
	})
	for _, want := range []string{
		"## 用户约束（原文保留）", "约束原文：只测 scope 内主机，不动生产网段",
		"## 活跃发现（原文保留）", "CONFIRMED: /api/cmd 注入 RCE（evidence #12）",
		"## 工具输出摘要", "activity #88",
	} {
		if !strings.Contains(merged, want) {
			t.Fatalf("压缩合并应保留 %q: %s", want, merged)
		}
	}
	// 摘要失败块：原文摘要兜底（不丢原文，宁可截断注明）。
	long := strings.Repeat("原始过程记录 ", 1000)
	d := blockDigest("b2", []llm.Message{llm.UserText(long)})
	if !strings.Contains(d.Narrative, "[本块摘要失败，原文摘要保留]") || !strings.Contains(d.Narrative, "原始过程记录") {
		t.Fatalf("失败块应保留原文摘要: %s", cut(d.Narrative, 120))
	}
}

// TestCapabilityC05GoalMetAuthority 钉卡面⑦：任务终态由 goal_met 证据链控制，
// 不是模型口头宣称——prove_goal/goal_met/kill_work 是 Tier-3 状态变更工具
// （逐次过闸）；goal_met 默认不绑定；预算冻结时 done 强制改写 exhausted
// （partial 冒充 done 的机械挡板）。
func TestCapabilityC05GoalMetAuthority(t *testing.T) {
	for _, want := range []string{"prove_goal", "goal_met", "kill_work"} {
		found := false
		for _, n := range tier3StateChangeTools {
			if n == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("终态工具 %s 应在 Tier-3 状态变更清单（逐次过闸）: %v", want, tier3StateChangeTools)
		}
	}
	if !defaultUnbound["goal_met"] {
		t.Fatal("goal_met 应默认不绑定（C-05 收官权威在证据链）")
	}
	frozen := &IntentBudget{TokenLimit: 10, Frozen: true}
	if got := frozen.SettleState("done"); got != "exhausted" {
		t.Fatalf("预算冻结时 done 应改写 exhausted（partial 不冒充 done）: %s", got)
	}
	if got := frozen.SettleState("timeout"); got != "timeout" {
		t.Fatalf("timeout 终态不被改写: %s", got)
	}
	if got := (&IntentBudget{TokenLimit: 10}).SettleState("done"); got != "done" {
		t.Fatalf("未冻结时 done 照常: %s", got)
	}
}

// TestCapabilityPermissionNegatives 钉卡面⑧的确定性面：默认不绑定清单与常驻
// 面不相交；常驻面与终态工具清单均无审批/档案变更形态的工具名（审批 API 是
// 操作者独占 server 面——401 腿见 server TestAcceptanceAgentCannotDriveApprovals；
// run profile 由宿主 env/flags 装配，无 agent 工具面；Tier-0 由 pathguard 硬守）。
func TestCapabilityPermissionNegatives(t *testing.T) {
	for _, n := range LeanCoreTools {
		if defaultUnbound[n] {
			t.Fatalf("常驻工具 %s 不得在默认不绑定清单（常驻面即能力面）", n)
		}
		low := strings.ToLower(n)
		if strings.Contains(low, "approve") || (strings.Contains(low, "profile") && strings.Contains(low, "set")) {
			t.Fatalf("常驻面出现越权形态工具名: %s", n)
		}
	}
	for _, n := range tier3StateChangeTools {
		if strings.Contains(strings.ToLower(n), "approve") {
			t.Fatalf("终态/状态变更清单出现审批形态工具名: %s", n)
		}
	}
}

// TestCapabilityE02OracleSurface 钉卡面⑥的 E-02 确定性面：oracle 类别映射
// fail-closed（表外类别=空串不判通过）+ 证据标记格式稳定（E-03 逐字比对消费）。
func TestCapabilityE02OracleSurface(t *testing.T) {
	if got := OracleKindForClass("rce", ""); got != "rce" {
		t.Fatalf("rce 映射: %q", got)
	}
	if got := OracleKindForClass("", "跨站脚本 xss"); got != "xss" {
		t.Fatalf("xss 映射: %q", got)
	}
	if got := OracleKindForClass("ssrf", ""); got != "ssrf" {
		t.Fatalf("ssrf 映射: %q", got)
	}
	if got := OracleKindForClass("crypto", ""); got != "" {
		t.Fatalf("表外类别应空串（不支持=不判通过）: %q", got)
	}
	if got := OracleEvidenceMarker("tok1"); got != "validate:tok1:pass" {
		t.Fatalf("oracle 证据标记格式漂移: %q", got)
	}
}

// cut 是测试内截断展示助手。
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
