package evolution

import (
	"testing"
)

// TestEvolutionAPIRouteTable 钉住卡面路由表九条逐字：方法+路径+POST 面
// purpose 卡面注释；GET 七条+POST 两条；KnownAPIRoute 接线校验面。
func TestEvolutionAPIRouteTable(t *testing.T) {
	routes := EvolutionAPIRoutes()
	if len(routes) != 9 {
		t.Fatalf("路由表应九条: %d", len(routes))
	}
	wantPaths := []string{
		"/api/evolution/summary",
		"/api/evolution/runs",
		"/api/evolution/runs/{id}",
		"/api/evolution/problems",
		"/api/evolution/problems/{id}",
		"/api/evolution/attempts/{id}",
		"/api/evolution/lineage/{sha}",
		"/api/evolution/stop",
		"/api/evolution/re-evaluate/{id}",
	}
	wantMethods := []string{"GET", "GET", "GET", "GET", "GET", "GET", "GET", "POST", "POST"}
	for i := range wantPaths {
		if routes[i].Path != wantPaths[i] || routes[i].Method != wantMethods[i] {
			t.Fatalf("路由第 %d 条应逐字: %+v", i+1, routes[i])
		}
	}
	// 卡面注释逐字（purpose 面）。
	if routes[4].Purpose != "SIM 全历史与所有 attempts" {
		t.Fatalf("problems/{id} purpose 卡面逐字: %q", routes[4].Purpose)
	}
	if routes[5].Purpose != "manifest、diff、各 evaluator 结果" {
		t.Fatalf("attempts/{id} purpose 卡面逐字: %q", routes[5].Purpose)
	}
	if routes[6].Purpose != "谁产生、继承、晋升或回滚了此 SHA" {
		t.Fatalf("lineage/{sha} purpose 卡面逐字: %q", routes[6].Purpose)
	}
	if routes[7].Purpose != "operator 停止当前演化 run" || !routes[7].Write {
		t.Fatalf("stop 面卡面逐字: %+v", routes[7])
	}
	if routes[8].Purpose != "对已有 run/candidate 重跑评测" || !routes[8].Write {
		t.Fatalf("re-evaluate 面卡面逐字: %+v", routes[8])
	}
	if !KnownAPIRoute("GET", "/api/evolution/summary") || KnownAPIRoute("DELETE", "/api/evolution/summary") {
		t.Fatalf("KnownAPIRoute 方法面对照")
	}
	if RoutePurposeOf("/api/evolution/lineage/{sha}") == "" {
		t.Fatalf("purpose 查询面应非空")
	}
}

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
	if err := APIRoutesSelfCheck(); err != nil {
		t.Fatalf("api routes 自检: %v", err)
	}
}
