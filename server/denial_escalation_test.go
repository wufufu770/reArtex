package server

// B6：连续拒绝升级的单测（计数器 + 升级动作）。

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestDenialEscalationThreshold(t *testing.T) {
	d := newDenialEscalation()
	for i := 1; i < denialEscalationThreshold; i++ {
		if d.recordDenial("17", "Bash", "out_of_scope") {
			t.Fatalf("第 %d 次不应触发", i)
		}
	}
	if !d.recordDenial("17", "Bash", "out_of_scope") {
		t.Fatal("第 3 次同类拒绝应触发升级")
	}
	// 升级后计数清零（onToolDenial 的行为）：再来 2 次不触发，第 3 次触发。
	d.resetTool("17", "Bash", "out_of_scope")
	for i := 0; i < denialEscalationThreshold-1; i++ {
		if d.recordDenial("17", "Bash", "out_of_scope") {
			t.Fatal("清零后阈值前不应触发")
		}
	}
	if !d.recordDenial("17", "Bash", "out_of_scope") {
		t.Fatal("清零后第 3 次应触发")
	}
	// 不同 reason_code 独立计数。
	d2 := newDenialEscalation()
	_ = d2.recordDenial("17", "Bash", "out_of_scope")
	_ = d2.recordDenial("17", "Bash", "out_of_scope")
	if d2.recordDenial("17", "Bash", "normalizer_unavailable") {
		t.Fatal("不同 reason_code 不应共用计数")
	}
}

// intentStateOf 读某条意图的 state（不存在即视为空串，调用方据此断言）。
func intentStateOf(t *testing.T, m *Manager, expID, iid int64) string {
	t.Helper()
	var state string
	if err := m.pg.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1 AND exploration_id=$2`, iid, expID).Scan(&state); err != nil {
		t.Fatalf("读意图状态: %v", err)
	}
	return state
}

// blockedReasonOf 读某条意图的 blocked_reason（空串 = 没被阻断过）。
func blockedReasonOf(t *testing.T, m *Manager, iid int64) string {
	t.Helper()
	var reason string
	if err := m.pg.QueryRow(`SELECT COALESCE(blocked_reason,'') FROM exploration_nodes WHERE id=$1`, iid).Scan(&reason); err != nil {
		t.Fatalf("读意图 blocked_reason: %v", err)
	}
	return reason
}

func TestOnToolDenialBlocksRunningIntent(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := NewEngine(m)
	s := &Server{m: m, engine: engine, ctx: ctx, denials: newDenialEscalation()}

	created, err := m.CreateTaskWithOptions("B6 升级路径", "测试目标", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	taskID := created.ID
	defer func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) }()

	// 造一个 running 意图。
	store := m.pg.Exploration(created.ExpID)
	origin, _ := store.OriginFactID()
	iid, err := store.AddIntent(map[string]any{"summary": "被拒的意图"}, 0, nil, "test")
	if err != nil {
		t.Fatalf("建意图失败: %v", err)
	}
	_ = origin
	if _, err := store.CompareAndSetIntentState(iid, "open", "running"); err != nil {
		t.Fatalf("置 running: %v", err)
	}

	for i := 0; i < denialEscalationThreshold; i++ {
		s.onToolDenial(taskID, "Bash", fmt.Sprintf("Blocked by hook: [SoD] 拒绝执行：reason_code=out_of_scope；测试拒绝 %d", i), iid)
	}
	var state string
	if err := m.pg.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1 AND exploration_id=$2`, iid, created.ExpID).Scan(&state); err != nil {
		t.Fatalf("读意图状态: %v", err)
	}
	if state != "blocked" {
		t.Fatalf("意图应转 blocked，got %q", state)
	}
	var reason string
	_ = m.pg.QueryRow(`SELECT COALESCE(blocked_reason,'') FROM exploration_nodes WHERE id=$1`, iid).Scan(&reason)
	if !strings.Contains(reason, "out_of_scope") {
		t.Fatalf("blocked_reason 应含拒绝摘要，got %q", reason)
	}
}

// TestOnToolDenialBlocksOnlyTheDeniedIntent：升级只阻断【撞墙的那一条】意图——
// 同任务的另一条 running 意图必须原样不动（旧口径会把它一起腰斩）。
func TestOnToolDenialBlocksOnlyTheDeniedIntent(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := NewEngine(m)
	s := &Server{m: m, engine: engine, ctx: ctx, denials: newDenialEscalation()}

	created, err := m.CreateTaskWithOptions("B6 只阻断撞墙意图", "测试目标", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	taskID := created.ID
	defer func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) }()

	// 两条 running 意图：A 撞墙，B 与之无关。
	store := m.pg.Exploration(created.ExpID)
	iidA, err := store.AddIntent(map[string]any{"summary": "撞墙的意图"}, 0, nil, "test")
	if err != nil {
		t.Fatalf("建意图 A 失败: %v", err)
	}
	iidB, err := store.AddIntent(map[string]any{"summary": "无关的意图"}, 0, nil, "test")
	if err != nil {
		t.Fatalf("建意图 B 失败: %v", err)
	}
	for _, iid := range []int64{iidA, iidB} {
		if _, err := store.CompareAndSetIntentState(iid, "open", "running"); err != nil {
			t.Fatalf("置 running: %v", err)
		}
	}

	for i := 0; i < denialEscalationThreshold; i++ {
		s.onToolDenial(taskID, "Bash", fmt.Sprintf("Blocked by hook: [SoD] 拒绝执行：reason_code=out_of_scope；测试拒绝 %d", i), iidA)
	}

	if state := intentStateOf(t, m, created.ExpID, iidA); state != "blocked" {
		t.Fatalf("撞墙的意图 A 应转 blocked，got %q", state)
	}
	if reason := blockedReasonOf(t, m, iidA); !strings.Contains(reason, "out_of_scope") {
		t.Fatalf("A 的 blocked_reason 应含拒绝摘要，got %q", reason)
	}
	if state := intentStateOf(t, m, created.ExpID, iidB); state != "running" {
		t.Fatalf("无关的意图 B 不应被牵连，仍应 running，got %q", state)
	}
}

// TestOnToolDenialWithUnknownIntentBlocksNothing：意图未知（不带意图 id）时只发
// 升级播报，一条意图都不阻断——绝不退化成全量阻断。
func TestOnToolDenialWithUnknownIntentBlocksNothing(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := NewEngine(m)
	s := &Server{m: m, engine: engine, ctx: ctx, denials: newDenialEscalation()}

	created, err := m.CreateTaskWithOptions("B6 意图未知不阻断", "测试目标", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建任务失败: %v", err)
	}
	taskID := created.ID
	defer func() { _, _ = m.DeleteTask(taskID, DeleteTaskOptions{}) }()

	store := m.pg.Exploration(created.ExpID)
	iid, err := store.AddIntent(map[string]any{"summary": "不相关的意图"}, 0, nil, "test")
	if err != nil {
		t.Fatalf("建意图失败: %v", err)
	}
	if _, err := store.CompareAndSetIntentState(iid, "open", "running"); err != nil {
		t.Fatalf("置 running: %v", err)
	}

	for i := 0; i < denialEscalationThreshold; i++ {
		s.onToolDenial(taskID, "Bash", fmt.Sprintf("Blocked by hook: [SoD] 拒绝执行：reason_code=out_of_scope；测试拒绝 %d", i))
	}

	if state := intentStateOf(t, m, created.ExpID, iid); state != "running" {
		t.Fatalf("意图未知时不应阻断任何意图，状态应仍为 running，got %q", state)
	}
	if reason := blockedReasonOf(t, m, iid); reason != "" {
		t.Fatalf("意图未知时不应写入 blocked_reason，got %q", reason)
	}
}
