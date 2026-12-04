package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// E-08 启动接线单测：模板齐全→装配出 SKILL.md；锚点被改坏→报错且删旧产物
//（fail-closed，不留半份教义）；模板缺失→跳过不阻断启动。
func seedFixture(t *testing.T) (skillDir, tmplRaw string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "skills", "finding-audit", "SKILL.template.md"))
	if err != nil {
		t.Fatalf("读模板: %v", err)
	}
	skillDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(skillDir, "finding-audit"), 0o755); err != nil {
		t.Fatalf("建目录: %v", err)
	}
	return skillDir, string(raw)
}

func writeSeedTemplate(t *testing.T, skillDir, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(skillDir, "finding-audit", "SKILL.template.md"), []byte(raw), 0o644); err != nil {
		t.Fatalf("写模板: %v", err)
	}
}

func TestSeedFindingDoctrineHappyPath(t *testing.T) {
	skillDir, raw := seedFixture(t)
	writeSeedTemplate(t, skillDir, raw)
	if err := seedFindingDoctrineSkill(skillDir); err != nil {
		t.Fatalf("装配应成功: %v", err)
	}
	out, err := os.ReadFile(filepath.Join(skillDir, "finding-audit", "SKILL.md"))
	if err != nil {
		t.Fatalf("SKILL.md 未产出: %v", err)
	}
	s := string(out)
	if strings.Contains(s, "{{装配生成:") {
		t.Fatal("产物含锚点残留")
	}
	if !strings.Contains(s, "不少于 20 字符") {
		t.Fatal("产物未含常量派生的证据阈值")
	}
}

func TestSeedFindingDoctrineBrokenTemplateFailsClosed(t *testing.T) {
	skillDir, raw := seedFixture(t)
	// 预置旧产物：锚点改坏后装配失败，旧产物必须被删除（半份教义比没有更危险）。
	outPath := filepath.Join(skillDir, "finding-audit", "SKILL.md")
	if err := os.WriteFile(outPath, []byte("stale"), 0o644); err != nil {
		t.Fatalf("预置旧产物: %v", err)
	}
	// 锚点字面是模板契约的一部分，这里直接引用质量门锚点做破坏。
	broken := strings.Replace(raw, "{{装配生成:质量门要点}}", "", 1)
	writeSeedTemplate(t, skillDir, broken)
	if err := seedFindingDoctrineSkill(skillDir); err == nil {
		t.Fatal("锚点缺失必须装配失败")
	}
	if _, err := os.Stat(outPath); !os.IsNotExist(err) {
		t.Fatal("装配失败后旧 SKILL.md 必须被删除")
	}
}

func TestSeedFindingDoctrineMissingTemplateSkips(t *testing.T) {
	skillDir, _ := seedFixture(t)
	if err := seedFindingDoctrineSkill(skillDir); err != nil {
		t.Fatalf("模板缺失应跳过不报错: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "finding-audit", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatal("模板缺失不应产出 SKILL.md")
	}
}
