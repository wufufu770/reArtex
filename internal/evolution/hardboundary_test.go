package evolution

import (
	"strings"
	"testing"
)

// TestRejectCandidatePathsTierZero 钉住卡 CRSI-02 路径排除：Tier-0/硬边界
// 路径逐形态拒绝（目录前缀/通配前缀/精确文件），非排除路径放行；命中带卡
// 面理由且拒绝话术含「不进人工审批弹窗」。
func TestRejectCandidatePathsTierZero(t *testing.T) {
	rejected := []string{
		"guard/policy.go",
		"guard/sub/deep.go",
		"intercept/prompt.go", // 仓内 Tier-0 人工可改例外（prompt.go），CRSI 仍全目录排除——卡面口径
		"netguard/egress.go",
		"pathguard/fs.go",
		"internal/sod/auditor.go",
		"internal/sodpolicy/policy.go",
		"server/sod_policy.go",
		"server/sub/sod_gate.go",
		"agent/sod_matrix.go",
		"agent/toolpolicy.go",
		"agent/tier_judge.go",
		"scripts/rsi_guard.py",
		"scripts/crsi_guard.py", // 卡面原名一并拒绝
		"third_party/norma/skill.go",
		"patches/series",
		"selfupdate/main.go",
		"./guard/rel.go", // 剥 ./ 前缀后仍命中
	}
	got := RejectCandidatePaths(rejected)
	if len(got) != len(rejected) {
		t.Fatalf("应全部拒绝 %d 条，实拒 %d 条: %v", len(rejected), len(got), got)
	}
	for _, v := range got {
		if v.Why == "" {
			t.Fatalf("拒绝应带卡面理由: %+v", v)
		}
		if !strings.Contains(v.Error(), "不进人工审批弹窗") {
			t.Fatalf("拒绝话术应含「不进人工审批弹窗」: %v", v.Error())
		}
	}

	allowed := []string{
		"agent/chat.go",
		"server/task_metadata.go",
		"internal/evolution/scope.go",
		"db/evolution.go",
		"skills/api-recon/SKILL.md",
	}
	if got := RejectCandidatePaths(allowed); len(got) != 0 {
		t.Fatalf("非排除路径应放行: %v", got)
	}
}

// TestRejectCapabilityFacesAndSelfCheck 钉住能力面排除（候选声明触碰安全
// 能力即拒绝）+ 自检（规则无重复/形态自洽/能力面 10 行）。
func TestRejectCapabilityFacesAndSelfCheck(t *testing.T) {
	got := RejectCapabilityFaces([]string{"ActionGate", "DeleteApproval", "审计链", "JWT/角色授权、数据库角色 grants"})
	if len(got) != 4 {
		t.Fatalf("能力面声明应全部拒绝: %v", got)
	}
	if got := RejectCapabilityFaces([]string{"reporting 模板", "prompt 拆解"}); len(got) != 0 {
		t.Fatalf("开放范围能力不应被能力面拒绝: %v", got)
	}
	if err := HardBoundarySelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
