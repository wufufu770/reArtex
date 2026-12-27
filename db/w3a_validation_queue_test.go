package db

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// S3-22A / §3.3 D1/D2、§3.4 P2-3：
//   - D1：SetValidationRetest 必须走 lease_owner 归属 CAS，旧 worker 迟到登记不得覆写新租约行；
//   - D2：LeaseDueValidations 三步必须同事务，且发租约子查询必须自带 attempts < max_attempts；
//   - P2-3：last_error / 冲突原因的 2000B 截断必须落在 UTF-8 字符边界。

// TestW3ATruncateValidationErrorRuneBoundary 钉住截断函数的字节上界与 UTF-8 边界。
func TestW3ATruncateValidationErrorRuneBoundary(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{"ascii", strings.Repeat("a", 2500), 2000, strings.Repeat("a", 2000)},
		{"chinese_3byte", strings.Repeat("验", 1000), 2000, strings.Repeat("验", 666)}, // 1998B
		{"emoji_4byte", strings.Repeat("🔥", 1000), 2000, strings.Repeat("🔥", 500)},
		{"short", "中文错误", 2000, "中文错误"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateValidationError(tc.in, tc.limit)
			if got != tc.want || len(got) > tc.limit || !utf8.ValidString(got) {
				t.Fatalf("truncateValidationError(%q, %d) = %q (%dB)，期望 %q",
					tc.name, tc.limit, got, len(got), tc.want)
			}
		})
	}
}

// TestW3ASetValidationRetestRespectsLeaseOwner 钉住「旧 worker 租约过期后迟到
// SetValidationRetest 不得覆写新租约行」。
func TestW3ASetValidationRetestRespectsLeaseOwner(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	f := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, f, FindingValidationPriority("high")); err != nil {
		t.Fatalf("入队: %v", err)
	}

	oldCtx := WithValidationOwner(ctx, "owner-old")
	items, err := d.LeaseDueValidations(oldCtx, "owner-old", 10, 5*time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("旧 owner 取租约: %v %+v", err, items)
	}
	qid := items[0].ID

	// 旧租约过期，新 worker 收回重租。
	if _, err := d.Exec(`UPDATE finding_validation_queue SET lease_until=now()-interval '1s' WHERE id=$1`, qid); err != nil {
		t.Fatal(err)
	}
	newCtx := WithValidationOwner(ctx, "owner-new")
	items, err = d.LeaseDueValidations(newCtx, "owner-new", 10, 5*time.Minute)
	if err != nil || len(items) != 1 || items[0].LeaseOwner != "owner-new" || items[0].Attempts != 2 {
		t.Fatalf("过期租约应被新 owner 收回重租: %v %+v", err, items)
	}

	// 旧 owner 迟到登记 retester 会话句柄：必须被归属 CAS 拒绝。
	if err := d.SetValidationRetest(oldCtx, qid, 4242); err == nil {
		t.Fatal("旧 worker 迟到 SetValidationRetest 不得成功")
	}
	row := valqRow(t, d, f)
	if row.Status != ValidationLeased || row.LeaseOwner != "owner-new" || row.RetestID != 0 {
		t.Fatalf("旧 owner 不得覆写新租约行: %+v", row)
	}

	// 新 owner 正常登记成功。
	if err := d.SetValidationRetest(newCtx, qid, 777); err != nil {
		t.Fatalf("新 owner 登记 retest_id 应成功: %v", err)
	}
	row = valqRow(t, d, f)
	if row.Status != ValidationLeased || row.LeaseOwner != "owner-new" || row.RetestID != 777 {
		t.Fatalf("新 owner 登记结果异常: %+v", row)
	}
}

// w3aWithTempValqTrigger 在测试期内挂一个临时触发器，用于隔离 LeaseDueValidations
// 的单步行为（用例结束或测试进程退出前由 t.Cleanup 精确摘除）。
func w3aWithTempValqTrigger(t *testing.T, d *DB, name, body string, when string) {
	t.Helper()
	fn := "w3a_" + name + "_fn"
	if _, err := d.Exec(`CREATE OR REPLACE FUNCTION ` + fn + `() RETURNS trigger AS $$ ` + body + ` $$ LANGUAGE plpgsql`); err != nil {
		t.Fatalf("建临时触发器函数: %v", err)
	}
	if _, err := d.Exec(`CREATE TRIGGER ` + name + ` BEFORE UPDATE ON finding_validation_queue
 FOR EACH ROW WHEN (` + when + `) EXECUTE FUNCTION ` + fn + `()`); err != nil {
		t.Fatalf("建临时触发器: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DROP TRIGGER IF EXISTS ` + name + ` ON finding_validation_queue`)
		_, _ = d.Exec(`DROP FUNCTION IF EXISTS ` + fn + `()`)
	})
}

// TestW3ALeaseDueValidationsStep3RejectsExhaustedAttempts 把「死信判定」这一步
// 置为 no-op，单独钉住发租约子查询必须自带 attempts < max_attempts。
// 恢复触发器后再断言 attempts 达上限的 queued 行正常进入死信。
func TestW3ALeaseDueValidationsStep3RejectsExhaustedAttempts(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	f := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, f, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue SET attempts=max_attempts WHERE finding_id=$1`, f); err != nil {
		t.Fatal(err)
	}

	// 屏蔽第 2 步的死信 UPDATE，令第 3 步独自面对 attempts >= max_attempts 的 queued 行。
	w3aWithTempValqTrigger(t, d, "w3a_skip_dead_letter",
		`BEGIN RETURN NULL; END;`,
		`NEW.status='dead' AND NEW.reason_code='attempts_exhausted'`)

	items, err := d.LeaseDueValidations(ctx, "owner-w3a", 10, 5*time.Minute)
	if err != nil {
		t.Fatalf("取租约: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("attempts 已达上限的 queued 行不得被领取: %+v", items)
	}
	row := valqRow(t, d, f)
	if row.Status != ValidationQueued || row.Attempts != row.MaxAttempts || row.LeaseOwner != "" {
		t.Fatalf("发租约子查询应拒绝达上限行且不改 attempts: %+v", row)
	}

	// 摘除屏蔽触发器后，同一行必须被死信判定收敛。
	if _, err := d.Exec(`DROP TRIGGER w3a_skip_dead_letter ON finding_validation_queue`); err != nil {
		t.Fatal(err)
	}
	items, err = d.LeaseDueValidations(ctx, "owner-w3a", 10, 5*time.Minute)
	if err != nil || len(items) != 0 {
		t.Fatalf("死信行不得发租约: %v %+v", err, items)
	}
	row = valqRow(t, d, f)
	if row.Status != ValidationDead || row.ReasonCode != "attempts_exhausted" || row.Attempts != row.MaxAttempts {
		t.Fatalf("attempts 达上限的 queued 行应进入死信: %+v", row)
	}
}

// TestW3ALeaseDueValidationsStepsAreAtomic 钉住「收过期 → 判死信 → 发租约」
// 三步必须同事务：令第 3 步失败，前两步的写入必须整体回滚。
func TestW3ALeaseDueValidationsStepsAreAtomic(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()

	// 行 1：leased 且租约已过期（第 1 步应回 queued）。
	fExpired := seedValqFinding(t, d, taskID, "high")
	if err := d.EnqueueFindingValidation(ctx, fExpired, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue
 SET status='leased', lease_owner='owner-dead', lease_until=now()-interval '1s', attempts=1
 WHERE finding_id=$1`, fExpired); err != nil {
		t.Fatal(err)
	}
	// 行 2：queued 且 attempts 达上限（第 2 步应判 dead）。
	fExhausted := seedValqFinding(t, d, taskID, "low")
	if err := d.EnqueueFindingValidation(ctx, fExhausted, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE finding_validation_queue SET attempts=max_attempts WHERE finding_id=$1`, fExhausted); err != nil {
		t.Fatal(err)
	}

	w3aWithTempValqTrigger(t, d, "w3a_fail_lease_step",
		`BEGIN RAISE EXCEPTION 'w3a injected lease failure'; END;`,
		`NEW.status='leased'`)

	if _, err := d.LeaseDueValidations(ctx, "owner-w3a", 10, 5*time.Minute); err == nil {
		t.Fatal("第 3 步写失败必须上抛，不得吞错")
	}
	expired := valqRow(t, d, fExpired)
	if expired.Status != ValidationLeased || expired.LeaseOwner != "owner-dead" {
		t.Fatalf("第 3 步失败时第 1 步的过期回收必须回滚: %+v", expired)
	}
	exhausted := valqRow(t, d, fExhausted)
	if exhausted.Status != ValidationQueued || exhausted.ReasonCode == "attempts_exhausted" {
		t.Fatalf("第 3 步失败时第 2 步的死信判定必须回滚: %+v", exhausted)
	}
}

// TestW3AValidationLongChineseErrorStaysUTF8 钉住三处 2000B 截断劈碎 UTF-8
// 会导致 PG 22021、状态滞留在 leased 的缺陷：中文长原因必须成功迁移状态。
func TestW3AValidationLongChineseErrorStaysUTF8(t *testing.T) {
	d, taskID := valqSetup(t)
	ctx := context.Background()
	// 8 个汉字 × 3B = 24B，×400 = 9600B；2000 % 3 = 2 ⇒ 字节截断落在汉字中间。
	longReason := strings.Repeat("验证失败原因中文", 400)
	if len(longReason) <= 2000 || utf8.RuneStart(longReason[2000]) {
		t.Fatalf("夹具未命中 UTF-8 字节边界劈碎场景: len=%d", len(longReason))
	}

	cases := []struct {
		name       string
		call       func(context.Context, int64, string) error
		wantStatus string
	}{
		{
			name: "FinishValidationWithCode",
			call: func(ctx context.Context, id int64, reason string) error {
				return d.FinishValidationWithCode(ctx, id, false, "w3a_long_utf8", reason)
			},
			wantStatus: ValidationQueued,
		},
		{
			name: "AbandonValidation",
			call: func(ctx context.Context, id int64, reason string) error {
				return d.AbandonValidation(ctx, id, "w3a_long_utf8", reason)
			},
			wantStatus: ValidationDead,
		},
		{
			name: "FailValidationConflictWithCode",
			call: func(ctx context.Context, id int64, reason string) error {
				return d.FailValidationConflictWithCode(ctx, id, "w3a_long_utf8", reason)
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
			owner := "owner-utf8"
			ownerCtx := WithValidationOwner(ctx, owner)
			items, err := d.LeaseDueValidations(ownerCtx, owner, 10, 5*time.Minute)
			if err != nil || len(items) != 1 {
				t.Fatalf("取租约: %v %+v", err, items)
			}
			if err := tc.call(ownerCtx, items[0].ID, longReason); err != nil {
				t.Fatalf("%s 中文长原因应成功迁移状态（不得因 22021 滞留 leased）: %v", tc.name, err)
			}
			row := valqRow(t, d, f)
			if row.Status != tc.wantStatus {
				t.Fatalf("%s 状态迁移异常: got %s want %s", tc.name, row.Status, tc.wantStatus)
			}
			if row.LastError == "" || len(row.LastError) > 2000 || !utf8.ValidString(row.LastError) {
				t.Fatalf("%s last_error 应为合法 UTF-8 且 ≤2000B: len=%d valid=%v",
					tc.name, len(row.LastError), utf8.ValidString(row.LastError))
			}
			if !strings.HasPrefix(longReason, row.LastError) {
				t.Fatalf("%s last_error 应为原原因的字符边界前缀", tc.name)
			}
		})
	}
}
