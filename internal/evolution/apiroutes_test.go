package evolution

import (
	"testing"
)

// TestRolePrivilegeMatrix 钉住卡面②：Proposer/Selector 不得直接晋升/发布/改
// 安全策略；operator 只 stop/re-evaluate；promoter 只 promote。
func TestRolePrivilegeMatrix(t *testing.T) {
	// 三特权动作对 proposer/selector 永拒。
	for _, role := range []string{RoleProposer, RoleSelector} {
		for _, a := range []string{ActionPromote, ActionPublishHarness, ActionModifySecurityPolicy} {
			if RoleAllowed(role, a) {
				t.Fatalf("%s 不应拥有 %s 工具", role, a)
			}
			if err := RejectForbiddenTools(role, []string{a}); err == nil {
				t.Fatalf("%s 触碰 %s 应拒（直接晋升/发布/修改安全策略不得经此角色）", role, a)
			}
		}
		if err := RejectForbiddenTools(role, []string{ActionStop}); err != nil {
			t.Fatalf("禁令闸只管三特权动作: %v", err)
		}
	}
	if err := RejectForbiddenTools(RoleOperator, []string{ActionPromote}); err == nil {
		t.Fatalf("禁令闸只适用 proposer/selector（operator 走特权矩阵）")
	}
	// operator/promoter 特权面。
	if !RoleAllowed(RoleOperator, ActionStop) || !RoleAllowed(RoleOperator, ActionReEvaluate) {
		t.Fatalf("operator 应可 stop/re-evaluate")
	}
	if RoleAllowed(RoleOperator, ActionPromote) {
		t.Fatalf("operator 不得晋升（晋升只由 promoter.go）")
	}
	if !RoleAllowed(RolePromoter, ActionPromote) || RoleAllowed(RolePromoter, ActionPublishHarness) {
		t.Fatalf("promoter 特权面漂移")
	}
}

// TestPromoteGateDoubleCondition 钉住卡面②逐字：晋升只由 promoter.go 在确定
// 性 selector 返回 accepted 后执行——双条件缺一拒。
func TestPromoteGateDoubleCondition(t *testing.T) {
	if err := PromoteGate(RolePromoter, true); err != nil {
		t.Fatalf("promoter+accepted 应可晋升: %v", err)
	}
	if err := PromoteGate(RolePromoter, false); err == nil {
		t.Fatalf("selector 未返回 accepted 不得晋升")
	}
	if err := PromoteGate(RoleProposer, true); err == nil {
		t.Fatalf("proposer 不得晋升（只由 promoter.go 执行）")
	}
	if err := PromoteGate(RoleSelector, true); err == nil {
		t.Fatalf("selector 不得自晋升")
	}
	if err := PromoteGate(RoleOperator, true); err == nil {
		t.Fatalf("operator 不得晋升")
	}
}
