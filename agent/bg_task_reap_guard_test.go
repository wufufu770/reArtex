package agent

// BG-RECLAIM-1：回收器 CAS 关账先于杀进程、错误明细进日志、
// OnFinished 对已终态行静默跳过。不改既有测试文件。

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// reapGuardStore 在既有 fakeBgStore 之上注入状态更新错误，覆盖 CAS 冲突与 DB 报错。
type reapGuardStore struct {
	*fakeBgStore
	updateErr  error
	updateCall int
}

func (s *reapGuardStore) UpdateBgTaskState(ctx context.Context, id int64, state string, code *int, notice string, endedAt time.Time, notified bool) error {
	s.updateCall++
	if s.updateErr != nil {
		return s.updateErr
	}
	return s.fakeBgStore.UpdateBgTaskState(ctx, id, state, code, notice, endedAt, notified)
}

func expiredReapRow(now time.Time, pid int) db.BgTask {
	return db.BgTask{
		OwnerTaskID: 7, SessionID: "sess-reap", SdkTaskID: "task_reap",
		PID: pid, State: db.BgTaskStateRunning, StartedAt: now.Add(-2 * time.Hour),
	}
}

// TestReapSkipsKillWhenStateUpdateFails 钉住：账本关不了就不杀进程（避免留下
// running 行被每轮重杀、以及 PID 复用误杀），且底层错误进 Errors。
func TestReapSkipsKillWhenStateUpdateFails(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	store := &reapGuardStore{fakeBgStore: newFakeBgStore(), updateErr: errors.New("42501: permission denied for table bg_task")}
	if _, err := store.InsertBgTask(context.Background(), expiredReapRow(now, 4242)); err != nil {
		t.Fatal(err)
	}
	kills := 0
	reg := NewBgTaskRegistry(store,
		WithBgTaskClock(func() time.Time { return now }),
		WithBgTaskKiller(func(int) error { kills++; return nil }),
	)
	res, err := reg.Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if kills != 0 {
		t.Fatalf("账本更新失败时必须 0 次 kill，实际 %d", kills)
	}
	if res.Reaped != 0 || res.Killed != 0 || len(res.Errors) != 1 {
		t.Fatalf("结果不符: %+v", res)
	}
	if !strings.Contains(res.Errors[0], "42501") || !strings.Contains(res.Errors[0], "未杀进程 4242") {
		t.Fatalf("错误明细必须带底层根因与 PID: %v", res.Errors)
	}
}

// TestReapSkipsKillWhenAlreadyTerminal 钉住 CAS 冲突（ErrBgTaskStateChanged）
// 是正常竞态：不杀、不报错、不计 Reaped。
func TestReapSkipsKillWhenAlreadyTerminal(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	store := &reapGuardStore{fakeBgStore: newFakeBgStore(), updateErr: db.ErrBgTaskStateChanged}
	if _, err := store.InsertBgTask(context.Background(), expiredReapRow(now, 4242)); err != nil {
		t.Fatal(err)
	}
	kills := 0
	reg := NewBgTaskRegistry(store,
		WithBgTaskClock(func() time.Time { return now }),
		WithBgTaskKiller(func(int) error { kills++; return nil }),
	)
	res, err := reg.Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if kills != 0 || res.Reaped != 0 || len(res.Errors) != 0 {
		t.Fatalf("已终态行应静默跳过: kills=%d res=%+v", kills, res)
	}
}

// TestReapKillFailureKeepsLedgerClosed 钉住既有契约：账本闭合后杀不掉也要闭合，
// 且错误被记录（但不会被下一轮重复扫）。
func TestReapKillFailureKeepsLedgerClosed(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	store := &reapGuardStore{fakeBgStore: newFakeBgStore()}
	if _, err := store.InsertBgTask(context.Background(), expiredReapRow(now, 9)); err != nil {
		t.Fatal(err)
	}
	reg := NewBgTaskRegistry(store,
		WithBgTaskClock(func() time.Time { return now }),
		WithBgTaskKiller(func(int) error { return errors.New("EPERM") }),
	)
	res, err := reg.Reap(context.Background())
	if err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if res.Reaped != 1 || res.Killed != 0 || len(res.Errors) != 1 {
		t.Fatalf("结果不符: %+v", res)
	}
}

// TestLogBgReapResultPrintsErrorDetails 钉住错误明细不再被吞，且零回收有告警。
func TestLogBgReapResultPrintsErrorDetails(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	logBgReapResult(BgReapResult{Examined: 5, Errors: []string{"标记后台命令 11 为 lost 失败（未杀进程 42）: 42501 permission denied"}})
	out := buf.String()
	if !strings.Contains(out, "回收告警") || !strings.Contains(out, "42501 permission denied") || !strings.Contains(out, "回收错误明细") {
		t.Fatalf("日志必须含告警与底层错误明细: %s", out)
	}
}

// TestOnFinishedTreatsAlreadyTerminalAsBenign 钉住 OnFinished 对 ErrBgTaskStateChanged
// 静默返回，不覆写回收器写入的 lost。
func TestOnFinishedTreatsAlreadyTerminalAsBenign(t *testing.T) {
	store := &reapGuardStore{fakeBgStore: newFakeBgStore(), updateErr: db.ErrBgTaskStateChanged}
	row := expiredReapRow(time.Now(), 0)
	if _, err := store.InsertBgTask(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	reg := NewBgTaskRegistry(store)
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	reg.OnFinished(context.Background(), actool.TaskInfo{ID: "task_reap", SessionID: "sess-reap", Status: actool.TaskFailed})
	if buf.Len() != 0 {
		t.Fatalf("已终态行不该产生收尾错误日志: %s", buf.String())
	}
}
