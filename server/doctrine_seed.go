package server

import (
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/Autumn-27/artex/agent"
)

// seedFindingDoctrineSkill 装配 finding-audit 教义（E-08，0.15.173）：
// 读 SKILL.template.md（锚点占位）→ AssembleFindingDoctrine（从门规则常量单源
// 生成注入）→ 写 SKILL.md 供 skill 加载器正常加载。
//
// fail-closed 纪律：模板缺失/锚点被改坏/装配失败 → 记错误日志且**不产 SKILL.md**
//（旧产物也不保留——半份教义比没有教义更危险），该 Skill 不被加载，服务绝不
// 静默带病运行。每次启动重装：门规则改一处，教义自动跟随（卡面验收）。
func seedFindingDoctrineSkill(skillDir string) error {
	dir := filepath.Join(skillDir, "finding-audit")
	tmplPath := filepath.Join(dir, "SKILL.template.md")
	raw, err := os.ReadFile(tmplPath)
	if err != nil {
		// 模板缺失：记日志不阻断启动（该 Skill 本就不存在，无静默带病问题）。
		log.Printf("[doctrine] finding-audit 模板缺失（%s），跳过装配: %v", tmplPath, err)
		return nil
	}
	outPath := filepath.Join(dir, "SKILL.md")
	assembled, err := agent.AssembleFindingDoctrine(string(raw))
	if err != nil {
		// 锚点被改坏：删掉旧产物拒绝加载该 Skill，错误上日志——不静默带病。
		_ = os.Remove(outPath)
		return fmt.Errorf("finding-audit 教义装配失败（已拒绝加载该 Skill）: %w", err)
	}
	if err := os.WriteFile(outPath, []byte(assembled), 0o644); err != nil {
		return fmt.Errorf("写 finding-audit SKILL.md: %w", err)
	}
	log.Printf("[doctrine] finding-audit 教义已装配（门规则常量单源生成）")
	return nil
}
