package evolution

import (
	"fmt"
)

// apiroutes 的工具特权约束面（卡 CRSI-25：8.1 API 卡面②）。
//
// 卡面对账：卡面骨架中的九条 /api/evolution/* 路由从未在本仓注册、前端亦 0 引用，
// 对应孤儿路由注册表（APIRoute / EvolutionAPIRoutes / KnownAPIRoute /
// RoutePurposeOf / APIRoutesSelfCheck）已清理；保留被 phase4.go 实际调用的
// 特权约束机器面（角色特权矩阵 + 禁令闸 + 晋升双条件闸）。

// APICallerRole 四角色（特权闸判定锚）。
const (
	RoleOperator = "operator" // 人工操作员
	RoleProposer = "proposer"
	RoleSelector = "selector"
	RolePromoter = "promoter" // promoter.go 晋升执行者
)

// APIAction 五动作键（特权闸管辖面）。
const (
	ActionStop                 = "stop"
	ActionReEvaluate           = "re_evaluate"
	ActionPromote              = "promote"
	ActionPublishHarness       = "publish_harness"
	ActionModifySecurityPolicy = "modify_security_policy"
)

// roleActions 是角色→允许动作表（卡面②机器面）：
//   - operator：stop/re-evaluate；
//   - promoter：promote（且仅在 selector accepted 后，见 PromoteGate）；
//   - proposer/selector：零写动作——「不应拥有调用 API 直接晋升、发布或修改
//     安全策略的工具」（三动作 promote/publish_harness/modify_security_policy
//     对两角色永拒）。
var roleActions = map[string][]string{
	RoleOperator: {ActionStop, ActionReEvaluate},
	RolePromoter: {ActionPromote},
	RoleProposer: {},
	RoleSelector: {},
}

// RoleAllowed 报告角色可执行动作（privilege matrix）。
func RoleAllowed(role, action string) bool {
	for _, a := range roleActions[role] {
		if a == action {
			return true
		}
	}
	return false
}

// RejectForbiddenTools 特权禁令闸（卡面②）：proposer/selector 触碰三特权动
// 作任一即拒——返回哨兵级错误信息（直接晋升/发布/改安全策略工具不存在于两角
// 色）。
func RejectForbiddenTools(role string, actions []string) error {
	if role != RoleProposer && role != RoleSelector {
		return fmt.Errorf("禁令闸只适用 proposer/selector: %s", role)
	}
	for _, a := range actions {
		switch a {
		case ActionPromote, ActionPublishHarness, ActionModifySecurityPolicy:
			return fmt.Errorf("%s 不应拥有 %s 工具（直接晋升/发布/修改安全策略不得经此角色）", role, a)
		}
	}
	return nil
}

// PromoteGate 晋升双条件闸（卡面②逐字）：「晋升只由 promoter.go 在确定性
// selector 返回 accepted 后执行」——①角色=promoter；②selectorAccepted=true。
// 双条件缺一拒。
func PromoteGate(role string, selectorAccepted bool) error {
	if role != RolePromoter {
		return fmt.Errorf("晋升只由 promoter 执行（promoter.go）: role=%s", role)
	}
	if !selectorAccepted {
		return fmt.Errorf("确定性 selector 未返回 accepted 不得晋升")
	}
	return nil
}
