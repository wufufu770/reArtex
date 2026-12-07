package server

// AUTO-38（12.3 发布顺序）合同测试：六步顺序冻结+承载/旋钮逐步非空+第 6 条
// 不变量（flag 可回滚拓扑、删除安全闸绝不回滚）的两态确定性核+活值核。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// TestAutoRolloutPlanShape 六步卡面原文顺序冻结：步序 1..6 连续、Name 与
// 卡面六条逐行对齐、Carrier/Rollback 非空；步 1 的 rollback 载明「不回滚」
// 结构面；步 2/3/5 载明可回滚 env 旋钮名；全文不得出现「关闭删除闸」形态
// 的旋钮（DELETE_APPROVAL_REQUIRED 只能以「不生效/不可回滚」语境出现）。
func TestAutoRolloutPlanShape(t *testing.T) {
	plan := autoRolloutPlan()
	if len(plan) != 6 {
		t.Fatalf("发布顺序应六步: got %d", len(plan))
	}
	wantNames := []string{
		"内部靶场先启用 ActionGate 与 DeleteApproval",
		"启用 single 主 agent，但暂时不启用自动派生，先跑 10 个 Golden Eval",
		"开启 difficulty/depth AUTO",
		"开启渐进披露与 Skill 合并",
		"最后开启 Topology Router 和 specialist",
		"每一阶段都可通过 feature flag 回滚执行拓扑，不回滚删除安全闸",
	}
	for i, s := range plan {
		if s.Order != i+1 {
			t.Fatalf("步 %d 步序 = %d（顺序冻结不得重排）", i+1, s.Order)
		}
		if s.Name != wantNames[i] {
			t.Fatalf("步 %d Name 与卡面不符: got %q want %q", i+1, s.Name, wantNames[i])
		}
		if strings.TrimSpace(s.Carrier) == "" || strings.TrimSpace(s.Rollback) == "" {
			t.Fatalf("步 %d Carrier/Rollback 不得为空", i+1)
		}
	}
	if !strings.Contains(plan[0].Rollback, "不回滚") {
		t.Fatalf("步 1 是结构安全面，rollback 应载明不回滚: %q", plan[0].Rollback)
	}
	for _, idx := range []int{1, 2, 4} { // 步 2/3/5（下标 1/2/4）有 flag 旋钮
		if !strings.Contains(plan[idx].Rollback, "ARTEX_") {
			t.Fatalf("步 %d 应载明 env 旋钮名: %q", idx+1, plan[idx].Rollback)
		}
	}
	// 不变量面：任何一步的 rollback 都不得把删除闸写成「可关」。
	for _, s := range plan {
		low := s.Rollback
		if strings.Contains(low, "DELETE_APPROVAL_REQUIRED=") &&
			!strings.Contains(low, "不生效") && !strings.Contains(low, "不可回滚") {
			t.Fatalf("步 %d 出现删除闸可关形态的旋钮描述: %q", s.Order, low)
		}
	}
}

// TestAutoRolloutSelfCheck 第 6 条不变量两态核：删除闸恒真=过；删除闸
// false= invariant 红（第 1 步失效）；配额下界 1=过；0=红。
func TestAutoRolloutSelfCheck(t *testing.T) {
	if err := AutoRolloutSelfCheck(true, 2); err != nil {
		t.Fatalf("正常态应过: %v", err)
	}
	if err := AutoRolloutSelfCheck(true, 1); err != nil {
		t.Fatalf("配额 1 应过: %v", err)
	}
	if err := AutoRolloutSelfCheck(false, 2); err == nil ||
		!strings.Contains(err.Error(), "删除安全闸不可回滚") {
		t.Fatalf("删除闸 false 应红载明不变量: %v", err)
	}
	if err := AutoRolloutSelfCheck(true, 0); err == nil ||
		!strings.Contains(err.Error(), "配额无下界") {
		t.Fatalf("配额 0 应红载明下界: %v", err)
	}
	// 活值核：仓库默认形态（结构闸恒真+配额契约）必须过；拓扑开关当前
	// 状态（开/关都是合法 rollout 形态）不影响 verify 结果。
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "false")
	if err := AutoRolloutVerify(); err != nil {
		t.Fatalf("活值核（拓扑关）应过: %v", err)
	}
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "")
	if err := AutoRolloutVerify(); err != nil {
		t.Fatalf("活值核（拓扑开）应过: %v", err)
	}
}

// TestAutoRolloutRollbackSemantics 第 6 条的行为面：拓扑旋钮关 ⇒ 派生面
// 整体回 single（ShouldDelegate 恒不派生），而删除闸在同一旋钮态下照旧
// 结构在位（db.DeleteApprovalRequired 恒真、删除闸台账纪律不受牵连）——
// 「回滚拓扑不回滚删除闸」的直接兑现。
func TestAutoRolloutRollbackSemantics(t *testing.T) {
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "false")
	if dec := agent.ShouldDelegate(agent.SpawnSignals{BranchCount: 2, BranchesShareWrites: false}); dec.Spawn {
		t.Fatalf("拓扑旋钮关仍派生: %+v", dec)
	}
	if !db.DeleteApprovalRequired() {
		t.Fatal("拓扑回滚不得牵连删除安全闸（DeleteApprovalRequired 恒真）")
	}
	// 回默认：派生面恢复（并行分支门配额 2）。
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "")
	if dec := agent.ShouldDelegate(agent.SpawnSignals{BranchCount: 2, BranchesShareWrites: false}); !dec.Spawn || dec.MaxAgents != 2 {
		t.Fatalf("旋钮回默认派生应恢复: %+v", dec)
	}
}
