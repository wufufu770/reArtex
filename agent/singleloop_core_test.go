package agent

// H-02 精益常驻核心测试：常驻清单钉死（数量硬上限 + 名单）、StripToLeanCore
// 收敛语义、SelfCheck 报警通道。

import (
	"reflect"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func TestLeanCoreListPinned(t *testing.T) {
	// 清单与本仓现实钉死（排序稳定）：8 个 = 上限 8（满员）。新增常驻工具 =
	// 改 cap + 清单 + 这里 + 评审（卡面纪律：防「常驻」膨胀回几十个）。
	// H-11（0.15.208）：batch_tools 入列第 8 席（原 tool_search 预留席兑现——
	// H-09 最终用 norma 自带 SearchExtraTools，未新增常驻元工具）。
	want := []string{"Edit", "Glob", "Grep", "Read", "Skill", "Write", "propose_task_escalation", "batch_tools"}
	if !reflect.DeepEqual(LeanCoreTools, want) {
		t.Fatalf("常驻清单漂移：want %v got %v", want, LeanCoreTools)
	}
	if len(LeanCoreTools) != LeanCoreMaxTools {
		t.Fatalf("常驻应恰好满员 %d/%d（预留容量已兑现，再增须改 cap）", len(LeanCoreTools), LeanCoreMaxTools)
	}
	if len(LeanCoreTools) > LeanCoreMaxTools {
		t.Fatalf("常驻 %d 个 > 上限 %d", len(LeanCoreTools), LeanCoreMaxTools)
	}
	if LeanCoreCount() != len(LeanCoreTools) {
		t.Fatalf("LeanCoreCount 应与清单一致")
	}
	if err := LeanCoreSelfCheck(); err != nil {
		t.Fatalf("当前清单应通过自检: %v", err)
	}
}

func TestLeanCoreSelfCheckRejectsNinth(t *testing.T) {
	// 卡面验收 1 后半：常驻清单涨到 9 个时自检失败（现清单 7 个，补 2 个越线）。
	orig := LeanCoreTools
	defer func() { LeanCoreTools = orig }()
	LeanCoreTools = append(append([]string{}, orig...), "tool_search", "amber_memory")
	if err := LeanCoreSelfCheck(); err == nil {
		t.Fatal("9 个常驻工具应触发自检失败")
	}
}

func TestStripToLeanCore(t *testing.T) {
	base := []actool.CoreTool{
		fakeTool{name: "Read"}, fakeTool{name: "Write"}, fakeTool{name: "Edit"},
		fakeTool{name: "MultiEdit"}, fakeTool{name: "LS"}, fakeTool{name: "Glob"},
		fakeTool{name: "Grep"}, fakeTool{name: "Bash"}, fakeTool{name: "Sleep"},
		fakeTool{name: "spawn_task"}, fakeTool{name: "propose_task_escalation"},
		fakeTool{name: "Skill"}, fakeTool{name: "list_assets"}, fakeTool{name: "mcp__x__y"},
	}
	got := StripToLeanCore(base, SessionModeSingleLoop)
	// 常驻清单内的全保留（含 UI 提案卡），清单外的全剥（含 spawn_task——它由
	// H-01 的 StripSpawnTools 先剥，这里再兜一层）。
	want := []string{"Read", "Write", "Edit", "Glob", "Grep", "propose_task_escalation", "Skill"}
	if !reflect.DeepEqual(namesOf(got), want) {
		t.Fatalf("收敛后应 = %v，得到 %v", want, namesOf(got))
	}
	// 非单循环原样透传。
	all := StripToLeanCore(base, "")
	if len(all) != len(base) {
		t.Fatalf("非单循环应透传 %d 件，得到 %d 件", len(base), len(all))
	}
	// nil/空面不 panic。
	if got := StripToLeanCore(nil, SessionModeSingleLoop); len(got) != 0 {
		t.Fatalf("空面应返回空: %v", got)
	}
}

func TestStripToLeanCoreKeepsAbsentTools(t *testing.T) {
	// 常驻清单里的工具 absent 时（如无 skills 目录 ⇒ 无 Skill 元工具）不报错，
	// 面就是「清单 ∩ 实际存在」。
	base := []actool.CoreTool{fakeTool{name: "Read"}, fakeTool{name: "Bash"}}
	got := StripToLeanCore(base, SessionModeSingleLoop)
	if !reflect.DeepEqual(namesOf(got), []string{"Read"}) {
		t.Fatalf("应只保留存在的常驻工具，得到 %v", namesOf(got))
	}
}
