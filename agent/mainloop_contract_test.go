package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// TestMainLoopContractSelfCheck 钉住 AUTO-11 主循环契约的常驻锚点：
// Skill（③ 按需加载）与 batch_tools（⑤ 批量执行）必须在常驻清单、清单不破
// 硬上限、norma SearchExtraTools（④ 按需解锁）在位——锚点被拆 = 契约红。
func TestMainLoopContractSelfCheck(t *testing.T) {
	if err := MainLoopContractSelfCheck(); err != nil {
		t.Fatalf("主循环契约自检失败: %v", err)
	}
	if actool.SearchExtraToolsName != "SearchExtraTools" {
		t.Fatalf("按需解锁入口名漂移: %q", actool.SearchExtraToolsName)
	}
	if LeanCoreCount() > LeanCoreMaxTools {
		t.Fatalf("常驻清单 %d 破硬上限 %d", LeanCoreCount(), LeanCoreMaxTools)
	}
}

// TestMainLoopContractAnchorRemovalIsCaught 变异面反向验证：把锚点从常驻
// 清单拆掉必须被自检抓住（直接构造缺失场景调用内部检查语义——通过复制
// 检查逻辑不可取，改为验证自检函数对清单的真实依赖：临时换清单，还原后
// 必须恢复原状）。
func TestMainLoopContractAnchorRemovalIsCaught(t *testing.T) {
	original := append([]string(nil), LeanCoreTools...)
	defer func() { LeanCoreTools = original }()
	LeanCoreTools = []string{"Edit", "Read", "Grep"} // 模拟锚点被拆
	err := MainLoopContractSelfCheck()
	if err == nil || !strings.Contains(err.Error(), "锚点缺失") {
		t.Fatalf("锚点被拆应报「锚点缺失」: %v", err)
	}
}

// TestMainLoopContractStructuredAnchors 编译期锚点的运行时补充：契约引用
// 的结构化面（Plan DAG/收尾闸/预算）真实存在且形状可用（零值行为可查，
// 不需要真库）。
func TestMainLoopContractStructuredAnchors(t *testing.T) {
	var store *db.PlanStore = nil // ② 计划存储类型在位（真库行为归 D-02 自身测试）
	if store != nil {
		t.Fatal("空存储应为 nil（类型锚点断言）")
	}
	var runner *BudgetRunner = &BudgetRunner{} // ⑧ 预算冻结面在位
	if runner.Frozen() {
		t.Fatal("空预算 runner 不应冻结")
	}
	// ⑧ 收尾闸：UnmetGoalsByTask 以方法表达式在契约文件编译期引用钉住；
	// 此处钉未达成目标的载荷形状在位（收尾时逐条交代的载体）。
	var _ db.UnmetGoal
}
