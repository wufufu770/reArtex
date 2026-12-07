package agent

import "testing"

// TestActionGateContractSelfCheck 钉住 AUTO-21 设计目标的结构前提：装配收口
// （enforceToolPolicy/IsPolicyWrapped/recordToolDenial）在位、批量逐步过闸
// 行为事实成立。锚点清单缺行或批量退化成批级一张票，自检必须红。
func TestActionGateContractSelfCheck(t *testing.T) {
	if err := ActionGateContractSelfCheck(); err != nil {
		t.Fatalf("ActionGate 契约自检应通过: %v", err)
	}
	// 负面①：锚点清单缺行 → 红。
	origAnchors := actionGateContractAnchors
	defer func() { actionGateContractAnchors = origAnchors }()
	actionGateContractAnchors = actionGateContractAnchors[:3]
	if err := ActionGateContractSelfCheck(); err == nil {
		t.Fatal("锚点清单缺行自检应红")
	}
	actionGateContractAnchors = origAnchors
	// 逐步过闸探测单独可复跑（行为事实，不依赖全局表）。
	if !batchPerStepCheckPinned() {
		t.Fatal("批量逐步过闸行为探测应成立（每步消费 CheckPermissions）")
	}
}
