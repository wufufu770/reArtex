package db

import (
	"context"
	"testing"
	"time"
)

// TestRetestFailureClass 覆盖复测失败分类器五种分类（纯函数，无 DB 依赖）。
func TestRetestFailureClass(t *testing.T) {
	cases := []struct {
		name       string
		r          *FindingRetest
		wantCode   string
		wantDetail string
	}{
		{
			name:     "completed with verdict",
			r:        &FindingRetest{Status: "completed", Verdict: "reproduced"},
			wantCode: "retest_completed",
		},
		{
			name:       "no verdict exact match",
			r:          &FindingRetest{Status: "failed", Verdict: "", Error: FindingRetestNoVerdictReason},
			wantCode:   "retest_no_verdict",
			wantDetail: "复测会话正常结束但未调用 record_finding_retest_result 保存结论",
		},
		{
			name:       "failed other error",
			r:          &FindingRetest{Status: "failed", Verdict: "", Error: "test model failed"},
			wantCode:   "retest_execution_failed",
			wantDetail: "复测会话执行失败：test model failed",
		},
		{
			name:       "failed empty error falls back to unknown",
			r:          &FindingRetest{Status: "failed", Verdict: ""},
			wantCode:   "retest_execution_failed",
			wantDetail: "复测会话执行失败：未知错误",
		},
		{
			name:       "stopped",
			r:          &FindingRetest{Status: "stopped", Error: "user canceled"},
			wantCode:   "retest_stopped",
			wantDetail: "复测会话被停止/中断：user canceled",
		},
		{
			name:     "pending in progress",
			r:        &FindingRetest{Status: "pending"},
			wantCode: "retest_in_progress",
		},
		{
			name:     "running in progress",
			r:        &FindingRetest{Status: "running"},
			wantCode: "retest_in_progress",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, detail := RetestFailureClass(c.r)
			if code != c.wantCode || detail != c.wantDetail {
				t.Fatalf("RetestFailureClass=%q,%q，期望 %q,%q", code, detail, c.wantCode, c.wantDetail)
			}
		})
	}
	// no_verdict 必须精确匹配兜底文案，差一个字就归执行失败而不是 no_verdict。
	code, _ := RetestFailureClass(&FindingRetest{Status: "failed", Verdict: "", Error: FindingRetestNoVerdictReason + "!"})
	if code != "retest_execution_failed" {
		t.Fatalf("近似 no_verdict 文案不应命中精确分类: %q", code)
	}
}

// TestValidationQueueReasonCodePersistence 覆盖 reason_code 落库/读出，以及
// 租约过期 / 预算耗尽分支的 reason_code 与 last_error 条件填充。
func TestValidationQueueReasonCodePersistence(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()

	// 1) FinishValidationWithCode 失败分支落 code 与 last_error。
	f1 := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, f1, 0); err != nil {
		t.Fatal(err)
	}
	items, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("取租约: %v %+v", err, items)
	}
	if err := d.FinishValidationWithCode(ctx, items[0].ID, false, "retest_no_verdict", "no verdict reason"); err != nil {
		t.Fatal(err)
	}
	row := valqRow(t, d, f1)
	if row == nil || row.Status != ValidationQueued || row.ReasonCode != "retest_no_verdict" || row.LastError != "no verdict reason" {
		t.Fatalf("reason_code 落库/读出异常: %+v", row)
	}

	// 2) FailValidationConflictWithCode 落终态码。
	if err := d.FailValidationConflictWithCode(ctx, row.ID, "validation_conflict", "conflict reason"); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f1)
	if row == nil || row.Status != ValidationFailed || row.ReasonCode != "validation_conflict" || row.LastError != "conflict reason" {
		t.Fatalf("冲突终态码异常: %+v", row)
	}

	// 3) 旧 FinishValidation 保持语义：成功清空 last_error 与 reason_code。
	f2 := seedValqFinding(t, d, taskID, "low")
	if err := d.EnqueueFindingValidation(ctx, f2, 0); err != nil {
		t.Fatal(err)
	}
	items, err = d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("取租约 f2: %v %+v", err, items)
	}
	if err := d.FinishValidation(ctx, items[0].ID, true, ""); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f2)
	if row == nil || row.Status != ValidationDone || row.ReasonCode != "" || row.LastError != "" {
		t.Fatalf("FinishValidation 成功收尾应清空 code/last_error: %+v", row)
	}

	// 4) 租约过期回收：reason_code=lease_expired，last_error 为空时才补文案。
	f3 := seedValqFinding(t, d, taskID, "medium")
	if err := d.EnqueueFindingValidation(ctx, f3, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue SET lease_until=now()-interval '1s' WHERE finding_id=$1`, f3); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f3)
	if row == nil || row.ReasonCode != "lease_expired" || row.LastError == "" {
		t.Fatalf("过期租约回收应落 lease_expired 且补文案: %+v", row)
	}
	// 已有 last_error 时不被租约回收文案覆盖。
	f4 := seedValqFinding(t, d, taskID, "medium")
	if err := d.EnqueueFindingValidation(ctx, f4, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue SET lease_until=now()-interval '1s', last_error='既有失败原因' WHERE finding_id=$1`, f4); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f4)
	if row == nil || row.ReasonCode != "lease_expired" || row.LastError != "既有失败原因" {
		t.Fatalf("既有 last_error 不应被租约回收覆盖: %+v", row)
	}

	// 5) 预算耗尽：reason_code=attempts_exhausted，last_error 为空时才补文案。
	f5 := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, f5, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue SET attempts=max_attempts, last_error='' WHERE finding_id=$1`, f5); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f5)
	if row == nil || row.Status != ValidationDead || row.ReasonCode != "attempts_exhausted" || row.LastError == "" {
		t.Fatalf("死信应落 attempts_exhausted 且补文案: %+v", row)
	}
	f6 := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, f6, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue SET attempts=max_attempts, last_error='既有失败原因' WHERE finding_id=$1`, f6); err != nil {
		t.Fatal(err)
	}
	if _, err := d.LeaseDueValidations(ctx, "owner-reason", 10, time.Minute); err != nil {
		t.Fatal(err)
	}
	row = valqRow(t, d, f6)
	if row == nil || row.Status != ValidationDead || row.ReasonCode != "attempts_exhausted" || row.LastError != "既有失败原因" {
		t.Fatalf("既有 last_error 不应被死信文案覆盖: %+v", row)
	}
}
