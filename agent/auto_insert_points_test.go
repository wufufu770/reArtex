package agent

import (
	"os"
	"testing"
)

// TestAutoInsertPointsOnDisk 钉住 AUTO-12 插入点表：表内每行的模块路径必须
// 真实存在于仓库——表是磁盘现状的投影，模块改名/移动而表未更新 = 红。
func TestAutoInsertPointsOnDisk(t *testing.T) {
	if len(autoInsertPoints) == 0 {
		t.Fatal("插入点表为空（表被清空=现状核对失效）")
	}
	for _, row := range autoInsertPoints {
		if _, err := os.Stat("../" + row.path); err != nil {
			t.Errorf("插入点表行与磁盘不符：%s（%v）——模块改名/移动须同步更新 autoInsertPoints 表", row.path, err)
		}
		switch row.status {
		case "已实现", "部分", "待核对":
		default:
			t.Errorf("插入点表 %s 状态值非法: %q（允许 已实现/部分/待核对）", row.path, row.status)
		}
	}
	// 关键承接锚点的符号级验证（AUTO-11 契约已证主循环面，这里补插入点面）：
	// planner.go 的计划读写与 engine/worker/supervisor 的存在由磁盘行覆盖，
	// agent 包内符号已由编译期锚点与既有测试覆盖，不重复。
}

// TestAutoInsertPointsBudgetConflictRegistered 钉住预算冲突登记的在位：
// 卡面「按 difficulty+depth 推导预算」与操作员配置硬上限的冲突必须保持
// 已登记状态——登记行被删 = 冲突被静默吞掉 = 红。
func TestAutoInsertPointsBudgetConflictRegistered(t *testing.T) {
	found := false
	for _, row := range autoInsertPoints {
		if row.path == "agent/budget.go" && row.nextCard != "" && row.nextCard != "无" {
			found = true
		}
	}
	if !found {
		t.Fatal("budget.go 行的冲突登记被删（预算 depth 推导 vs 操作员硬上限须显式登记待拍板）")
	}
}
