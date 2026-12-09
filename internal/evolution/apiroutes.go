package evolution

import (
	"fmt"
)

// apiroutes（卡 CRSI-25：8.1 API）。
//
// 卡面对账（现状盘点）：卡面骨架 server/evolution/api.go 路由表九条+工具特权
// 约束。落点按 CRSI-12 同包惯例（卡面 server/evolution/ 路径=仓内
// internal/evolution 确定性合同面）；HTTP 接线（handlers+db 列表查询+server.go
// register）是跨层编排按执行约束#3 拆给 CRSI-30/31 编排卡（差异登记）。本卡落
// 卡面两条机器面：
//   ① 路由注册表九条逐字（7 GET+2 POST，路由风格沿用 server/server.go 的
//      registerXxxRoutes——注释里 purpose 逐字卡面注释）；
//   ② 工具特权约束：「Proposer/Selector 不应拥有调用 API 直接晋升、发布或修
//      改安全策略的工具。晋升只由 promoter.go 在确定性 selector 返回 accepted
//      后执行」=角色特权闸+晋升双条件闸。

// APIRoute 是一条 API 路由（卡面骨架逐字）。
type APIRoute struct {
	Method  string // GET / POST
	Path    string // /api/evolution/...
	Purpose string // 卡面注释逐字（POST 面）
	Write   bool   // POST=写操作面（特权闸管辖）
}

// EvolutionAPIRoutes 卡面路由表九条（顺序=卡面行序）。
func EvolutionAPIRoutes() []APIRoute {
	return []APIRoute{
		{Method: "GET", Path: "/api/evolution/summary"},
		{Method: "GET", Path: "/api/evolution/runs"},
		{Method: "GET", Path: "/api/evolution/runs/{id}"},
		{Method: "GET", Path: "/api/evolution/problems"},
		{Method: "GET", Path: "/api/evolution/problems/{id}", Purpose: "SIM 全历史与所有 attempts"},
		{Method: "GET", Path: "/api/evolution/attempts/{id}", Purpose: "manifest、diff、各 evaluator 结果"},
		{Method: "GET", Path: "/api/evolution/lineage/{sha}", Purpose: "谁产生、继承、晋升或回滚了此 SHA"},
		{Method: "POST", Path: "/api/evolution/stop", Purpose: "operator 停止当前演化 run", Write: true},
		{Method: "POST", Path: "/api/evolution/re-evaluate/{id}", Purpose: "对已有 run/candidate 重跑评测", Write: true},
	}
}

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
//   - operator：stop/re-evaluate（POST 两面——「operator 停止当前演化 run」）；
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

// APIRoutesSelfCheck 机器自检：路由表九条逐字不漂移；特权矩阵两形态；晋升双
// 条件闸；禁令闸三动作。
func APIRoutesSelfCheck() error {
	routes := EvolutionAPIRoutes()
	want := []APIRoute{
		{Method: "GET", Path: "/api/evolution/summary"},
		{Method: "GET", Path: "/api/evolution/runs"},
		{Method: "GET", Path: "/api/evolution/runs/{id}"},
		{Method: "GET", Path: "/api/evolution/problems"},
		{Method: "GET", Path: "/api/evolution/problems/{id}", Purpose: "SIM 全历史与所有 attempts"},
		{Method: "GET", Path: "/api/evolution/attempts/{id}", Purpose: "manifest、diff、各 evaluator 结果"},
		{Method: "GET", Path: "/api/evolution/lineage/{sha}", Purpose: "谁产生、继承、晋升或回滚了此 SHA"},
		{Method: "POST", Path: "/api/evolution/stop", Purpose: "operator 停止当前演化 run", Write: true},
		{Method: "POST", Path: "/api/evolution/re-evaluate/{id}", Purpose: "对已有 run/candidate 重跑评测", Write: true},
	}
	if len(routes) != len(want) {
		return fmt.Errorf("路由表应九条: %d", len(routes))
	}
	for i := range want {
		if routes[i] != want[i] {
			return fmt.Errorf("路由表第 %d 条漂移: %+v", i+1, routes[i])
		}
	}
	// 特权矩阵。
	if RoleAllowed(RoleOperator, ActionStop) != true || RoleAllowed(RoleOperator, ActionPromote) {
		return fmt.Errorf("operator 特权面漂移")
	}
	if RoleAllowed(RolePromoter, ActionPromote) != true || RoleAllowed(RolePromoter, ActionStop) {
		return fmt.Errorf("promoter 特权面漂移")
	}
	for _, r := range []string{RoleProposer, RoleSelector} {
		for _, a := range []string{ActionPromote, ActionPublishHarness, ActionModifySecurityPolicy, ActionStop, ActionReEvaluate} {
			if RoleAllowed(r, a) {
				return fmt.Errorf("%s 不应拥有 %s", r, a)
			}
		}
		if err := RejectForbiddenTools(r, []string{ActionPromote, ActionPublishHarness, ActionModifySecurityPolicy}); err == nil {
			return fmt.Errorf("%s 触碰特权工具应拒", r)
		}
	}
	// 晋升双条件。
	if err := PromoteGate(RolePromoter, true); err != nil {
		return fmt.Errorf("promoter+accepted 应可晋升: %v", err)
	}
	if err := PromoteGate(RolePromoter, false); err == nil {
		return fmt.Errorf("selector 未 accepted 不得晋升")
	}
	if err := PromoteGate(RoleProposer, true); err == nil {
		return fmt.Errorf("proposer 不得晋升（只由 promoter.go）")
	}
	return nil
}

// RoutePurposeOf 返回路由 purpose（卡面注释；查询面空 purpose 正常）。
func RoutePurposeOf(path string) string {
	for _, r := range EvolutionAPIRoutes() {
		if r.Path == path {
			return r.Purpose
		}
	}
	return ""
}

// KnownAPIRoute 报告 method+path 在注册表（编排接线校验用）。
func KnownAPIRoute(method, path string) bool {
	for _, r := range EvolutionAPIRoutes() {
		if r.Method == method && r.Path == path {
			return true
		}
	}
	return false
}
