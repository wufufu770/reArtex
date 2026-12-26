package server

import (
	"context"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// taskHallTestServer 起一个带群聊路由的服务（只挂群聊那几条路由：注册表在
// server/server.go 里，属别的单元的文件域）。
func taskHallTestServer(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	td := t.TempDir()
	// ctx 必须可取消：server.New 会起后台循环（notifier 的 Run 每 3 秒一轮、
	// task-archive worker、reconcileConcurrency），它们靠 <-ctx.Done() 退出。
	// 用 context.Background() 的话这些循环**永生**，在同一个包里跨用例存活，
	// 继续对【共享的包级派生库】读写 —— 同包另一个用例的待投递行会被抢去分派，
	// 表现为那个用例「没有任何进展」这类查不到原因的失败。
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := New(ctx, m, td, td, td)
	// server.New 会把 agent.ToolAugment/ToolResolve 装成包级全局（闭包持有本用例
	// 的 pg）；m.Close() 后它们变成悬垂全局，污染后续用例（如
	// TestAssembleVisibleSkill 的 AugmentTools 断言）。用例结束统一撤掉。
	t.Cleanup(func() {
		agent.ToolAugment = nil
		agent.ToolResolve = nil
	})
	return s, m.pg
}

// taskHallCreateTask 建一个任务并在用例结束时删掉。
//
// 为什么要删：server 包的所有用例共用一个派生库，留下的"created"任务会占住并发
// 槽位，让后面的用例起不来（同包其它用例本来就对这条路径敏感）。
func taskHallCreateTask(t *testing.T, pg *db.DB, desc string) *db.Task {
	t.Helper()
	task, err := pg.CreateTask(desc, "拿下目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	return task
}

// itoa 把 int64 转成十进制字符串（路由里要用）。
func itoa(v int64) string { return strconv.FormatInt(v, 10) }
