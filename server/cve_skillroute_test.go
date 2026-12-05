package server

// H-08 CWE→Skill 静态路由测试：映射矩阵（三组专项各归其位）、归一化写法、
// 去重与稳定排序、未知 CWE 宁缺勿错、附加助手仅补空。

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/cveintel"
)

// mustSkillDir 返回仓内 skills/ 目录（server 测试目录的上一级）。
func mustSkillDir(t *testing.T) string {
	t.Helper()
	return "../skills"
}

// mustReadSkill 读指定 skill 的 SKILL.md 全文。
func mustReadSkill(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(dir + "/" + name + "/SKILL.md")
	if err != nil {
		t.Fatalf("读 %s/SKILL.md 失败: %v", name, err)
	}
	return string(raw)
}

// skillHasFrontmatterKey 检查某 frontmatter 键行是否存在（前缀匹配，容忍缩进）。
func skillHasFrontmatterKey(raw, key string) bool {
	for _, ln := range strings.Split(raw, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), key) {
			return true
		}
	}
	return false
}

func TestCweSkillRouteMatrix(t *testing.T) {
	cases := []struct {
		cwe  string
		want []string
	}{
		{"CWE-20", []string{"audit-taint"}},
		{"CWE-78", []string{"audit-taint"}},
		{"CWE-89", []string{"audit-taint"}},
		{"CWE-918", []string{"audit-taint"}},
		{"CWE-287", []string{"audit-auth-access"}},
		{"CWE-639", []string{"audit-auth-access"}},
		{"CWE-863", []string{"audit-auth-access"}},
		{"CWE-16", []string{"audit-config-hardening"}},
		{"CWE-798", []string{"audit-config-hardening"}},
	}
	for _, tc := range cases {
		if got := cweSkillRoute([]string{tc.cwe}); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s 应路由到 %v，得到 %v", tc.cwe, tc.want, got)
		}
	}
	// 卡面映射清单全覆盖：三个专项的 14 个 CWE 都在表里。
	for _, cwe := range []string{"CWE-20", "CWE-78", "CWE-79", "CWE-89", "CWE-918",
		"CWE-287", "CWE-306", "CWE-639", "CWE-862", "CWE-863",
		"CWE-16", "CWE-200", "CWE-522", "CWE-798"} {
		if len(cweSkillRoutes[cwe]) == 0 {
			t.Fatalf("卡面映射清单里的 %s 不在路由表", cwe)
		}
	}
}

func TestCweSkillRouteDedupStableUnknown(t *testing.T) {
	// 混合大小写/纯数字写法归一化 + 去重 + 稳定排序。
	got := cweSkillRoute([]string{"cwe-20", "CWE-89", "20", "CWE-20"})
	if !reflect.DeepEqual(got, []string{"audit-taint"}) {
		t.Fatalf("归一化+去重后应只有 audit-taint: %v", got)
	}
	// 多 skill 命中按名排序。
	got = cweSkillRoute([]string{"CWE-89", "CWE-287"})
	if !reflect.DeepEqual(got, []string{"audit-auth-access", "audit-taint"}) {
		t.Fatalf("多命中应按名排序: %v", got)
	}
	// 未知/无 CWE → 空集（宁缺勿错）。
	if got := cweSkillRoute([]string{"CWE-9999"}); got != nil {
		t.Fatalf("未知 CWE 应空集: %v", got)
	}
	if got := cweSkillRoute(nil); got != nil {
		t.Fatalf("无 CWE 应空集: %v", got)
	}
}

func TestAttachRecordSkillRoutesFillOnly(t *testing.T) {
	// 空字段 → 填充；上游已填 → 不覆盖。
	recs := []*cveintel.Record{
		{CVEID: "CVE-1", CWEIDs: []string{"CWE-89"}},
		{CVEID: "CVE-2", CWEIDs: []string{"CWE-287"}, RelatedSkills: []string{"上游已填"}},
		nil,
		{CVEID: "CVE-3"},
	}
	attachRecordSkillRoutes(recs[0], recs[1], recs[2], recs[3])
	if !reflect.DeepEqual(recs[0].RelatedSkills, []string{"audit-taint"}) {
		t.Fatalf("空字段应按 CWE 填充: %v", recs[0].RelatedSkills)
	}
	if !reflect.DeepEqual(recs[1].RelatedSkills, []string{"上游已填"}) {
		t.Fatalf("上游已填不应覆盖: %v", recs[1].RelatedSkills)
	}
	if recs[3].RelatedSkills != nil {
		t.Fatalf("无 CWE 不应填: %v", recs[3].RelatedSkills)
	}
	// 值切片版本（search 路径）。
	vals := []cveintel.Record{{CVEID: "CVE-4", CWEIDs: []string{"CWE-798"}}}
	attachRecordSliceSkillRoutes(vals)
	if !reflect.DeepEqual(vals[0].RelatedSkills, []string{"audit-config-hardening"}) {
		t.Fatalf("值切片应填充: %v", vals[0].RelatedSkills)
	}
}

func TestSkillFrontmatterRoutingKeys(t *testing.T) {
	// 四个 SKILL.md 的 frontmatter 含 trigger_intent（速查表数据源，H-09 自解析）；
	// 三个专项另含 related_cwe（finding-synthesis 是归一化收口，无 CWE 路由——设计决定）。
	dir := mustSkillDir(t)
	for _, name := range []string{"audit-taint", "audit-auth-access", "audit-config-hardening", "finding-synthesis"} {
		raw := mustReadSkill(t, dir, name)
		if !skillHasFrontmatterKey(raw, "trigger_intent") {
			t.Fatalf("%s/SKILL.md 缺 trigger_intent", name)
		}
		if !strings.Contains(raw, "## 结构化输出 schema") {
			t.Fatalf("%s/SKILL.md 缺结构化输出 schema 段", name)
		}
	}
	for _, name := range []string{"audit-taint", "audit-auth-access", "audit-config-hardening"} {
		raw := mustReadSkill(t, dir, name)
		if !skillHasFrontmatterKey(raw, "related_cwe") {
			t.Fatalf("%s/SKILL.md 缺 related_cwe", name)
		}
		if !strings.Contains(raw, "## CWE 映射与路由") {
			t.Fatalf("%s/SKILL.md 缺 CWE 映射段", name)
		}
	}
	raw := mustReadSkill(t, dir, "finding-synthesis")
	if skillHasFrontmatterKey(raw, "related_cwe") {
		t.Fatal("finding-synthesis 不应带 related_cwe（归一化收口非 CWE 触发）")
	}
	if !strings.Contains(raw, "root_cause_key") || !strings.Contains(raw, "hashRootCause") {
		t.Fatal("finding-synthesis 应含现行 root_cause_key 公式段")
	}
}
