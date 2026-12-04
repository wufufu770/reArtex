package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// E-08 教义装配单测：卡面验收逐条——改常量教义跟随（单源）、缺锚点装配失败、
// 装配后无锚点残留、静态模板不含规则字面。
func doctrineTemplate(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "skills", "finding-audit", "SKILL.template.md"))
	if err != nil {
		t.Fatalf("读模板: %v", err)
	}
	return string(raw)
}

func TestDoctrineAssemblyNoAnchorLeak(t *testing.T) {
	tmpl := doctrineTemplate(t)
	// 静态模板不含规则字面（字面只允许出现在 Go 常量派生的段落里）。
	for _, literal := range []string{
		fmt.Sprintf("不少于 %d 字符", MinFindingEvidenceRunes),
		fmt.Sprintf("不超过 %d 字符", maxFindingNameRunes),
		"密钥存在≠密钥可用", // 措辞字面属常量派生段落
	} {
		if strings.Contains(tmpl, literal) {
			t.Fatalf("静态模板不得含规则字面 %q", literal)
		}
	}
	out, err := AssembleFindingDoctrine(tmpl)
	if err != nil {
		t.Fatalf("装配: %v", err)
	}
	// 装配后无锚点残留。
	if strings.Contains(out, "{{装配生成:") {
		t.Fatal("装配后仍有锚点残留")
	}
	// 常量单源：装配产物里的数字与 Go 常量一致（改常量教义跟随的机制保证）。
	if !strings.Contains(out, fmt.Sprintf("不少于 %d 字符", MinFindingEvidenceRunes)) {
		t.Fatalf("产物应含常量派生的证据阈值 %d", MinFindingEvidenceRunes)
	}
	if !strings.Contains(out, fmt.Sprintf("不超过 %d 字符", maxFindingNameRunes)) {
		t.Fatalf("产物应含常量派生的命名上限 %d", maxFindingNameRunes)
	}
	// 硬门与软建议分开装配且口径正确（软建议明示只告警）。
	if !strings.Contains(out, "命名不影响上报真实性") {
		t.Fatal("命名段应明示软建议口径")
	}
	if !strings.Contains(out, "执行身份") {
		t.Fatal("权限门段应含身份声明要求")
	}
}

func TestDoctrineAssemblyMissingAnchorFails(t *testing.T) {
	tmpl := doctrineTemplate(t)
	// 删掉任一锚点 → 装配失败（fail-closed：不出半份教义）。
	for _, anchor := range []string{findingGateAnchor, authorityDoctrineAnchor, namingDoctrineAnchor, retestDoctrineAnchor} {
		broken := strings.Replace(tmpl, anchor, "", 1)
		if _, err := AssembleFindingDoctrine(broken); err == nil || !strings.Contains(err.Error(), anchor) {
			t.Fatalf("缺锚点 %s 必须装配失败且报出锚点名: %v", anchor, err)
		}
	}
	// 未知锚点残留 → 装配失败。
	mutated := strings.Replace(tmpl, "## 命名\n\n"+namingDoctrineAnchor, "## 命名\n\n"+namingDoctrineAnchor+"\n{{装配生成:未知段}}", 1)
	if _, err := AssembleFindingDoctrine(mutated); err == nil || !strings.Contains(err.Error(), "残留") {
		t.Fatalf("未知锚点残留必须失败: %v", err)
	}
}
