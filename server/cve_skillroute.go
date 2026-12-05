package server

// cve_skillroute（H-08，0.15.204）—— CVE→审计 Skill 的静态 CWE 路由。
//
// 卡面：静态分析器或 reartex-cve-mcp（B-03）返回 CWE 时，工具响应元数据里带上
// 匹配的 skill 名，模型凭此调 Skill（H-09 语义：skill_lookup 按需加载），不猜。
// cveintel.Record 的 related_skills 字段本就存在（上游可填），本文件在客户端
// 侧按静态表确定性填充——上游填了值时**不覆盖**（上游语义优先，仅补空）。
//
// 映射口径（vNext Track 3 §4.1）：
//   audit-taint          ← CWE-20/78/79/89/918（注入类）
//   audit-auth-access    ← CWE-287/306/639/862/863（认证与授权类）
//   audit-config-hardening ← CWE-16/200/522/798（配置与暴露类）
//   finding-synthesis 不入路由表：它是证据归一化/定级收口，不是按 CWE 触发的
//   专项审计——综合阶段的加载由流程引导（多线索研判时），不属于本路由语义。

import (
	"sort"

	"github.com/Autumn-27/artex/cveintel"
)

// cweSkillRoutes 是静态 CWE→Skill 名映射（键含 "CWE-" 前缀；值按 skill 名排序）。
var cweSkillRoutes = map[string][]string{
	"CWE-20":  {"audit-taint"},
	"CWE-78":  {"audit-taint"},
	"CWE-79":  {"audit-taint"},
	"CWE-89":  {"audit-taint"},
	"CWE-918": {"audit-taint"},
	"CWE-287": {"audit-auth-access"},
	"CWE-306": {"audit-auth-access"},
	"CWE-639": {"audit-auth-access"},
	"CWE-862": {"audit-auth-access"},
	"CWE-863": {"audit-auth-access"},
	"CWE-16":  {"audit-config-hardening"},
	"CWE-200": {"audit-config-hardening"},
	"CWE-522": {"audit-config-hardening"},
	"CWE-798": {"audit-config-hardening"},
}

// cweSkillRoute 把一组 CWE 映射成去重、稳定排序的 skill 名集合（未知 CWE →
// 空集——路由是提示不是强断言，宁缺勿错）。
func cweSkillRoute(cwes []string) []string {
	seen := map[string]bool{}
	for _, c := range cwes {
		for _, s := range cweSkillRoutes[normalizeCWEID(c)] {
			seen[s] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// normalizeCWEID 归一化 CWE 写法（"cwe-89"/"89" → "CWE-89"；空串原样返回）。
func normalizeCWEID(c string) string {
	if c == "" {
		return c
	}
	// 抠数字段（"CWE-89"/"cwe_89"/"89" 统一）。
	nums := make([]byte, 0, 4)
	for i := 0; i < len(c); i++ {
		if c[i] >= '0' && c[i] <= '9' {
			nums = append(nums, c[i])
		}
	}
	if len(nums) == 0 {
		return c
	}
	return "CWE-" + string(nums)
}

// attachRecordSkillRoutes 给记录（变参指针）补 related_skills（仅补空——上游
// 已填不覆盖；nil 安全）。
func attachRecordSkillRoutes(recs ...*cveintel.Record) {
	for _, r := range recs {
		fillRecordSkillRoutes(r)
	}
}

// attachRecordSliceSkillRoutes 值切片版本（cve_search 的 []cveintel.Record）。
func attachRecordSliceSkillRoutes(recs []cveintel.Record) {
	for i := range recs {
		fillRecordSkillRoutes(&recs[i])
	}
}

func fillRecordSkillRoutes(r *cveintel.Record) {
	if r == nil || len(r.RelatedSkills) > 0 {
		return
	}
	r.RelatedSkills = cweSkillRoute(r.CWEIDs)
}
