package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// TestPlannerFloorViolation 钉住硬底线确定性闸的判定口径（全部按图，不看模型自述）：
//
//	nil store            → 不可判定（ok=false，闸不动作）
//	无目标                → 不违反（没有未达成目标可推进）
//	open 目标 + 无在途意图 → 违反
//	有 open 意图          → 不违反
//	意图转 done           → 又违反
//	paused 意图           → 不违反（刻意比提示词保守）
//	目标标不可达          → 不违反（与 unreachableGoalsFloorClause 同口径）
//	目标 met / abandoned  → 不违反
func TestPlannerFloorViolation(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	if v, ok := plannerFloorViolation(nil); v || ok {
		t.Fatalf("nil store 应不可判定: violated=%v ok=%v", v, ok)
	}

	stamp := time.Now().UnixNano()
	task, err := d.CreateTaskWithOptions(fmt.Sprintf("planner-floor-%d", stamp), "验证硬底线闸", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	es := d.Exploration(task.ExplorationID)
	check := func(step string, wantViolated bool) {
		t.Helper()
		v, ok := plannerFloorViolation(es)
		if !ok {
			t.Fatalf("%s: 应可判定", step)
		}
		if v != wantViolated {
			t.Fatalf("%s: violated=%v want %v", step, v, wantViolated)
		}
	}

	check("无目标", false)

	goalID, err := es.AddNode(db.KindGoal, map[string]any{"text": "拿下旗标", "criteria": "看到 flag"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("建目标失败: %v", err)
	}
	check("open 目标 + 无在途意图", true)

	intentID, err := es.AddNode(db.KindIntent, map[string]any{"summary": "先扫一遍入口"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图失败: %v", err)
	}
	check("有 open 意图", false)

	setIntentState := func(state string) {
		t.Helper()
		if _, err := d.Exec(`UPDATE exploration_nodes SET state=$2 WHERE id=$1`, intentID, state); err != nil {
			t.Fatalf("改意图状态失败: %v", err)
		}
	}
	setIntentState("done")
	check("意图转 done", true)
	setIntentState("paused")
	check("paused 意图仍算在途", false)
	setIntentState("done")

	if _, err := d.Exec(`UPDATE exploration_nodes SET blocked_reason=$2 WHERE id=$1`, goalID, "需要人工授权"); err != nil {
		t.Fatalf("标不可达失败: %v", err)
	}
	check("目标已标不可达", false)
	if _, err := d.Exec(`UPDATE exploration_nodes SET blocked_reason='' WHERE id=$1`, goalID); err != nil {
		t.Fatalf("清不可达失败: %v", err)
	}

	for _, state := range []string{"met", "abandoned"} {
		if _, err := d.Exec(`UPDATE exploration_nodes SET state=$2 WHERE id=$1`, goalID, state); err != nil {
			t.Fatalf("改目标状态失败: %v", err)
		}
		check("目标 "+state, false)
	}
}

// TestPlannerFloorCorrectiveInput 钉住纠正轮文案的两条边界：必须给出 add_intent
// 这条正路；宿主没接 mark_goal_unreachable 时不得给模型指一条它手上没有的路。
func TestPlannerFloorCorrectiveInput(t *testing.T) {
	with := plannerFloorCorrectiveInput(true)
	if !strings.Contains(with, "add_intent") || !strings.Contains(with, "mark_goal_unreachable") {
		t.Fatalf("纠正轮应同时给出两条出路: %s", with)
	}
	without := plannerFloorCorrectiveInput(false)
	if !strings.Contains(without, "add_intent") {
		t.Fatalf("纠正轮必须给出 add_intent 正路: %s", without)
	}
	if strings.Contains(without, "mark_goal_unreachable") {
		t.Fatalf("宿主未接线时不得提 mark_goal_unreachable: %s", without)
	}
}
