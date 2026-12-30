package server

// P0-4 红→绿断言：edge_run 的「自动/手动」与门槛锚点不得由模型入参决定。
//
// 现状缺陷（HEAD ccd1c3de / 0.18.531，server/edge_tools.go:484-525）：（该 SHA 为清洗改写前引用，已失效）
//   - a.Auto==false 完全跳过 checkEdgeAutoEntry（模型自报「手动」即绕过自动门槛）；
//   - parentID := a.SourceTaskIDs[0]（模型可指定他人任务借用自动额度）。
//
// 本文件先把两条绕过钉成红断言，再在 server/edge_tools.go 做服务端推导与统一门槛。

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func edgeP0SetGuardedTier(t *testing.T, pg *db.DB) {
	t.Helper()
	prev, _, err := db.EffectiveExpansionTier(pg)
	if err != nil {
		t.Fatalf("读三档门槛: %v", err)
	}
	if _, err := db.SetExpansionTier(pg, "guarded_auto"); err != nil {
		t.Fatalf("设 guarded_auto: %v", err)
	}
	t.Cleanup(func() { _, _ = db.SetExpansionTier(pg, prev) })
}

func edgeP0SeedNoProgress(t *testing.T, pg *db.DB, task *Task) {
	t.Helper()
	for i := 0; i < db.EdgeAutoNoProgressRounds; i++ {
		_, err := pg.Exec(`INSERT INTO exploration_nodes(exploration_id,kind,payload,priority,state,attempts,outcomes,completed_at)
			VALUES ($1,'intent',jsonb_build_object('summary',$2::text),6,'blocked',2,'["blocked"]'::jsonb,now())`,
			task.ExpID, fmt.Sprintf("P0-4 连续无进展意图 %d", i))
		if err != nil {
			t.Fatalf("播种无进展意图: %v", err)
		}
	}
}

func edgeP0TaskIDs(t *testing.T, pg *db.DB) map[string]bool {
	t.Helper()
	rows, err := pg.Query(`SELECT id FROM tasks`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func edgeP0CleanupCreated(t *testing.T, s *Server, pg *db.DB, before map[string]bool) {
	t.Helper()
	for id := range edgeP0TaskIDs(t, pg) {
		if !before[id] {
			_, _ = s.m.DeleteTask(id, DeleteTaskOptions{})
		}
	}
}

// 红断言 1：模型传 auto=false / source_task_ids 指向满足门槛的他人任务，
// 既不得绕过门槛建任务，也不得消耗他人任务的自动切入额度。
func TestEdgeRunCannotBypassGateViaModelAutoOrSourceTaskIDs(t *testing.T) {
	s, pg := taskHallTestServer(t)
	edgeP0SetGuardedTier(t, pg)
	before := edgeP0TaskIDs(t, pg)
	t.Cleanup(func() { edgeP0CleanupCreated(t, s, pg, before) })

	// caller 是门槛不满足的当前任务；other 满足三条件且有自动额度。
	caller := drainTestTask(t, s, "P0-4 门槛不满足的调用方")
	other := drainTestTask(t, s, "P0-4 满足门槛的他人任务")
	callerID := taskIDNum(t, caller.ID)
	otherID := taskIDNum(t, other.ID)
	edgeP0SeedNoProgress(t, pg, other)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+other.ID)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+caller.ID)

	ctx := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: callerID}), "edge")
	run := func(auto bool) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"goal":            "P0-4 借他人门槛发起偏锋",
			"description":     "模型自报 auto/source_task_ids",
			"auto":            auto,
			"source_task_ids": []int64{otherID},
		})
		r, err := s.toolEdgeRun().Call(ctx, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.Flatten(), !r.IsError
	}

	// ① 模型传 auto=false（自报「手动」）：纯 agent 通道不得绕过自动门槛。
	if out, ok := run(false); ok {
		t.Fatalf("agent 工具调用传 auto=false 不得绕过门槛，实际放行: %s", out)
	}
	// ② 模型传 auto=true + source_task_ids=[otherID]：不得借用他人任务锚点/额度。
	if out, ok := run(true); ok {
		t.Fatalf("source_task_ids 指向他人任务不得绕过门槛，实际放行: %s", out)
	}
	used, err := pg.EdgeAutoEntryUsed(otherID)
	if err != nil {
		t.Fatal(err)
	}
	if used {
		t.Fatalf("他人任务 #%d 的自动切入额度不得被借用消耗", otherID)
	}
}

// 红断言 2：门槛归属从服务端运行上下文推导；领取额度后建任务失败须返还（P2-55 最小收口）。
func TestEdgeRunAnchorFromContextAndQuotaRefund(t *testing.T) {
	s, pg := taskHallTestServer(t)
	edgeP0SetGuardedTier(t, pg)
	before := edgeP0TaskIDs(t, pg)
	t.Cleanup(func() { edgeP0CleanupCreated(t, s, pg, before) })

	cid := testCompanyScope(t, pg)
	caller := drainTestTaskWithScope(t, s, "P0-4 上下文锚点", cid)
	other := drainTestTaskWithScope(t, s, "P0-4 不借用的他人任务", cid)
	callerID := taskIDNum(t, caller.ID)
	otherID := taskIDNum(t, other.ID)
	edgeP0SeedNoProgress(t, pg, caller)
	edgeP0SeedNoProgress(t, pg, other)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+caller.ID)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+other.ID)

	ctx := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: callerID}), "edge")
	call := func(methodology string) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"goal":            "P0-4 上下文锚点验证",
			"description":     "门槛归属与失败返还",
			"methodology_id":  methodology,
			"auto":            false,
			"source_task_ids": []int64{otherID},
		})
		r, err := s.toolEdgeRun().Call(ctx, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.Flatten(), !r.IsError
	}

	// 先故意让建任务失败（方法论非法）：领取 must 已发生在 StartEdgeExploration 之前，
	// 失败后必须返还 caller 的单任务 ≤1 次额度。
	if out, ok := call("__p04_invalid_methodology__"); ok {
		t.Fatalf("非法方法论必须导致建任务失败: %s", out)
	}
	if used, err := pg.EdgeAutoEntryUsed(callerID); err != nil || used {
		t.Fatalf("建任务失败必须返还调用方 #%d 的自动额度: used=%v err=%v", callerID, used, err)
	}
	if used, err := pg.EdgeAutoEntryUsed(otherID); err != nil || used {
		t.Fatalf("他人任务 #%d 额度不得被消耗: used=%v err=%v", otherID, used, err)
	}

	// 再以同一上下文正常发起：应消耗 caller 的额度（不是 other 的），且单任务 ≤1 次。
	if out, ok := call(""); !ok {
		t.Fatalf("三条件满足时经合法锚点应放行: %s", out)
	}
	if used, err := pg.EdgeAutoEntryUsed(callerID); err != nil || !used {
		t.Fatalf("放行必须消耗调用方 #%d 的自动额度: used=%v err=%v", callerID, used, err)
	}
	if used, err := pg.EdgeAutoEntryUsed(otherID); err != nil || used {
		t.Fatalf("放行不得消耗他人任务 #%d 的额度: used=%v err=%v", otherID, used, err)
	}
	if out, ok := call(""); ok {
		t.Fatalf("单任务自动切入额度 ≤1 次，实际重复放行: %s", out)
	}
}

// 红断言 3：无运行上下文（无法推导归属任务）fail-closed；IntentID 可经服务端
// 反查归属任务，且 source_task_ids 仍不得改变门槛/额度归属。
func TestEdgeRunAnchorFailClosedAndIntentIDResolution(t *testing.T) {
	s, pg := taskHallTestServer(t)
	edgeP0SetGuardedTier(t, pg)
	before := edgeP0TaskIDs(t, pg)
	t.Cleanup(func() { edgeP0CleanupCreated(t, s, pg, before) })

	cid := testCompanyScope(t, pg)
	caller := drainTestTaskWithScope(t, s, "P0-4 意图反查锚点", cid)
	other := drainTestTaskWithScope(t, s, "P0-4 意图反查不借用", cid)
	callerID := taskIDNum(t, caller.ID)
	otherID := taskIDNum(t, other.ID)
	edgeP0SeedNoProgress(t, pg, caller)
	edgeP0SeedNoProgress(t, pg, other)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+caller.ID)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+other.ID)

	var intentID int64
	if err := pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id,kind,payload,priority,state,attempts)
		VALUES ($1,'intent',jsonb_build_object('summary','P0-4 当前运行意图'),1,'running',0) RETURNING id`,
		caller.ExpID).Scan(&intentID); err != nil {
		t.Fatalf("播种当前意图: %v", err)
	}
	call := func(ctx context.Context) (string, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"goal":            "P0-4 上下文推导",
			"description":     "fail-closed 与意图反查",
			"auto":            false,
			"source_task_ids": []int64{otherID},
		})
		r, err := s.toolEdgeRun().Call(ctx, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.Flatten(), !r.IsError
	}

	// 空上下文：不得退回 source_task_ids[0]，必须 fail-closed。
	if out, ok := call(context.Background()); ok {
		t.Fatalf("无运行上下文时不得借用 source_task_ids 放行: %s", out)
	}
	if used, err := pg.EdgeAutoEntryUsed(otherID); err != nil || used {
		t.Fatalf("无上下文放行不得消耗他人额度: used=%v err=%v", used, err)
	}

	// 仅带 IntentID：服务端反查到 caller 并消耗 caller 额度。
	ctx := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{IntentID: intentID}), "worker")
	if got, err := s.edgeRunAnchorFromContext(ctx); err != nil || got != callerID {
		t.Fatalf("IntentID 反查锚点应为 #%d，got=%d err=%v", callerID, got, err)
	}
	if out, ok := call(ctx); !ok {
		t.Fatalf("IntentID 归属任务满足三条件时应放行: %s", out)
	}
	if used, err := pg.EdgeAutoEntryUsed(callerID); err != nil || !used {
		t.Fatalf("应消耗 IntentID 归属任务 #%d 的额度: used=%v err=%v", callerID, used, err)
	}
	if used, err := pg.EdgeAutoEntryUsed(otherID); err != nil || used {
		t.Fatalf("不得消耗他人任务 #%d 的额度: used=%v err=%v", otherID, used, err)
	}
}
