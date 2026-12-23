package server

// TIMEOUT-EPOCH-1（0.18.135）：复活时清理引擎收尾门。独立新文件。
//
// 条件放宽（任何终态复活都清）由既有准入/截止时间测试套件回归覆盖；
// 这里钉住清理函数的语义本身（四道门全清、不影响其它任务）。

import "testing"

func TestResetRevivalGatesClearsAll(t *testing.T) {
	e := NewEngine(nil)
	const id = "7"
	e.settling.Store(id, true)
	e.deadline.Store(id, true)
	e.stamped.Store(id, true)
	e.coordStarted.Store(id, true)
	e.settling.Store("8", true) // 其它任务不受影响

	e.resetTimeoutRevival(id)

	if _, ok := e.settling.Load(id); ok {
		t.Fatal("settling 应被清除")
	}
	if _, ok := e.deadline.Load(id); ok {
		t.Fatal("deadline 应被清除")
	}
	if _, ok := e.stamped.Load(id); ok {
		t.Fatal("stamped 应被清除")
	}
	if _, ok := e.coordStarted.Load(id); ok {
		t.Fatal("coordStarted 应被清除")
	}
	if _, ok := e.settling.Load("8"); !ok {
		t.Fatal("其它任务的收尾门不得被清除")
	}
}
