package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// G3-d：已标不可达目标的确定性硬底线让位（确定性、零 DB/LLM）。
// 纯函数直接吃 []*db.Node：无匹配目标必须返回空串（正常任务零注入），
// 有匹配目标则列出每个 open+blocked_reason 目标的 id 与原样原因，并声明硬底线不适用。
func TestUnreachableGoalsFloorClause(t *testing.T) {
	// 正常路径零注入：无目标 / nil / 无 blocked_reason / 非 open / 全空白原因。
	emptyCases := []struct {
		name  string
		goals []*db.Node
	}{
		{name: "nil"},
		{name: "no goals", goals: []*db.Node{}},
		{name: "open without reason", goals: []*db.Node{{ID: 1, State: "open"}}},
		{name: "open blank reason", goals: []*db.Node{{ID: 2, State: "open", BlockedReason: "  \t\n "}}},
		{name: "met goal with reason", goals: []*db.Node{{ID: 3, State: "met", BlockedReason: "已达成不该出现"}}},
		{name: "abandoned goal with reason", goals: []*db.Node{{ID: 4, State: "abandoned", BlockedReason: "已放弃不该出现"}}},
		{name: "nil node entry", goals: []*db.Node{nil}},
	}
	for _, tc := range emptyCases {
		if got := unreachableGoalsFloorClause(tc.goals); got != "" {
			t.Fatalf("%s: want empty clause, got %q", tc.name, got)
		}
	}

	// 单个 open+reason：包含 id、原因原文、硬底线不适用语义、人工裁定与工具名。
	const reason = "目标所需入口在范围内不存在，且无可用凭据"
	got := unreachableGoalsFloorClause([]*db.Node{{ID: 42, State: "open", BlockedReason: reason}})
	if got == "" {
		t.Fatal("single unreachable goal: clause should not be empty")
	}
	for _, want := range []string{"#42", reason, "硬底线", "不适用", "人工裁定", "mark_goal_unreachable"} {
		if !strings.Contains(got, want) {
			t.Fatalf("single unreachable goal: clause missing %q: %q", want, got)
		}
	}
	if !strings.Contains(got, "不要为它们派新意图") {
		t.Fatalf("single unreachable goal: clause missing no-new-intent rule: %q", got)
	}

	// 多个 open+reason：全部列出；非 open 的带原因目标不应混入。
	multi := unreachableGoalsFloorClause([]*db.Node{
		{ID: 7, State: "open", BlockedReason: "原因甲"},
		{ID: 8, State: "open", BlockedReason: "原因乙"},
		{ID: 9, State: "met", BlockedReason: "原因丙-不应出现"},
		{ID: 10, State: "open"},
	})
	for _, want := range []string{"#7", "原因甲", "#8", "原因乙"} {
		if !strings.Contains(multi, want) {
			t.Fatalf("multi unreachable goals: clause missing %q: %q", want, multi)
		}
	}
	if strings.Contains(multi, "原因丙") || strings.Contains(multi, "#9") {
		t.Fatalf("multi unreachable goals: non-open goal leaked into clause: %q", multi)
	}

	// 超长原因：截断到 ≤200 rune 并带截断标记，不 panic，截断后的尾部不出现。
	head := strings.Repeat("甲", 200)
	tail := "TAIL-MUST-BE-CUT"
	long := head + tail
	trunc := unreachableGoalsFloorClause([]*db.Node{{ID: 55, State: "open", BlockedReason: long}})
	if trunc == "" {
		t.Fatal("long reason: clause should not be empty")
	}
	if !strings.Contains(trunc, "#55") || !strings.Contains(trunc, head) {
		t.Fatalf("long reason: clause should keep id and first 200 runes: %q", trunc)
	}
	if strings.Contains(trunc, tail) {
		t.Fatalf("long reason: clause should truncate tail: %q", trunc)
	}
	if !strings.Contains(trunc, "截断") {
		t.Fatalf("long reason: clause missing truncation marker: %q", trunc)
	}

	// 多目标中混有超长原因也不得 panic，且其它目标仍完整列出。
	mixed := unreachableGoalsFloorClause([]*db.Node{
		{ID: 61, State: "open", BlockedReason: fmt.Sprintf("%s%s", strings.Repeat("乙", 250), "CUT-ME")},
		{ID: 62, State: "open", BlockedReason: "短原因"},
	})
	for _, want := range []string{"#61", "#62", "短原因", "截断"} {
		if !strings.Contains(mixed, want) {
			t.Fatalf("mixed goals: clause missing %q: %q", want, mixed)
		}
	}
	if strings.Contains(mixed, "CUT-ME") {
		t.Fatalf("mixed goals: long reason tail not truncated: %q", mixed)
	}
}
