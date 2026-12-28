package db

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// P1-17 钉断言：ReserveTaskBudget 支持显式 request_id，重复请求幂等、
// 不同请求独立预扣；未传时保留随机兜底，非法显式值 fail-closed。

func taskBudgetP1ReqID(taskID, tag string) string {
	return "p1-" + taskID + "-" + tag
}

func TestReserveTaskBudgetP1DuplicateRequestIsIdempotent(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	reqID := taskBudgetP1ReqID(taskID, "dup")

	id1, err := d.ReserveTaskBudget(taskID, 300, QuotaPurposeExecution, reqID)
	if err != nil {
		t.Fatalf("首次预扣: %v", err)
	}
	if id1 <= 0 {
		t.Fatalf("首次预扣必须返回 id: %d", id1)
	}
	if _, err := d.ReserveTaskBudget(taskID, 300, QuotaPurposeExecution, reqID); !errors.Is(err, ErrTaskBudgetDuplicateRequest) {
		t.Fatalf("重复 request_id 必须返回 ErrTaskBudgetDuplicateRequest，got=%v", err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 300 || snap.ConsumedTokens != 0 {
		t.Fatalf("重复预扣不得双扣额度: %+v", snap)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM task_budget_reservations WHERE task_id=$1 AND request_id=$2`,
		taskID, reqID).Scan(&rows); err != nil {
		t.Fatalf("查预扣行: %v", err)
	}
	if rows != 1 {
		t.Fatalf("重复 request_id 应只落一条预扣记录，got=%d", rows)
	}
	// B-2：结算后在途判重解除，同一 request_id 可复用预留行重新发起，
	// 不再终身锁死任务（如失败重跑/恢复/同内容重放）。
	if err := d.SettleTaskBudget(id1, 250); err != nil {
		t.Fatalf("结算: %v", err)
	}
	id2, err := d.ReserveTaskBudget(taskID, 300, QuotaPurposeExecution, reqID)
	if err != nil || id2 <= 0 {
		t.Fatalf("已结算请求应允许复用预留行重提: id=%d err=%v", id2, err)
	}
	snap, err = d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ConsumedTokens != 250 || snap.ReservedTokens != 300 {
		t.Fatalf("结算后重提应保留已消耗并重新占额: %+v", snap)
	}
}

func TestReserveTaskBudgetP1DuplicateWinsOverExhausted(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	reqID := taskBudgetP1ReqID(taskID, "exhaust")
	if _, err := d.ReserveTaskBudget(taskID, 900, QuotaPurposeExecution, reqID); err != nil {
		t.Fatalf("首次预扣: %v", err)
	}
	// 第一次预扣已用满主池 900：重复请求必须先判重，不能被 ErrTaskBudgetExceeded 掩盖。
	if _, err := d.ReserveTaskBudget(taskID, 200, QuotaPurposeExecution, reqID); !errors.Is(err, ErrTaskBudgetDuplicateRequest) {
		t.Fatalf("额度耗尽下的重复请求应判重，got=%v", err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 900 {
		t.Fatalf("重复请求不得额外占额: %+v", snap)
	}
}

func TestReserveTaskBudgetP1ConcurrentSameRequestIdOnlyOnce(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	reqID := taskBudgetP1ReqID(taskID, "concurrent")

	const workers = 8
	results := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = d.ReserveTaskBudget(taskID, 200, QuotaPurposeExecution, reqID)
		}(i)
	}
	wg.Wait()
	ok, dup := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrTaskBudgetDuplicateRequest):
			dup++
		default:
			t.Fatalf("并发同 request_id 出现非预期错误: %v", err)
		}
	}
	if ok != 1 || dup != workers-1 {
		t.Fatalf("并发同 request_id 应恰好成功 1 次、其余判重: ok=%d dup=%d", ok, dup)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 200 {
		t.Fatalf("并发重复预扣只应占一次额度: %+v", snap)
	}
}

func TestReserveTaskBudgetP1DistinctRequestsIndependent(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	reqA := taskBudgetP1ReqID(taskID, "a")
	reqB := taskBudgetP1ReqID(taskID, "b")

	idA, err := d.ReserveTaskBudget(taskID, 200, QuotaPurposeExecution, reqA)
	if err != nil {
		t.Fatalf("请求 A: %v", err)
	}
	idB, err := d.ReserveTaskBudget(taskID, 300, QuotaPurposeExecution, reqB)
	if err != nil {
		t.Fatalf("请求 B: %v", err)
	}
	if idA == idB {
		t.Fatalf("不同 request_id 不得复用同一预扣记录: %d", idA)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 500 {
		t.Fatalf("不同请求应独立预扣: %+v", snap)
	}
	var gotID int64
	if err := d.QueryRow(`SELECT id FROM task_budget_reservations WHERE request_id=$1`, reqB).Scan(&gotID); err != nil || gotID != idB {
		t.Fatalf("request_id 应原样落库: got=%d err=%v want=%d", gotID, err, idB)
	}
}

func TestReserveTaskBudgetP1RequestIDNormalizationAndFailClosed(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	reqID := taskBudgetP1ReqID(taskID, "trim")

	id, err := d.ReserveTaskBudget(taskID, 100, QuotaPurposeExecution, "  "+reqID+"  ")
	if err != nil {
		t.Fatalf("带空白 request_id 应规范化后接受: %v", err)
	}
	var stored string
	if err := d.QueryRow(`SELECT request_id FROM task_budget_reservations WHERE id=$1`, id).Scan(&stored); err != nil {
		t.Fatalf("查预扣行: %v", err)
	}
	if stored != reqID {
		t.Fatalf("request_id 应 trim 后落库: got=%q want=%q", stored, reqID)
	}
	// 规范化后同值仍判重。
	if _, err := d.ReserveTaskBudget(taskID, 100, QuotaPurposeExecution, reqID); !errors.Is(err, ErrTaskBudgetDuplicateRequest) {
		t.Fatalf("trim 后同值必须判重，got=%v", err)
	}
	invalid := []string{
		"",
		"bad request id",
		"inject'; DROP TABLE task_budget_reservations; --",
		"unicode-中文",
		strings.Repeat("x", 129),
	}
	for _, raw := range invalid {
		if _, err := d.ReserveTaskBudget(taskID, 50, QuotaPurposeExecution, raw); err == nil {
			t.Fatalf("非法显式 request_id %q 必须 fail-closed 拒绝", raw)
		}
	}
	if _, err := d.ReserveTaskBudget(taskID, 50, QuotaPurposeExecution, reqID+"-1", reqID+"-2"); err == nil {
		t.Fatal("传入多个 request_id 必须 fail-closed 拒绝")
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 100 {
		t.Fatalf("非法 request_id 不得占额: %+v", snap)
	}
	// 未传 request_id 时保留随机兜底，连续两次不冲突。
	for i := 0; i < 2; i++ {
		if _, err := d.ReserveTaskBudget(taskID, 50, QuotaPurposeExecution); err != nil {
			t.Fatalf("向后兼容的随机 request_id 兜底失败: %v", err)
		}
	}
	snap, err = d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 200 {
		t.Fatalf("随机兜底两次应独立占额: %+v", snap)
	}
}

func TestReserveTaskBudgetP1ExpiredSweepFreesSingleReservation(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	reqID := taskBudgetP1ReqID(taskID, "ttl")
	if _, err := d.ReserveTaskBudget(taskID, 120, QuotaPurposeExecution, reqID); err != nil {
		t.Fatalf("预扣: %v", err)
	}
	if _, err := d.ReserveTaskBudget(taskID, 120, QuotaPurposeExecution, reqID); !errors.Is(err, ErrTaskBudgetDuplicateRequest) {
		t.Fatalf("重复预扣应判重: %v", err)
	}
	n, err := d.SweepExpiredTaskBudgetReservations(time.Now().Add(time.Hour), 100)
	if err != nil || n < 1 {
		t.Fatalf("TTL 清扫应回收过期预扣: n=%d err=%v", n, err)
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 0 || snap.ConsumedTokens != 0 {
		t.Fatalf("清扫后应释放额度: %+v", snap)
	}
	// B-2：TTL 清扫释放后同 request_id 可复用预留行重新发起，不再终身判重。
	if _, err := d.ReserveTaskBudget(taskID, 120, QuotaPurposeExecution, reqID); err != nil {
		t.Fatalf("清扫后的新请求应允许复用预留行: %v", err)
	}
	snap, err = d.TaskBudgetSnapshot(taskID)
	if err != nil {
		t.Fatalf("读快照: %v", err)
	}
	if snap.ReservedTokens != 120 || snap.ConsumedTokens != 0 {
		t.Fatalf("清扫后重提应按新预扣占额: %+v", snap)
	}
}

func TestReserveTaskBudgetP1NormalizedRequestIDLength(t *testing.T) {
	taskID, d := taskBudgetTestSetup(t, 1000)
	// 恰好 128 字符（含前缀）应被接受，129 字符已在上一个用例断言拒绝。
	reqID := fmt.Sprintf("p1-%s-%s", taskID, strings.Repeat("a", 128-len("p1-"+taskID+"-")))
	if len(reqID) != 128 {
		t.Fatalf("测试夹具长度不对: %d", len(reqID))
	}
	if _, err := d.ReserveTaskBudget(taskID, 60, QuotaPurposeExecution, reqID); err != nil {
		t.Fatalf("长度恰好 128 的 request_id 应接受: %v", err)
	}
}
