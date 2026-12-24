package server

// ENGINE-STOPCLEAN-1：StopTask 清理全部可按 taskID 定位的进程内映射，防长驻内存泄漏。

import (
	"sync"
	"testing"
	"time"
)

func TestStopTaskCleansAllPerTaskMaps(t *testing.T) {
	e := NewEngine(&Manager{})
	e.lastConclusionAt = map[string]time.Time{}
	e.intentExtends = map[string]int{}
	e.drained = map[string]bool{}
	e.stagnation = map[string]*taskStagnation{}
	defer e.StopTask("7")

	e.quotaPausedOnce.Store("7", true)
	e.drainDoneNotified.Store("7", true)
	e.wakeStat.Store("7", &wakeCounter{counts: map[string]int64{}})
	e.intentOps.Store("7", &sync.Mutex{})
	// 生产 autoScalerFor 以 int64 写入，测试必须覆盖该真实键型。
	e.taskAutoScalers.Store(int64(7), &struct{}{})
	e.taskAutoScalers.Store("7", &struct{}{})
	e.replayFrozen.Store("7", true)
	e.stagnationMu.Lock()
	e.lastConclusionAt["7"] = time.Now()
	e.drained["7"] = true
	e.stagnation["7"] = &taskStagnation{}
	e.intentExtends["7:1"] = 2
	e.intentExtends["8:1"] = 1
	e.stagnationMu.Unlock()

	e.StopTask("7")
	for name, m := range map[string]interface{ Load(any) (any, bool) }{
		"quotaPausedOnce": &e.quotaPausedOnce, "drainDoneNotified": &e.drainDoneNotified,
		"wakeStat": &e.wakeStat, "intentOps": &e.intentOps,
		"taskAutoScalers": &e.taskAutoScalers, "replayFrozen": &e.replayFrozen,
	} {
		if _, ok := m.Load("7"); ok {
			t.Fatalf("%s 未清理 task 7", name)
		}
	}
	if _, ok := e.taskAutoScalers.Load(int64(7)); ok {
		t.Fatal("taskAutoScalers 的 int64 键未清理（生产写入键型）")
	}
	e.stagnationMu.Lock()
	defer e.stagnationMu.Unlock()
	if _, ok := e.lastConclusionAt["7"]; ok {
		t.Fatal("lastConclusionAt 未清理")
	}
	if _, ok := e.drained["7"]; ok {
		t.Fatal("drained 未清理")
	}
	if _, ok := e.stagnation["7"]; ok {
		t.Fatal("stagnation 未清理")
	}
	if _, ok := e.intentExtends["7:1"]; ok {
		t.Fatal("intentExtends 未清理 task 7")
	}
	if e.intentExtends["8:1"] != 1 {
		t.Fatal("其它任务的 intentExtends 不得被清理")
	}
}
