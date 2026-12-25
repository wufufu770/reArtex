package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 本文件只做纯函数/静态测试：不连库、不执行任何 DDL/DML。

func TestPartitionPlanMonthCalculation(t *testing.T) {
	dec := time.Date(2025, 12, 17, 9, 30, 0, 0, time.FixedZone("CST", 8*3600))
	if got := MonthStart(dec); !got.Equal(time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("MonthStart 未按 UTC 归月初: %s", got)
	}
	if got := NextMonthStart(dec); !got.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("跨年 NextMonthStart 错误: %s", got)
	}
	if got := MonthLabel(dec); got != "2025_12" {
		t.Fatalf("MonthLabel 错误: %s", got)
	}

	months := PartitionMonths(time.Date(2025, 11, 20, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC), 0)
	want := []string{"2025_11", "2025_12", "2026_01", "2026_02"}
	if len(months) != len(want) {
		t.Fatalf("月份数量应为 %d，得到 %d", len(want), len(months))
	}
	for i, m := range months {
		if m.Label != want[i] || m.Start.Day() != 1 || m.End.Day() != 1 || !m.Start.Before(m.End) {
			t.Fatalf("月份 %d 边界异常: %+v", i, m)
		}
		if i > 0 && !months[i-1].End.Equal(m.Start) {
			t.Fatalf("月份区间应连续不重叠: %s -> %s", months[i-1].End, m.Start)
		}
	}

	if got := PartitionMonths(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 10); len(got) != 0 {
		t.Fatalf("逆序区间应返回空，得到 %d 个月", len(got))
	}
	longRange := PartitionMonths(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 1000)
	if len(longRange) != maxSuggestedMonths {
		t.Fatalf("月份上限应钳制为 %d，得到 %d", maxSuggestedMonths, len(longRange))
	}

	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	empty := SuggestedPartitionMonths(nil, nil, now, 0)
	if len(empty) != 2 || empty[0].Label != "2026_06" || empty[1].Label != "2026_07" {
		t.Fatalf("空表应给出当前月与次月，得到 %+v", empty)
	}
	oldest := time.Date(2026, 3, 31, 23, 0, 0, 0, time.UTC)
	newest := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	span := SuggestedPartitionMonths(&oldest, &newest, now, 0)
	if span[0].Label != "2026_03" || span[len(span)-1].Label != "2026_07" {
		t.Fatalf("应覆盖最旧月并预留次月：%s .. %s", span[0].Label, span[len(span)-1].Label)
	}
	swapped := SuggestedPartitionMonths(&newest, &oldest, now, 0)
	if swapped[0].Label != span[0].Label || swapped[len(swapped)-1].Label != span[len(swapped)-1].Label {
		t.Fatal("边界反序时应自动交换")
	}
}

func TestPartitionPlanPruningPredicates(t *testing.T) {
	m := PartitionMonth{
		Label: "2026_01",
		Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	}
	want := "ts >= '2026-01-01T00:00:00Z' AND ts < '2026-02-01T00:00:00Z'"
	if got := PartitionPrunePredicate("ts", m); got != want {
		t.Fatalf("剪枝谓词错误: got %q, want %q", got, want)
	}
	if got := PartitionPrunePredicate("created_at; DROP TABLE x", m); got != "" {
		t.Fatalf("非白名单时间列必须被拒绝，得到 %q", got)
	}
	if got := PartitionPruneQueryPredicate("created_at"); got != "created_at >= $1 AND created_at < $2" {
		t.Fatalf("参数化剪枝模板错误: %q", got)
	}
	if got := PartitionPruneQueryPredicate("id"); got != "" {
		t.Fatalf("非白名单列不应生成剪枝模板: %q", got)
	}

	targets := PartitionTargets()
	if len(targets) != 3 || targets[0].Table != "llm_usage" || targets[1].Table != "llm_records" || targets[2].Table != "activity" {
		t.Fatalf("目标表顺序异常: %+v", targets)
	}
	for _, target := range targets {
		prunes := PartitionPruningFor(target, []PartitionMonth{m})
		if len(prunes) < 2 {
			t.Fatalf("%s 剪枝条件不足", target.Table)
		}
		exact := PartitionPrunePredicate(target.TSColumn, m)
		found := false
		for _, p := range prunes {
			if p.Predicate == exact {
				found = true
			}
			if strings.Contains(p.Predicate, "date_trunc(") {
				t.Fatalf("%s 剪枝条件不得对分区键套函数: %s", target.Table, p.Predicate)
			}
		}
		if !found {
			t.Fatalf("%s 缺少精确单月剪枝谓词 %q", target.Table, exact)
		}
	}
}

func TestPartitionPlanAuditExclusion(t *testing.T) {
	forbidden := ForbiddenPartitionTables()
	if len(forbidden) != 2 || forbidden[0] != "audit_events" || forbidden[1] != "audit_anchors" {
		t.Fatalf("审计禁止清单异常: %v", forbidden)
	}
	plan := StaticPartitionPlan(time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC))
	if err := ValidatePartitionPlan(plan); err != nil {
		t.Fatalf("静态规划自检失败: %v", err)
	}
	protected := make(map[string]AuditProtection)
	for _, a := range plan.AuditProtected {
		protected[a.Table] = a
	}
	for _, name := range forbidden {
		a, ok := protected[name]
		if !ok {
			t.Fatalf("审计保护清单缺少 %s", name)
		}
		if !strings.Contains(a.Reason, "严禁分区") {
			t.Fatalf("%s 未明确禁止分区: %s", name, a.Reason)
		}
		if strings.Contains(plan.DryRunSQL, name) {
			t.Fatalf("DryRun SQL 不应出现审计表 %s", name)
		}
		if !strings.Contains(plan.String(), name) {
			t.Fatalf("文本报告应显式列出禁止表 %s", name)
		}
	}
	upper := strings.ToUpper(plan.DryRunSQL)
	for _, bad := range []string{"DELETE FROM", "TRUNCATE", "DROP TABLE", "DROP DATABASE"} {
		if strings.Contains(upper, bad) {
			t.Fatalf("DryRun SQL 不得包含破坏性语句 %q", bad)
		}
	}
	for _, s := range plan.Tables {
		for _, c := range s.Checks {
			for _, name := range forbidden {
				if strings.Contains(c.SQL, name) {
					t.Fatalf("%s 校验项 %s 的 SQL 不应引用 %s", s.Table, c.ID, name)
				}
			}
		}
	}

	// DSN 闸门纯文本校验：绝不建立连接。
	for _, dsn := range []string{
		"",
		"postgres://u:p@127.0.0.1:5432/artex",
		"postgres://u:p@127.0.0.1:5432/artex_dev",
		"postgres://u:p@127.0.0.1:5432/artex_testing",
	} {
		if _, err := ValidateDerivedPartitionDSN(dsn); err == nil {
			t.Fatalf("必须拒绝非派生测试库 DSN %q", dsn)
		}
	}
	for _, dsn := range []string{
		"postgres://u:p@127.0.0.1:5432/artex_test_partition3c",
		"host=127.0.0.1 dbname=artex_test_db sslmode=disable",
	} {
		name, err := ValidateDerivedPartitionDSN(dsn)
		if err != nil || !strings.HasPrefix(name, DerivedPartitionDBPrefix) {
			t.Fatalf("应接受派生测试库 DSN %q，得到 name=%q err=%v", dsn, name, err)
		}
	}
}

func TestPartitionPlanRollbackAndChecklistCompleteness(t *testing.T) {
	rollback := PartitionRollbackSteps()
	joined := strings.Join(rollback, "\n")
	for _, must := range []string{
		"DETACH PARTITION", "CONCURRENTLY", "事务块外", "零改动", "audit_events / audit_anchors",
	} {
		if !strings.Contains(joined, must) {
			t.Fatalf("回滚清单缺少 %q: %s", must, joined)
		}
	}

	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	months := SuggestedPartitionMonths(nil, nil, now, 2)
	requiredCats := []string{"主键", "外键", "非空", "角色授权", "影子表", "索引", "逐分区 CONCURRENTLY", "ATTACH PARTITION", "校验", "回滚"}
	for _, target := range PartitionTargets() {
		checks := PartitionChecks(target, months)
		order := map[string]int{}
		cats := map[string]bool{}
		for i, c := range checks {
			if _, ok := order[c.Category]; !ok {
				order[c.Category] = i
			}
			cats[c.Category] = true
			if !c.Blocking {
				t.Fatalf("%s 校验项 %s 必须为阻塞项", target.Table, c.ID)
			}
		}
		for _, cat := range requiredCats {
			if !cats[cat] {
				t.Fatalf("%s 校验清单缺少类别 %q", target.Table, cat)
			}
		}
		if !(order["影子表"] < order["索引"] && order["索引"] < order["逐分区 CONCURRENTLY"] &&
			order["逐分区 CONCURRENTLY"] < order["ATTACH PARTITION"] &&
			order["ATTACH PARTITION"] < order["校验"] && order["校验"] < order["回滚"]) {
			t.Fatalf("%s 校验清单顺序错误: %v", target.Table, order)
		}
		allSQL := strings.Join(checkSQLs(checks), "\n") + "\n" + strings.Join(checkDetails(checks), "\n")
		for _, must := range []string{
			"CREATE TABLE " + shadowName(target.Table) + " (LIKE " + target.Table,
			"PARTITION BY RANGE (" + target.TSColumn + ")",
			"PRIMARY KEY (id, " + target.TSColumn + ")",
			"CREATE INDEX ON ONLY " + shadowName(target.Table),
			"CREATE INDEX CONCURRENTLY ON " + partitionName(target.Table, months[0]),
			"ALTER TABLE " + shadowName(target.Table) + " ATTACH PARTITION " + partitionName(target.Table, months[0]) + " FOR VALUES FROM",
			"ALTER TABLE " + shadowName(target.Table) + " DETACH PARTITION",
			"CONCURRENTLY",
			"information_schema.role_table_grants",
			"pg_constraint",
		} {
			if !strings.Contains(allSQL, must) {
				t.Fatalf("%s 清单缺少 %q", target.Table, must)
			}
		}
		if target.Table == "activity" {
			if !strings.Contains(allSQL, "REFERENCES explorations(id) ON DELETE CASCADE") ||
				!strings.Contains(allSQL, "REFERENCES exploration_nodes(id) ON DELETE SET NULL") {
				t.Fatal("activity 缺少出向外键核对说明")
			}
		}
		if target.Table == "llm_records" {
			if !strings.Contains(allSQL, "可为 NULL") {
				t.Fatal("llm_records 未标注可空 ts 风险")
			}
		}
	}

	// 静态自检应能识别篡改后的非只读规划。
	plan := StaticPartitionPlan(now)
	tampered := *plan
	tampered.ReadOnly = false
	if err := ValidatePartitionPlan(&tampered); err == nil {
		t.Fatal("ReadOnly=false 的规划应被自检拒绝")
	}
	noAudit := *plan
	noAudit.AuditProtected = nil
	if err := ValidatePartitionPlan(&noAudit); err == nil {
		t.Fatal("缺少审计保护清单应被自检拒绝")
	}
	badSQL := *plan
	badSQL.DryRunSQL = plan.DryRunSQL + "\nDELETE FROM audit_events;"
	if err := ValidatePartitionPlan(&badSQL); err == nil {
		t.Fatal("DryRun SQL 含审计表删除语句应被自检拒绝")
	}
}

func TestPartitionPlanDefaultDryRunConstraint(t *testing.T) {
	plan := StaticPartitionPlan(time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC))
	if !plan.ReadOnly || !plan.DryRun {
		t.Fatal("静态规划必须 ReadOnly=true 且 DryRun=true")
	}
	if _, err := PartitionPlan(context.Background(), nil); err == nil {
		t.Fatal("空 DB 必须返回错误，不得静默连库或生成假规划")
	}

	// 脚本的静态闸门：默认 dry-run、显式 APPLY_PARTITION + 派生库 DSN 才允许影子表迁移。
	script, err := os.ReadFile(filepath.Join("..", "scripts", "migrate-llm-usage-partition.sh"))
	if err != nil {
		t.Fatalf("读取迁移脚本失败: %v", err)
	}
	text := string(script)
	for _, must := range []string{
		`DRY_RUN="${DRY_RUN:-1}"`,
		`APPLY_PARTITION`,
		`ARTEX_PG_DSN`,
		DerivedPartitionDBPrefix,
		"DETACH PARTITION",
		"CONCURRENTLY",
		"ValidateDerivedPartitionDSN",
		"StaticPartitionPlan",
		"PartitionDryRunPreview",
	} {
		if !strings.Contains(text, must) {
			t.Fatalf("迁移脚本缺少安全约束 %q", must)
		}
	}
	for _, banned := range []string{
		"postgres://artex:",
		"secrets/pg_dsn_admin",
		"DROP TABLE llm_usage",
		"DELETE FROM audit_events",
	} {
		if strings.Contains(text, banned) {
			t.Fatalf("迁移脚本不得包含 %q", banned)
		}
	}
}

func checkDetails(checks []PartitionCheck) []string {
	out := make([]string, 0, len(checks))
	for _, c := range checks {
		out = append(out, c.Detail)
	}
	return out
}

func checkSQLs(checks []PartitionCheck) []string {
	out := make([]string, 0, len(checks))
	for _, c := range checks {
		out = append(out, c.SQL)
	}
	return out
}
