package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// G3-c：planner 的 mark_goal_unreachable 工具契约。
// 只做确定性断言（不触任何 LLM）；覆盖未接线、参数/节点校验、成功回调、
// list_goals 缓存写后失效，以及 graph_overview 的 blocked_reason 投影。
func TestMarkGoalUnreachableTool(t *testing.T) {
	d := testDB(t)
	defer d.Close()

	stamp := time.Now().UnixNano()
	task, err := d.CreateTaskWithOptions(fmt.Sprintf("g3c-unreachable-%d", stamp), "目标不可达", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	es := d.Exploration(task.ExplorationID)
	ts := NewToolSet(es, "planner")
	ts.SetTaskID(task.ID)

	goalID, err := es.AddNode(db.KindGoal, map[string]any{"text": "目标甲", "criteria": "看到证据"}, 0, "open", "human", nil)
	if err != nil {
		t.Fatalf("add open goal: %v", err)
	}
	metGoalID, err := es.AddNode(db.KindGoal, map[string]any{"text": "已达成目标"}, 0, "met", "human", nil)
	if err != nil {
		t.Fatalf("add met goal: %v", err)
	}
	intentID, err := es.AddNode(db.KindIntent, map[string]any{"summary": "不是目标"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("add intent: %v", err)
	}

	call := func(payload map[string]any) actool.Result {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		res, err := ts.markGoalUnreachableTool().Call(context.Background(), raw, nil)
		if err != nil {
			t.Fatalf("mark_goal_unreachable Call error: %v", err)
		}
		return res
	}

	// 1) 回调未接线：明确报错，不 panic、不静默成功。
	if res := call(map[string]any{"goal_id": goalID, "reason": "缺少可用凭据"}); !res.IsError || !strings.Contains(res.Flatten(), "宿主未接线") {
		t.Fatalf("未接线应报宿主未接线错误: isError=%v text=%q", res.IsError, res.Flatten())
	}

	var calls int
	var gotID int64
	var gotReason string
	ts.markGoalUnreachable = func(id int64, reason string) error {
		calls++
		gotID, gotReason = id, reason
		return nil
	}

	// 2) goal_id 指向非 goal 节点 → 报错且不调回调。
	if res := call(map[string]any{"goal_id": intentID, "reason": "不可达"}); !res.IsError || !strings.Contains(res.Flatten(), "goal") || calls != 0 {
		t.Fatalf("非 goal 节点应拒绝: isError=%v text=%q calls=%d", res.IsError, res.Flatten(), calls)
	}

	// 3) goal_id 指向已 met 的 goal → 报错且不调回调。
	if res := call(map[string]any{"goal_id": metGoalID, "reason": "不可达"}); !res.IsError || !strings.Contains(res.Flatten(), "open") || calls != 0 {
		t.Fatalf("非 open 目标应拒绝: isError=%v text=%q calls=%d", res.IsError, res.Flatten(), calls)
	}

	// 4) reason 为空/全空白 → 报错且不调回调。
	for _, blank := range []string{"", "   \t\n"} {
		if res := call(map[string]any{"goal_id": goalID, "reason": blank}); !res.IsError || !strings.Contains(res.Flatten(), "reason") || calls != 0 {
			t.Fatalf("空原因应拒绝(%q): isError=%v text=%q calls=%d", blank, res.IsError, res.Flatten(), calls)
		}
	}

	// 5) 成功路径：回调收到正确 (goalID, reason)，且该任务的 list_goals 缓存条目被淘汰。
	globalResultCache = NewResultCache()
	t.Cleanup(func() { globalResultCache = NewResultCache() })
	id := resultCacheIdentity{TaskID: task.ID, AgentKey: "planner"}
	args := json.RawMessage(`{}`)
	globalResultCache.put("list_goals", id, args, actool.Text(`[{"state":"open"}]`))
	if _, _, ok := globalResultCache.get("list_goals", id, args); !ok {
		t.Fatal("前置：list_goals 缓存条目应已写入")
	}
	const reason = "目标所需入口在范围内不存在，且无可用凭据"
	res := call(map[string]any{"goal_id": goalID, "reason": "  " + reason + "  "})
	if res.IsError || !strings.Contains(res.Flatten(), "人工裁定") {
		t.Fatalf("成功路径应返回已标不可达并等人工裁定: isError=%v text=%q", res.IsError, res.Flatten())
	}
	if calls != 1 || gotID != goalID || gotReason != reason {
		t.Fatalf("回调入参不对: calls=%d id=%d reason=%q", calls, gotID, gotReason)
	}
	if _, _, ok := globalResultCache.get("list_goals", id, args); ok {
		t.Fatal("标不可达成功后应淘汰该任务的 list_goals 缓存条目")
	}

	// 6) graphOverviewCompute 的 goals 投影包含 blocked_reason（有值时带出）。
	if err := es.SetGoalBlockedReason(goalID, reason); err != nil {
		t.Fatalf("set blocked reason: %v", err)
	}
	out := ts.graphOverviewCompute()
	goals, ok := out["goals"].([]map[string]any)
	if !ok {
		t.Fatalf("overview goals type = %T", out["goals"])
	}
	var sawGoal, sawMet bool
	for _, g := range goals {
		gid, _ := g["id"].(int64)
		switch gid {
		case goalID:
			sawGoal = true
			if g["blocked_reason"] != reason {
				t.Fatalf("goal blocked_reason = %v, want %q", g["blocked_reason"], reason)
			}
		case metGoalID:
			sawMet = true
			v, has := g["blocked_reason"]
			if !has {
				t.Fatalf("goals 投影应始终包含 blocked_reason 字段: %+v", g)
			}
			if v != "" {
				t.Fatalf("未标记的 goal blocked_reason 应为空值，得到 %v", v)
			}
		}
	}
	if !sawGoal || !sawMet {
		t.Fatalf("overview goals 缺少预期目标: sawGoal=%v sawMet=%v", sawGoal, sawMet)
	}
}
