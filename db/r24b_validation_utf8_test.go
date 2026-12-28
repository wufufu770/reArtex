package db

// S3-24B 发现 1/2：truncateValidationError 只用 strings.ToValidUTF8，未去 NUL
// （U+0000 是合法 UTF-8 但 PG text/jsonb 拒绝，22021/22P05）；code/reason_code
// 同样未经 utf8Clean 归一。断言先于实现落地。

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestR24BTruncateValidationErrorStripsNUL(t *testing.T) {
	const dirty = "失败\x00原因\xff\x80尾巴"
	got := truncateValidationError(dirty, 2000)
	if strings.ContainsRune(got, 0) {
		t.Fatalf("NUL 必须被清除：got=%q", got)
	}
	if !utf8.ValidString(got) || !strings.Contains(got, "\uFFFD") {
		t.Fatalf("非法字节应归一为 U+FFFD：got=%q", got)
	}
	if got != "失败原因\uFFFD尾巴" {
		t.Fatalf("归一结果异常：got=%q", got)
	}
	// 长串同时命中去 NUL、归一与 2000B 字符边界回退。
	longDirty := "验\x00" + strings.Repeat("证", 800) + "\xff尾"
	longGot := truncateValidationError(longDirty, 2000)
	if strings.ContainsRune(longGot, 0) || !utf8.ValidString(longGot) || len(longGot) > 2000 {
		t.Fatalf("长串去 NUL+归一+截断异常：len=%d got=%q", len(longGot), longGot)
	}
}

func TestR24BValidationNULCodeAndReasonNo22021(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	const dirtyCode = "r24b_\x00\xff_code"
	const dirtyReason = "r24b_\x00\xfe\x80_reason"

	cases := []struct {
		name       string
		ok         bool
		call       func(context.Context, int64, string, string) error
		wantStatus string
	}{
		{
			name: "FinishValidationWithCode-ok",
			ok:   true,
			call: func(ctx context.Context, id int64, code, reason string) error {
				return d.FinishValidationWithCode(ctx, id, true, code, reason)
			},
			wantStatus: ValidationDone,
		},
		{
			name: "FinishValidationWithCode-fail",
			call: func(ctx context.Context, id int64, code, reason string) error {
				return d.FinishValidationWithCode(ctx, id, false, code, reason)
			},
			wantStatus: ValidationQueued,
		},
		{
			name: "AbandonValidation",
			call: func(ctx context.Context, id int64, code, reason string) error {
				return d.AbandonValidation(ctx, id, code, reason)
			},
			wantStatus: ValidationDead,
		},
		{
			name: "FailValidationConflictWithCode",
			call: func(ctx context.Context, id int64, code, reason string) error {
				return d.FailValidationConflictWithCode(ctx, id, code, reason)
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
			owner := "owner-r24b-nul"
			ownerCtx := WithValidationOwner(ctx, owner)
			items, err := d.LeaseDueValidations(ownerCtx, owner, 10, 5*time.Minute)
			if err != nil || len(items) != 1 {
				t.Fatalf("取租约: %v %+v", err, items)
			}
			if err := tc.call(ownerCtx, items[0].ID, dirtyCode, dirtyReason); err != nil {
				t.Fatalf("%s 含 NUL 的 code/reason 不得触发 PG 22021：%v", tc.name, err)
			}
			row := valqRow(t, d, f)
			if row.Status != tc.wantStatus {
				t.Fatalf("%s 状态迁移异常：got %s want %s", tc.name, row.Status, tc.wantStatus)
			}
			if strings.ContainsRune(row.ReasonCode, 0) || !utf8.ValidString(row.ReasonCode) ||
				!strings.Contains(row.ReasonCode, "\uFFFD") || !strings.Contains(row.ReasonCode, "r24b_") {
				t.Fatalf("%s reason_code 应已去 NUL 并归一：%q", tc.name, row.ReasonCode)
			}
			if strings.ContainsRune(row.LastError, 0) || !utf8.ValidString(row.LastError) {
				t.Fatalf("%s last_error 应已去 NUL 并归一：%q", tc.name, row.LastError)
			}
			if !tc.ok && !strings.Contains(row.LastError, "\uFFFD") {
				t.Fatalf("%s last_error 应保留归一后的原因：%q", tc.name, row.LastError)
			}
		})
	}
}
