package db

// S3-23A 发现 3：truncateValidationError 未归一非法 UTF-8，短串含非法字节会把
// PG 22021 带进 last_error 写入，导致状态迁移失败、行滞留 leased。先钉断言。

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestR23BTruncateValidationErrorNormalizesInvalidUTF8(t *testing.T) {
	const shortBad = "失败原因\xff\xfe非法字节\x80"
	got := truncateValidationError(shortBad, 2000)
	if !utf8.ValidString(got) {
		t.Fatalf("短串非法 UTF-8 必须归一为合法 UTF-8：got=%q", got)
	}
	if !strings.Contains(got, "\uFFFD") {
		t.Fatalf("非法字节应替换为 U+FFFD：got=%q", got)
	}
	// strings.ToValidUTF8 把连续非法字节折叠为一个 U+FFFD。
	if got != "失败原因\uFFFD非法字节\uFFFD" {
		t.Fatalf("归一结果异常：got=%q", got)
	}
	// 长串同时命中归一与 2000B 字符边界回退。
	longBad := strings.Repeat("验", 700) + "\xff" + strings.Repeat("证", 700)
	longGot := truncateValidationError(longBad, 2000)
	if !utf8.ValidString(longGot) || len(longGot) > 2000 {
		t.Fatalf("长串归一+截断异常：len=%d valid=%v", len(longGot), utf8.ValidString(longGot))
	}
}

func TestR23BValidationInvalidUTF8ErrorNo22021(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	const badReason = "验证器返回非法字节\xff\xfe\x80（短串）"

	cases := []struct {
		name       string
		call       func(context.Context, int64, string) error
		wantStatus string
	}{
		{
			name: "FinishValidationWithCode",
			call: func(ctx context.Context, id int64, reason string) error {
				return d.FinishValidationWithCode(ctx, id, false, "r23b_bad_utf8", reason)
			},
			wantStatus: ValidationQueued,
		},
		{
			name: "AbandonValidation",
			call: func(ctx context.Context, id int64, reason string) error {
				return d.AbandonValidation(ctx, id, "r23b_bad_utf8", reason)
			},
			wantStatus: ValidationDead,
		},
		{
			name: "FailValidationConflictWithCode",
			call: func(ctx context.Context, id int64, reason string) error {
				return d.FailValidationConflictWithCode(ctx, id, "r23b_bad_utf8", reason)
			},
			wantStatus: ValidationFailed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := seedValqFinding(t, d, taskID, "high")
			if err := d.EnqueueFindingValidation(ctx, f, 0); err != nil {
				t.Fatal(err)
			}
			owner := "owner-r23b-utf8"
			ownerCtx := WithValidationOwner(ctx, owner)
			items, err := d.LeaseDueValidations(ownerCtx, owner, 10, 5*time.Minute)
			if err != nil || len(items) != 1 {
				t.Fatalf("取租约: %v %+v", err, items)
			}
			if err := tc.call(ownerCtx, items[0].ID, badReason); err != nil {
				t.Fatalf("%s 短串非法 UTF-8 不得触发 PG 22021：%v", tc.name, err)
			}
			row := valqRow(t, d, f)
			if row.Status != tc.wantStatus {
				t.Fatalf("%s 状态迁移异常：got %s want %s", tc.name, row.Status, tc.wantStatus)
			}
			if !utf8.ValidString(row.LastError) || !strings.Contains(row.LastError, "\uFFFD") {
				t.Fatalf("%s last_error 应已归一为合法 UTF-8：%q", tc.name, row.LastError)
			}
		})
	}
}
