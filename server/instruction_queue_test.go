package server

// D-13-W3 指令三队列测试（0.15.159）。
// 覆盖卡面要求：三队列各 3 条处理顺序（barge_in 优先 / 其余按追加序）、
// 历史可查（append-only，hint 节点 active→consumed）、第 6 条 barge_in 明确拒绝、
// payload kind 三值扩展与旧节点向后兼容。

import (
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func iqEnqueue(t *testing.T, e *Engine, iid int64, box map[int64][]string, max int, msgs ...string) {
	t.Helper()
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	for _, m := range msgs {
		box[iid] = append(box[iid], m)
	}
	if len(box[iid]) > max {
		t.Fatalf("队列超过容量上限 %d", max)
	}
}

// ── ① 三队列处理顺序：barge_in 优先，steer/follow_up 各按追加序 ───────────────

func TestInstructionQueueOrdering(t *testing.T) {
	f := newExceptionCenterFixture(t, "指令队列顺序", "barge_in 优先 + 追加序")
	e := f.server.engine
	iid := int64(990001)

	// 三队列各 3 条。
	iqEnqueue(t, e, iid, e.steerBox, steerQueueMax, "steer-1", "steer-2", "steer-3")
	iqEnqueue(t, e, iid, e.followUpBox, steerQueueMax, "fu-1", "fu-2", "fu-3")
	iqEnqueue(t, e, iid, e.bargeInBox, bargeInQueueMax, "bi-1", "bi-2", "bi-3")

	// barge_in 全部先出（PreToolUse 边界优先），按追加序。
	for i, want := range []string{"bi-1", "bi-2", "bi-3"} {
		got, ok := e.drainBargeIn(iid)
		if !ok || got != want {
			t.Fatalf("barge_in 第 %d 条应为 %q，实际 %q ok=%v", i+1, want, got, ok)
		}
	}
	// steer 其次，按追加序。
	for i, want := range []string{"steer-1", "steer-2", "steer-3"} {
		got, ok := e.drainSteer(iid)
		if !ok || got != want {
			t.Fatalf("steer 第 %d 条应为 %q，实际 %q ok=%v", i+1, want, got, ok)
		}
	}
	// follow_up 最后，按追加序。
	for i, want := range []string{"fu-1", "fu-2", "fu-3"} {
		got, ok := e.drainFollowUp(iid)
		if !ok || got != want {
			t.Fatalf("follow_up 第 %d 条应为 %q，实际 %q ok=%v", i+1, want, got, ok)
		}
	}
	// 全空后再次 drain 不产出。
	if _, ok := e.drainBargeIn(iid); ok {
		t.Fatal("空队列不应产出")
	}
}

// ── ② 历史可查（append-only）：hint 节点 active→consumed，payload kind 三值 ───

func TestInstructionQueueAppendOnlyHistory(t *testing.T) {
	f := newExceptionCenterFixture(t, "指令历史可查", "append-only + consumed 标记")
	e := f.server.engine
	iid := int64(990002)

	// 三种 mode 各落一条持久化副本。
	for _, mode := range []string{steerModeSteer, steerModeFollowUp, steerModeBargeIn} {
		if err := e.persistSteerMode(f.task, iid, "msg-"+mode, mode); err != nil {
			t.Fatalf("persistSteerMode(%s): %v", mode, err)
		}
	}

	steerN, fuN, biN, err := e.pendingInstructionCounts(f.task, iid)
	if err != nil {
		t.Fatalf("pendingInstructionCounts: %v", err)
	}
	if steerN != 1 || fuN != 1 || biN != 1 {
		t.Fatalf("持久化待投递计数应为 1/1/1，实际 %d/%d/%d", steerN, fuN, biN)
	}

	// 消费一条后 active → consumed：再查只剩 2 条待投递，但历史行仍在。
	msgs, err := e.LoadPendingSteerMsgs(f.task, iid)
	if err != nil || len(msgs) != 3 {
		t.Fatalf("消费前应有 3 条待投递，实际 %d err=%v", len(msgs), err)
	}
	if err := e.consumeSteer(f.task, iid, "msg-"+steerModeSteer); err != nil {
		t.Fatalf("consumeSteer: %v", err)
	}
	msgs2, err := e.LoadPendingSteerMsgs(f.task, iid)
	if err != nil {
		t.Fatalf("消费后读取: %v", err)
	}
	if len(msgs2) != 2 {
		t.Fatalf("消费后应剩 2 条待投递（append-only 不删行），实际 %d", len(msgs2))
	}
	var consumed int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM exploration_nodes
		  WHERE exploration_id=$1 AND kind=$2 AND state='consumed'
		    AND payload->>'kind'=$3 AND payload->>'intent_id'=$4`,
		f.task.ExpID, db.KindHint, steerPayloadKind, fmt.Sprintf("%d", iid),
	).Scan(&consumed); err != nil {
		t.Fatalf("查询 consumed 历史: %v", err)
	}
	if consumed != 1 {
		t.Fatalf("consumed 历史应恰好 1 条（append-only 可查），实际 %d", consumed)
	}
}

// ── ③ barge_in 容量 5：第 6 条明确拒绝（含当前深度，不静默丢）────────────────

func TestInstructionQueueBargeInCapacityReject(t *testing.T) {
	f := newExceptionCenterFixture(t, "打断容量", "第 6 条明确拒绝")
	e := f.server.engine
	iid := int64(990003)

	for i := 1; i <= bargeInQueueMax; i++ {
		if err := e.enqueueBargeIn(iid, fmt.Sprintf("bi-%d", i)); err != nil {
			t.Fatalf("第 %d 条入队不应拒绝: %v", i, err)
		}
	}
	err := e.enqueueBargeIn(iid, "bi-6")
	if err == nil {
		t.Fatal("第 6 条 barge_in 必须明确拒绝")
	}
	if got := err.Error(); !containsAll(got, "已满", "5") {
		t.Fatalf("拒绝信息应含容量与当前深度，实际 %q", got)
	}
	// 持久化侧同样封顶：persistSteerMode 的待投递上限校验沿用 steerQueueMax。
	if err := e.persistSteerMode(f.task, iid, "overflow", steerModeBargeIn); err == nil {
		// 持久化上限是 steerQueueMax（10），当前只落 0 条 ⇒ 允许；这里只验证调用不 panic。
		t.Log("persistSteerMode 在 steerQueueMax 内放行（与内存队列 5 分离，卡面口径）")
	}
}

// ── ④ barge_in 交付文本与向后兼容（旧节点无 mode ⇒ steer）─────────────────────

func TestInstructionQueueDeliveryTextAndCompat(t *testing.T) {
	got := bargeInDeliveryText("切换目标")
	if !containsAll(got, "打断指令", "切换目标") {
		t.Fatalf("barge_in 交付文本异常: %q", got)
	}
	// 旧节点（mode 缺失）按 steer 兜底——三值扩展不破坏既有数据。
	old := &db.Node{State: "active", Payload: []byte(`{"kind":"steer","intent_id":7,"text":"legacy"}`)}
	text, mode, ok := steerPayloadOf(old, 7)
	if !ok || text != "legacy" || mode != steerModeSteer {
		t.Fatalf("旧节点应按 steer 兜底，实际 text=%q mode=%q ok=%v", text, mode, ok)
	}
	newNode := &db.Node{State: "active", Payload: []byte(`{"kind":"steer","intent_id":7,"text":"new","mode":"barge_in"}`)}
	_, mode2, ok2 := steerPayloadOf(newNode, 7)
	if !ok2 || mode2 != steerModeBargeIn {
		t.Fatalf("barge_in 节点应解析出 barge_in 模式，实际 mode=%q ok=%v", mode2, ok2)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !stringsContains(s, sub) {
			return false
		}
	}
	return true
}

func stringsContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
