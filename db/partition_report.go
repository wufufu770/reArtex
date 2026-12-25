// 3C 后置卡：非审计表按月 RANGE 分区的安全规划与只读校验面。
//
// 本文件只做两件事：
//  1. 纯只读盘点 PartitionPlan(ctx, d)：只发 SELECT，统计 llm_usage → llm_records →
//     activity 三张非审计高增长表的现有行数、ts 边界、逐月行数、主键/外键/角色授权，
//     推导按月 RANGE 分区建议、剪枝条件与影子表切换校验清单；
//  2. 纯函数月份/剪枝/清单推导与 DryRun SQL 预览：供运维脚本离线打印，不连库、不执行 DDL。
//
// 硬性边界（审计链零触碰）：
//   - audit_events / audit_anchors 严禁分区、DETACH、DELETE、TRUNCATE、重写或重建；
//     它们只出现在「禁止清单」中（可选的只读行数盘点），从不出现在任何生成的 DDL 里。
//   - 本文件绝不重建/改写现役表。所有 DDL 预览与脚本的 APPLY 路径都只作用于
//     「<table>_part_shadow」影子表，且仅在显式确认 + 派生测试库（artex_test_*）上 rehearsal。
//   - 普通查询与迁移规划分工见 db/role.go：运行期角色 artex_app 没有 DDL 权限，
//     真正的影子表切换必须由持 DDL 权限的迁移连接在人工批准后完成。

package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// DerivedPartitionDBPrefix 是脚本 APPLY 路径唯一允许落 DDL 的派生测试库前缀，
	// 与 internal/testdb 的 derivedDBNamePrefix 对齐；现役库/开发库一律拒绝。
	DerivedPartitionDBPrefix = "artex_test_"

	// DefaultAppRole 的授权核对见 db/role_grants.sql（此处只引用常量，不改授权）。
	partitionAppRole           = DefaultAppRole
	maxSuggestedMonths         = 36
	maxMonthlyGroupBuckets     = 60
	shadowSuffix               = "_part_shadow"
	auditChainForbiddenReason  = "审计哈希链：digest 逐条链接 prev_digest，分区/DETACH/删改任何一行都会让 VerifyAuditChain 报断裂，外部锚点亦会失配；严禁分区、删除、TRUNCATE 或重建"
	auditAnchorForbiddenReason = "外部锚点第二介质落痕：用于识破链尾整体重写，append-only；严禁分区、删除、TRUNCATE 或重建"
)

// PartitionTarget 是单张非审计表的静态分区规划元数据。
type PartitionTarget struct {
	Table            string
	TSColumn         string
	PKRequirement    string
	OutgoingFKs      []string // 现役表上的入向子表外键（需在新父表重建；LIKE 不复制 FK）
	IncomingFKs      string   // 指向本表的 FK 核对说明
	NullTSNote       string
	IndexNames       []string
	PruningTemplates []string
	Rationale        string
}

// PartitionMonth 是一个自然月 RANGE 分区（UTC，左闭右开）。
type PartitionMonth struct {
	Label   string    // "2026_01"
	Start   time.Time // 含，UTC 月初
	End     time.Time // 不含，UTC 次月初
	EstRows int64     // 只读盘点得到的该月行数（离线规划为 0）
	HasRows bool      // 是否来自实际盘点
}

// PartitionPruning 是一条时间剪枝条件说明。
type PartitionPruning struct {
	Table        string
	TSColumn     string
	Predicate    string // 精确单月谓词（常量，不含用户输入）
	QueryPattern string // 参数化查询模板
	Note         string
}

// PartitionCheck 是切换前必须逐条核对的校验项。
type PartitionCheck struct {
	ID       string
	Category string // 主键 / 外键 / 非空 / 角色授权 / 影子表 / 索引 / 挂载 / 校验 / 回滚
	Detail   string
	SQL      string // 只读核对 SQL 或影子表 DDL 预览（本文件从不执行）
	Blocking bool
}

// MonthlyPartitionCount 是只读 GROUP BY 得到的单月行数。
type MonthlyPartitionCount struct {
	Month string // "YYYY-MM"（UTC）
	Rows  int64
}

// PartitionTableStat 是一张非审计表的只读盘点 + 建议规划。
type PartitionTableStat struct {
	Table              string
	TSColumn           string
	Rows               int64
	NullTS             int64
	OldestTS           *time.Time
	NewestTS           *time.Time
	AlreadyPartitioned bool
	PKDef              string
	OutgoingFKDefs     []string
	IncomingFKDefs     []string
	RoleGrants         map[string][]string
	MonthlyRows        []MonthlyPartitionCount
	SuggestedMonths    []PartitionMonth
	Pruning            []PartitionPruning
	Checks             []PartitionCheck
	Error              string
}

// AuditProtection 是禁止分区/删除的审计表保护条目。
type AuditProtection struct {
	Table   string
	Rows    int64
	Counted bool
	Reason  string
}

// PartitionPlanData 是 PartitionPlan 的结构化输出。
type PartitionPlanData struct {
	GeneratedAt    time.Time
	ReadOnly       bool
	DryRun         bool
	Tables         []PartitionTableStat
	AuditProtected []AuditProtection
	DryRunSQL      string
	RollbackSteps  []string
}

// PartitionTargets 返回三张非审计目标表的静态规划元数据副本（顺序：llm_usage → llm_records → activity）。
func PartitionTargets() []PartitionTarget {
	out := make([]PartitionTarget, 0, len(partitionTargets))
	for _, t := range partitionTargets {
		cp := t
		cp.OutgoingFKs = append([]string(nil), t.OutgoingFKs...)
		cp.IndexNames = append([]string(nil), t.IndexNames...)
		cp.PruningTemplates = append([]string(nil), t.PruningTemplates...)
		out = append(out, cp)
	}
	return out
}

var partitionTargets = []PartitionTarget{
	{
		Table:         "llm_usage",
		TSColumn:      "ts",
		PKRequirement: "现役 PRIMARY KEY (id) 不含分区键 ⇒ 影子表必须改为 PRIMARY KEY (id, ts)，并保留 id 的 BIGSERIAL 默认值/序列",
		IncomingFKs:   "无入向 FK（db/schema.sql 与 db/llm_usage.go 核对）；仍须以 pg_constraint 只读复核",
		NullTSNote:    "ts TIMESTAMPTZ NOT NULL DEFAULT now()，无 NULL 桶；影子表沿用 NOT NULL",
		IndexNames:    []string{"idx_llm_usage_task", "idx_llm_usage_model", "idx_llm_usage_exp"},
		PruningTemplates: []string{
			"ts >= $1 AND ts < $2",
			"ts >= now() - interval '30 days'",
		},
		Rationale: "轻量 token 计量台账（无正文），高频追加，按月 RANGE 便于按时间剪枝与冷备归档；不影响成本归因口径",
	},
	{
		Table:         "llm_records",
		TSColumn:      "ts",
		PKRequirement: "现役 PRIMARY KEY (id) 不含分区键 ⇒ 影子表必须改为 PRIMARY KEY (id, ts)，并保留 id 的 BIGSERIAL 默认值/序列",
		IncomingFKs:   "无入向 FK（db/commands.go 核对）；仍须以 pg_constraint 只读复核",
		NullTSNote:    "⚠ 现役 ts TIMESTAMPTZ DEFAULT now() 可为 NULL，而 RANGE 分区键必须 NOT NULL：切换前须按 id 回填 NULL ts 并加 NOT NULL，影子表启用 ts NOT NULL",
		IndexNames:    []string{"idx_llm_records_ts", "idx_llm_records_session"},
		PruningTemplates: []string{
			"ts >= $1 AND ts < $2",
			"ts IS NOT NULL AND ts >= now() - interval '14 days'",
		},
		Rationale: "全量请求/响应原文调试记录，高增长且含敏感内容，默认 14 天留存（与 evidence 留存盘点一致）",
	},
	{
		Table:         "activity",
		TSColumn:      "created_at",
		PKRequirement: "现役 PRIMARY KEY (id) 不含分区键 ⇒ 影子表必须改为 PRIMARY KEY (id, created_at)，并保留 id 的 BIGSERIAL 默认值/序列",
		OutgoingFKs: []string{
			"exploration_id BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE",
			"node_id BIGINT REFERENCES exploration_nodes(id) ON DELETE SET NULL",
		},
		IncomingFKs: "无入向 FK（db/schema.sql 全量核对）；仍须以 pg_constraint 只读复核",
		NullTSNote:  "created_at TIMESTAMPTZ NOT NULL DEFAULT now()，无 NULL 桶；影子表沿用 NOT NULL",
		IndexNames: []string{
			"idx_act_node", "idx_act_since", "idx_act_tool_call",
			"idx_act_worker", "idx_act_main_seg", "idx_act_result_usage",
		},
		PruningTemplates: []string{
			"created_at >= $1 AND created_at < $2",
			"exploration_id = $1 AND created_at >= $2",
		},
		Rationale: "任务活动流，按 exploration_id 高频分页；分区必须保留 (exploration_id, ..., id) 复合索引以维持分页与级联删除性能",
	},
}

// ForbiddenPartitionTables 返回严禁分区/删除的审计链表清单。
func ForbiddenPartitionTables() []string {
	return []string{"audit_events", "audit_anchors"}
}

// AllowedPartitionTSColumns 是允许出现在生成 SQL 中的时间列白名单。
func AllowedPartitionTSColumns() map[string]bool {
	return map[string]bool{"ts": true, "created_at": true}
}

func allowedTSColumn(col string) bool {
	return AllowedPartitionTSColumns()[col]
}

// MonthStart 返回 t 所在 UTC 自然月的月初（含）。
func MonthStart(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// NextMonthStart 返回 t 所在 UTC 自然月的次月初（不含）。
func NextMonthStart(t time.Time) time.Time {
	return MonthStart(t).AddDate(0, 1, 0)
}

// MonthLabel 返回 "YYYY_MM" 形式的分区后缀（UTC）。
func MonthLabel(t time.Time) string {
	return MonthStart(t).Format("2006_01")
}

// PartitionMonths 生成 [from, to) 覆盖的 UTC 自然月列表（左闭右开），最多 limit 个月。
// limit <= 0 时取 maxSuggestedMonths；上限硬钳制，防止异常时间戳导致规划爆炸。
func PartitionMonths(from, to time.Time, limit int) []PartitionMonth {
	if limit <= 0 {
		limit = maxSuggestedMonths
	}
	if limit > maxSuggestedMonths {
		limit = maxSuggestedMonths
	}
	start := MonthStart(from)
	end := NextMonthStart(to)
	if !start.Before(end) {
		return nil
	}
	out := make([]PartitionMonth, 0, limit)
	for m := start; m.Before(end) && len(out) < limit; m = m.AddDate(0, 1, 0) {
		next := m.AddDate(0, 1, 0)
		out = append(out, PartitionMonth{Label: MonthLabel(m), Start: m, End: next})
	}
	return out
}

// SuggestedPartitionMonths 依据现有 ts 边界与当前时间给出建议分区月份：
// 覆盖最旧数据所在月 ~ max(最新数据, now) 的次月（为在途写入预留），上限 maxSuggestedMonths。
// 空表时给出当前月与次月两个月。
func SuggestedPartitionMonths(oldest, newest *time.Time, now time.Time, limit int) []PartitionMonth {
	if limit <= 0 {
		limit = maxSuggestedMonths
	}
	if limit > maxSuggestedMonths {
		limit = maxSuggestedMonths
	}
	ref := now.UTC()
	from := ref
	to := ref
	if oldest != nil {
		from = oldest.UTC()
	}
	if newest != nil {
		to = newest.UTC()
	}
	if from.After(to) {
		from, to = to, from
	}
	if to.Before(ref) {
		to = ref
	}
	// 预留最新数据/当前月之后的一个月，避免上线即无分区可写：
	// PartitionMonths 以 NextMonthStart(to) 作为排斥上界，故传入次月初即可覆盖到次月。
	future := MonthStart(to).AddDate(0, 1, 0)
	return PartitionMonths(from, future, limit)
}

// PartitionPrunePredicate 返回单月精确剪枝谓词（UTC，左闭右开）。
// tsColumn 必须在白名单内，否则返回空串。
func PartitionPrunePredicate(tsColumn string, m PartitionMonth) string {
	if !allowedTSColumn(tsColumn) || !m.Start.Before(m.End) {
		return ""
	}
	return fmt.Sprintf("%s >= '%s' AND %s < '%s'",
		tsColumn, m.Start.UTC().Format(time.RFC3339),
		tsColumn, m.End.UTC().Format(time.RFC3339))
}

// PartitionPruneQueryPredicate 返回任意时间窗的参数化剪枝谓词，便于业务查询复用。
func PartitionPruneQueryPredicate(tsColumn string) string {
	if !allowedTSColumn(tsColumn) {
		return ""
	}
	return fmt.Sprintf("%s >= $1 AND %s < $2", tsColumn, tsColumn)
}

// PartitionPruningFor 生成某张表的剪枝条件清单（精确单月 + 参数化模板）。
func PartitionPruningFor(t PartitionTarget, months []PartitionMonth) []PartitionPruning {
	if !allowedTSColumn(t.TSColumn) {
		return nil
	}
	out := make([]PartitionPruning, 0, len(months)+len(t.PruningTemplates))
	for _, m := range months {
		out = append(out, PartitionPruning{
			Table:        t.Table,
			TSColumn:     t.TSColumn,
			Predicate:    PartitionPrunePredicate(t.TSColumn, m),
			QueryPattern: PartitionPruneQueryPredicate(t.TSColumn),
			Note:         "命中单月分区，规划器可剪掉其余月份（UTC 左闭右开，避免跨月边界重复/漏行）",
		})
	}
	for _, pattern := range t.PruningTemplates {
		if pattern == "" {
			continue
		}
		out = append(out, PartitionPruning{
			Table:        t.Table,
			TSColumn:     t.TSColumn,
			Predicate:    pattern,
			QueryPattern: PartitionPruneQueryPredicate(t.TSColumn),
			Note:         "业务查询时间窗剪枝模板：谓词必须直接落在分区键上，禁止对分区键套函数（如 date_trunc(ts)）",
		})
	}
	return out
}

// shadowName 返回影子表名；仅由静态白名单表名派生。
func shadowName(table string) string {
	return table + shadowSuffix
}

// partitionName 返回影子表的单月分区名。
func partitionName(table string, m PartitionMonth) string {
	return shadowName(table) + "_" + m.Label
}

// PartitionChecks 生成单张表的完整校验清单：主键/外键/非空/角色授权 +
// 影子表 + CREATE INDEX ON ONLY + 逐分区 CONCURRENTLY + ATTACH PARTITION + 回滚。
func PartitionChecks(t PartitionTarget, months []PartitionMonth) []PartitionCheck {
	if !allowedTSColumn(t.TSColumn) {
		return nil
	}
	shadow := shadowName(t.Table)
	prefix := fmt.Sprintf("-- %s 按月 RANGE 分区 dry-run 预览（仅影子表，现役 %s 与审计链零触碰）", t.Table, t.Table)

	checks := []PartitionCheck{
		{
			ID:       t.Table + "-PK",
			Category: "主键",
			Detail:   t.PKRequirement + "；RANGE 分区表所有 PK/UNIQUE 必须包含分区键",
			SQL:      fmt.Sprintf("SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = '%s'::regclass AND contype = 'p';", t.Table),
			Blocking: true,
		},
		{
			ID:       t.Table + "-FK-IN",
			Category: "外键",
			Detail:   t.IncomingFKs + "；如存在入向 FK，须先评估级联与锁行为，不得直接切换",
			SQL:      fmt.Sprintf("SELECT conname, conrelid::regclass::text FROM pg_constraint WHERE confrelid = '%s'::regclass AND contype = 'f';", t.Table),
			Blocking: true,
		},
		{
			ID:       t.Table + "-FK-OUT",
			Category: "外键",
			Detail:   "影子父表需重建出向外键（CREATE TABLE ... LIKE 不复制 REFERENCES）；现役：" + strings.Join(nonEmptyOrDefault(t.OutgoingFKs, "无出向外键"), "; "),
			SQL:      fmt.Sprintf("SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = '%s'::regclass AND contype = 'f';", t.Table),
			Blocking: true,
		},
		{
			ID:       t.Table + "-TS-NOT-NULL",
			Category: "非空",
			Detail:   t.NullTSNote + "；RANGE 分区键不允许 NULL 行落入普通分区",
			SQL:      fmt.Sprintf("SELECT count(*) FROM %s WHERE %s IS NULL;", t.Table, t.TSColumn),
			Blocking: true,
		},
		{
			ID:       t.Table + "-ROLE-GRANT",
			Category: "角色授权",
			Detail: fmt.Sprintf("核对 %s 在现役表与影子父表/全部子分区上的 SELECT, INSERT, UPDATE, DELETE 与序列 USAGE；%s 不得获得 CREATE 权限（见 db/role_grants.sql）；ALTER DEFAULT PRIVILEGES 必须覆盖未来新建分区",
				partitionAppRole, partitionAppRole),
			SQL: fmt.Sprintf("SELECT grantee, string_agg(privilege_type, ',' ORDER BY privilege_type) FROM information_schema.role_table_grants WHERE table_schema = current_schema() AND table_name IN ('%s', '%s') GROUP BY grantee;",
				t.Table, shadow),
			Blocking: true,
		},
		{
			ID:       t.Table + "-SHADOW",
			Category: "影子表",
			Detail:   "只创建影子父表 PARTITION BY RANGE (" + t.TSColumn + ")，不改动现役 " + t.Table + "；PK 改为含分区键的组合主键；不建 DEFAULT 分区以免隐藏越界行破坏剪枝",
			SQL: prefix + "\nCREATE TABLE " + shadow + " (LIKE " + t.Table + " INCLUDING DEFAULTS INCLUDING STORAGE);\n" +
				fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;\n", shadow, t.TSColumn) +
				fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT %s_pk PRIMARY KEY (id, %s);\n", shadow, shadow, t.TSColumn) +
				fmt.Sprintf("ALTER TABLE %s PARTITION BY RANGE (%s);", shadow, t.TSColumn),
			Blocking: true,
		},
		{
			ID:       t.Table + "-INDEX-ONLY",
			Category: "索引",
			Detail:   "先在影子父表用 CREATE INDEX ON ONLY 建父级索引（此时标记为 invalid），再逐分区 CONCURRENTLY 建同名索引；ATTACH 时 PostgreSQL 自动挂载并置为 valid，避免全表长锁扫描",
			SQL: fmt.Sprintf("CREATE INDEX ON ONLY %s (%s); -- 按现役索引逐条重复：%s",
				shadow, t.TSColumn, strings.Join(t.IndexNames, ", ")),
			Blocking: true,
		},
	}

	for _, m := range months {
		pred := PartitionPrunePredicate(t.TSColumn, m)
		part := partitionName(t.Table, m)
		checks = append(checks, PartitionCheck{
			ID:       t.Table + "-PART-" + m.Label,
			Category: "逐分区 CONCURRENTLY",
			Detail:   "独立空分区上并发建索引（须在事务块外执行，避免阻塞写入）",
			SQL:      fmt.Sprintf("CREATE TABLE %s (LIKE %s INCLUDING DEFAULTS INCLUDING STORAGE);\nCREATE INDEX CONCURRENTLY ON %s (%s);", part, shadow, part, t.TSColumn),
			Blocking: true,
		})
		checks = append(checks, PartitionCheck{
			ID:       t.Table + "-ATTACH-" + m.Label,
			Category: "ATTACH PARTITION",
			Detail:   "校验分区边界无重叠/空洞后挂载；月份 " + m.Label + " 覆盖 " + pred,
			SQL: fmt.Sprintf("ALTER TABLE %s ATTACH PARTITION %s FOR VALUES FROM ('%s') TO ('%s');",
				shadow, part, m.Start.UTC().Format(time.RFC3339), m.End.UTC().Format(time.RFC3339)),
			Blocking: true,
		})
	}

	checks = append(checks,
		PartitionCheck{
			ID:       t.Table + "-PARITY",
			Category: "校验",
			Detail:   "切换前核对行数/约束/索引 parity，并用 EXPLAIN 验证时间窗查询命中 Partition Scan 剪枝；现役表保持在线不动",
			SQL: fmt.Sprintf("SELECT (SELECT count(*) FROM %s) AS live_rows, (SELECT count(*) FROM %s) AS shadow_rows;\nEXPLAIN (COSTS OFF) SELECT * FROM %s WHERE %s;",
				t.Table, shadow, shadow, PartitionPruneQueryPredicate(t.TSColumn)),
			Blocking: true,
		},
		PartitionCheck{
			ID:       t.Table + "-ROLLBACK",
			Category: "回滚",
			Detail:   "影子表阶段逐分区 ALTER TABLE ... DETACH PARTITION CONCURRENTLY（PG 14+，事务块外）；随后仅可清理影子对象，现役 " + t.Table + " 与审计链零改动",
			SQL:      fmt.Sprintf("ALTER TABLE %s DETACH PARTITION %s_%s CONCURRENTLY; -- 对每个已挂载分区执行，不触碰现役表", shadow, shadow, "<YYYY_MM>"),
			Blocking: true,
		},
	)
	return checks
}

func nonEmptyOrDefault(items []string, fallback string) []string {
	if len(items) == 0 {
		return []string{fallback}
	}
	return items
}

// PartitionRollbackSteps 返回与影子表流程配套的回滚说明清单（纯文本，不执行）。
func PartitionRollbackSteps() []string {
	return []string{
		"1) 影子表阶段：对每个已 ATTACH 的分区执行 ALTER TABLE <table>_part_shadow DETACH PARTITION <table>_part_shadow_<YYYY_MM> CONCURRENTLY（PG 14+ 且必须在事务块外；低版本退化为短锁 DETACH PARTITION）。",
		"2) DETACH 后逐项比对行数与约束，确认无误再仅清理 *_part_shadow* 影子对象；现役 llm_usage / llm_records / activity 零改动。",
		"3) 本规划与脚本永不自动切换现役表；如未来经人工批准切换，回滚必须依赖切换前 pg_dump 快照与旧表重命名记录人工执行。",
		"4) 任何情况下严禁对 audit_events / audit_anchors 执行分区、DETACH、DELETE、TRUNCATE 或重建；审计链与锚点只可冷备 + 外部锚点归档。",
	}
}

// PartitionDryRunPreview 生成离线 DryRun SQL 预览字符串（纯函数，不连库、不执行）。
// 只包含只读核对 SELECT 与影子表 DDL 预览；不含 DROP/DELETE/TRUNCATE，也不含任何审计表语句。
func PartitionDryRunPreview(now time.Time, months []PartitionMonth) string {
	var b strings.Builder
	b.WriteString("-- === 3C 非审计表按月 RANGE 分区 DryRun SQL 预览（只读规划，绝不自动执行）===\n")
	b.WriteString("-- 顺序：llm_usage -> llm_records -> activity；现役表与审计链表零触碰\n")
	b.WriteString("-- 说明：以下均为预览语句，不在 PartitionPlan 中执行；所有 DDL 目标仅限 <table>_part_shadow*\n\n")
	for _, t := range partitionTargets {
		shadow := shadowName(t.Table)
		fmt.Fprintf(&b, "-- ---------- %s (ts 列: %s) ----------\n", t.Table, t.TSColumn)
		fmt.Fprintf(&b, "SELECT count(*) AS rows, count(*) FILTER (WHERE %s IS NULL) AS null_ts, min(%s), max(%s) FROM %s;\n",
			t.TSColumn, t.TSColumn, t.TSColumn, t.Table)
		fmt.Fprintf(&b, "SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = '%s'::regclass AND contype IN ('p','f');\n", t.Table)
		fmt.Fprintf(&b, "CREATE TABLE %s (LIKE %s INCLUDING DEFAULTS INCLUDING STORAGE);\n", shadow, t.Table)
		fmt.Fprintf(&b, "ALTER TABLE %s ALTER COLUMN %s SET NOT NULL;\n", shadow, t.TSColumn)
		fmt.Fprintf(&b, "ALTER TABLE %s ADD CONSTRAINT %s_pk PRIMARY KEY (id, %s);\n", shadow, shadow, t.TSColumn)
		fmt.Fprintf(&b, "ALTER TABLE %s PARTITION BY RANGE (%s);\n", shadow, t.TSColumn)
		fmt.Fprintf(&b, "CREATE INDEX ON ONLY %s (%s); -- 另需按现役索引逐条建 ON ONLY\n", shadow, t.TSColumn)
		for _, m := range months {
			part := partitionName(t.Table, m)
			fmt.Fprintf(&b, "CREATE TABLE %s (LIKE %s INCLUDING DEFAULTS INCLUDING STORAGE);\n", part, shadow)
			fmt.Fprintf(&b, "CREATE INDEX CONCURRENTLY ON %s (%s);\n", part, t.TSColumn)
			fmt.Fprintf(&b, "ALTER TABLE %s ATTACH PARTITION %s FOR VALUES FROM ('%s') TO ('%s');\n",
				shadow, part, m.Start.UTC().Format(time.RFC3339), m.End.UTC().Format(time.RFC3339))
		}
		fmt.Fprintf(&b, "SELECT (SELECT count(*) FROM %s) AS live_rows, (SELECT count(*) FROM %s) AS shadow_rows;\n", t.Table, shadow)
		fmt.Fprintf(&b, "-- 回滚说明：ALTER TABLE %s DETACH PARTITION %s_<YYYY_MM> CONCURRENTLY;（事务块外）\n\n", shadow, shadow)
	}
	b.WriteString("-- 审计链保护：审计事件表与外部锚点表不参与分区，不生成任何 DDL 或删除语句。\n")
	return b.String()
}

// StaticPartitionPlan 在不连接任何数据库的情况下生成纯静态 dry-run 规划，
// 供运维脚本默认 DRY_RUN=1 离线打印操作清单。
func StaticPartitionPlan(now time.Time) *PartitionPlanData {
	ref := now.UTC()
	months := SuggestedPartitionMonths(nil, nil, ref, 2)
	plan := &PartitionPlanData{
		GeneratedAt:    ref,
		ReadOnly:       true,
		DryRun:         true,
		Tables:         make([]PartitionTableStat, 0, len(partitionTargets)),
		AuditProtected: staticAuditProtections(),
		DryRunSQL:      PartitionDryRunPreview(ref, months),
		RollbackSteps:  PartitionRollbackSteps(),
	}
	for _, t := range partitionTargets {
		stat := PartitionTableStat{
			Table:           t.Table,
			TSColumn:        t.TSColumn,
			SuggestedMonths: append([]PartitionMonth(nil), months...),
			Pruning:         PartitionPruningFor(t, months),
			Checks:          PartitionChecks(t, months),
		}
		syncMonthlyRows(&stat)
		plan.Tables = append(plan.Tables, stat)
	}
	return plan
}

func staticAuditProtections() []AuditProtection {
	return []AuditProtection{
		{Table: "audit_events", Reason: auditChainForbiddenReason},
		{Table: "audit_anchors", Reason: auditAnchorForbiddenReason},
	}
}

// PartitionPlan 输出三张非审计高增长表的按月 RANGE 分区只读规划。
// 纯只读：所有数据库语句均为 SELECT，绝不执行 DDL/DML、绝不重建现役表、绝不触碰审计链。
func PartitionPlan(ctx context.Context, d *DB) (*PartitionPlanData, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配，无法生成分区只读规划")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC()
	plan := &PartitionPlanData{
		GeneratedAt:    now,
		ReadOnly:       true,
		DryRun:         true,
		Tables:         make([]PartitionTableStat, 0, len(partitionTargets)),
		AuditProtected: make([]AuditProtection, 0, len(ForbiddenPartitionTables())),
		RollbackSteps:  PartitionRollbackSteps(),
	}
	for _, t := range partitionTargets {
		plan.Tables = append(plan.Tables, inventoryPartitionTable(ctx, d, t, now))
	}
	for _, forbidden := range ForbiddenPartitionTables() {
		prot := AuditProtection{Table: forbidden}
		switch forbidden {
		case "audit_events":
			prot.Reason = auditChainForbiddenReason
		case "audit_anchors":
			prot.Reason = auditAnchorForbiddenReason
		}
		var rows int64
		if err := d.QueryRowContext(ctx, `SELECT count(*) FROM `+forbidden).Scan(&rows); err == nil {
			prot.Rows, prot.Counted = rows, true
		}
		plan.AuditProtected = append(plan.AuditProtected, prot)
	}
	plan.DryRunSQL = PartitionDryRunPreview(now, suggestedMonthsFromStats(plan.Tables, now))
	return plan, nil
}

// suggestedMonthsFromStats 合并三张表的 ts 边界，给出统一的示例月份集（用于 SQL 预览）。
func suggestedMonthsFromStats(stats []PartitionTableStat, now time.Time) []PartitionMonth {
	var oldest, newest *time.Time
	mergeTS := func(ts *time.Time) {
		if ts == nil {
			return
		}
		if oldest == nil || ts.Before(*oldest) {
			cp := *ts
			oldest = &cp
		}
		if newest == nil || ts.After(*newest) {
			cp := *ts
			newest = &cp
		}
	}
	for _, s := range stats {
		mergeTS(s.OldestTS)
		mergeTS(s.NewestTS)
	}
	return SuggestedPartitionMonths(oldest, newest, now, 2)
}

// inventoryPartitionTable 对单张非审计表做纯只读盘点，并推导建议月份/剪枝/校验清单。
func inventoryPartitionTable(ctx context.Context, d *DB, t PartitionTarget, now time.Time) PartitionTableStat {
	stat := PartitionTableStat{
		Table:      t.Table,
		TSColumn:   t.TSColumn,
		RoleGrants: make(map[string][]string),
	}
	if !allowedTSColumn(t.TSColumn) {
		stat.Error = "非法时间列（不在白名单中）"
		return stat
	}
	// 静态标识符全部来自本文件常量，不接受调用方输入。
	query := fmt.Sprintf(`SELECT count(*), count(*) FILTER (WHERE %s IS NULL), min(%s), max(%s) FROM %s`,
		t.TSColumn, t.TSColumn, t.TSColumn, t.Table)
	var oldest, newest sql.NullTime
	if err := d.QueryRowContext(ctx, query).Scan(&stat.Rows, &stat.NullTS, &oldest, &newest); err != nil {
		stat.Error = err.Error()
		return stat
	}
	if oldest.Valid {
		v := oldest.Time.UTC()
		stat.OldestTS = &v
	}
	if newest.Valid {
		v := newest.Time.UTC()
		stat.NewestTS = &v
	}
	stat.SuggestedMonths = SuggestedPartitionMonths(stat.OldestTS, stat.NewestTS, now, maxSuggestedMonths)
	stat.Pruning = PartitionPruningFor(t, stat.SuggestedMonths)
	stat.Checks = PartitionChecks(t, stat.SuggestedMonths)

	monthlyQuery := fmt.Sprintf(`SELECT to_char(date_trunc('month', %s AT TIME ZONE 'UTC'), 'YYYY-MM') AS ym, count(*)
FROM %s GROUP BY 1 ORDER BY 1 LIMIT %d`, t.TSColumn, t.Table, maxMonthlyGroupBuckets)
	rows, err := d.QueryContext(ctx, monthlyQuery)
	if err != nil {
		stat.Error = joinPartitionStatError(stat.Error, err.Error())
	} else {
		for rows.Next() {
			var mc MonthlyPartitionCount
			if err := rows.Scan(&mc.Month, &mc.Rows); err != nil {
				stat.Error = joinPartitionStatError(stat.Error, err.Error())
				break
			}
			stat.MonthlyRows = append(stat.MonthlyRows, mc)
		}
		if err := rows.Err(); err != nil {
			stat.Error = joinPartitionStatError(stat.Error, err.Error())
		}
		_ = rows.Close()
	}
	syncMonthlyRows(&stat)

	if err := d.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_partitioned_table WHERE partrelid = $1::regclass)`, t.Table,
	).Scan(&stat.AlreadyPartitioned); err != nil {
		stat.Error = joinPartitionStatError(stat.Error, err.Error())
	}

	if err := scanPartitionConstraints(ctx, d, t.Table, &stat); err != nil {
		stat.Error = joinPartitionStatError(stat.Error, err.Error())
	}
	if err := scanPartitionRoleGrants(ctx, d, t.Table, stat.RoleGrants); err != nil {
		stat.Error = joinPartitionStatError(stat.Error, err.Error())
	}
	return stat
}

func scanPartitionConstraints(ctx context.Context, d *DB, table string, stat *PartitionTableStat) error {
	rows, err := d.QueryContext(ctx,
		`SELECT c.contype, c.conname, pg_get_constraintdef(c.oid)
FROM pg_constraint c WHERE c.conrelid = $1::regclass AND c.contype IN ('p','f')
ORDER BY c.contype, c.conname`, table)
	if err != nil {
		return err
	}
	for rows.Next() {
		var kind string
		var name, def string
		if err := rows.Scan(&kind, &name, &def); err != nil {
			_ = rows.Close()
			return err
		}
		if kind == "p" {
			stat.PKDef = def
		} else {
			stat.OutgoingFKDefs = append(stat.OutgoingFKDefs, name+": "+def)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	inRows, err := d.QueryContext(ctx,
		`SELECT c.conname, c.conrelid::regclass::text
FROM pg_constraint c WHERE c.confrelid = $1::regclass AND c.contype = 'f'
ORDER BY c.conname`, table)
	if err != nil {
		return err
	}
	defer inRows.Close()
	for inRows.Next() {
		var name, refTable string
		if err := inRows.Scan(&name, &refTable); err != nil {
			return err
		}
		stat.IncomingFKDefs = append(stat.IncomingFKDefs, refTable+" -> "+name)
	}
	return inRows.Err()
}

func scanPartitionRoleGrants(ctx context.Context, d *DB, table string, out map[string][]string) error {
	rows, err := d.QueryContext(ctx,
		`SELECT COALESCE(grantee::text, ''), privilege_type
FROM information_schema.role_table_grants
WHERE table_schema = current_schema() AND table_name = $1
ORDER BY grantee, privilege_type`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var grantee, priv string
		if err := rows.Scan(&grantee, &priv); err != nil {
			return err
		}
		out[grantee] = append(out[grantee], priv)
	}
	return rows.Err()
}

// syncMonthlyRows 将只读逐月行数回填到建议分区月份，便于评估分区粒度。
func syncMonthlyRows(stat *PartitionTableStat) {
	byMonth := make(map[string]int64, len(stat.MonthlyRows))
	for _, mc := range stat.MonthlyRows {
		byMonth[mc.Month] = mc.Rows
	}
	for i := range stat.SuggestedMonths {
		m := &stat.SuggestedMonths[i]
		if rows, ok := byMonth[m.Start.UTC().Format("2006-01")]; ok {
			m.EstRows, m.HasRows = rows, true
		}
	}
}

func joinPartitionStatError(prev, next string) string {
	if prev == "" {
		return next
	}
	return prev + "; " + next
}

// ValidateDerivedPartitionDSN 只解析 DSN 文本、不建立任何连接，
// 拒绝空 DSN 与非派生测试库（含现役/开发库），返回解析出的库名供运维审计打印。
func ValidateDerivedPartitionDSN(dsn string) (string, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return "", errors.New("ARTEX_PG_DSN 为空：拒绝执行任何影子表迁移")
	}
	cfg, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return "", errors.New("ARTEX_PG_DSN 无法解析为合法 DSN（错误详情已隐去以防泄露凭据）")
	}
	if !strings.HasPrefix(cfg.Database, DerivedPartitionDBPrefix) {
		return "", fmt.Errorf("拒绝迁移：目标库 %q 不是派生测试库（库名必须以 %q 开头）；禁止连接现役库或配置文件中的开发库",
			cfg.Database, DerivedPartitionDBPrefix)
	}
	return cfg.Database, nil
}

// ValidatePartitionPlan 对规划做纯静态自检：只读/默认 dry-run、目标表顺序、
// 审计表排除、主键/外键/角色授权/影子表/ON ONLY/CONCURRENTLY/ATTACH/回滚清单完整性。
func ValidatePartitionPlan(p *PartitionPlanData) error {
	if p == nil {
		return errors.New("分区规划为空")
	}
	if !p.ReadOnly || !p.DryRun {
		return errors.New("规划必须标记 ReadOnly=true 且 DryRun=true")
	}
	if len(p.Tables) != len(partitionTargets) {
		return fmt.Errorf("目标表数量应为 %d，实际 %d", len(partitionTargets), len(p.Tables))
	}
	forbidden := ForbiddenPartitionTables()
	for _, name := range forbidden {
		if strings.Contains(p.DryRunSQL, name) {
			return fmt.Errorf("DryRun SQL 不得包含审计表 %s", name)
		}
		found := false
		for _, a := range p.AuditProtected {
			if a.Table == name {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("审计保护清单缺少 %s", name)
		}
	}
	forbiddenCats := []string{"主键", "外键", "非空", "角色授权", "影子表", "索引", "逐分区 CONCURRENTLY", "ATTACH PARTITION", "校验", "回滚"}
	for i, t := range partitionTargets {
		stat := p.Tables[i]
		if stat.Table != t.Table || stat.TSColumn != t.TSColumn {
			return fmt.Errorf("目标表顺序或时间列不匹配：%s/%s", stat.Table, stat.TSColumn)
		}
		if len(stat.SuggestedMonths) == 0 || len(stat.Pruning) == 0 {
			return fmt.Errorf("%s 缺少建议月份或剪枝条件", t.Table)
		}
		if len(stat.SuggestedMonths) > 0 {
			m := stat.SuggestedMonths[0]
			bounds := fmt.Sprintf("FOR VALUES FROM ('%s') TO ('%s')",
				m.Start.UTC().Format(time.RFC3339), m.End.UTC().Format(time.RFC3339))
			if !strings.Contains(p.DryRunSQL, bounds) {
				return fmt.Errorf("%s 的首月分区边界 %q 未出现在 DryRun 预览中", t.Table, bounds)
			}
		}
		pattern := PartitionPruneQueryPredicate(t.TSColumn)
		hasPattern := false
		for _, pr := range stat.Pruning {
			if pr.QueryPattern == pattern {
				hasPattern = true
			}
		}
		if !hasPattern {
			return fmt.Errorf("%s 的剪枝条件缺少参数化模板 %q", t.Table, pattern)
		}
		cats := make(map[string]bool)
		for _, c := range stat.Checks {
			cats[c.Category] = true
			if strings.Contains(strings.ToUpper(c.SQL), "DELETE FROM") ||
				strings.Contains(strings.ToUpper(c.SQL), "TRUNCATE ") ||
				strings.Contains(strings.ToUpper(c.SQL), "DROP TABLE") {
				return fmt.Errorf("%s 校验项 %s 含破坏性语句", t.Table, c.ID)
			}
			for _, name := range forbidden {
				if strings.Contains(c.SQL, name) && c.Category != "回滚" {
					return fmt.Errorf("%s 校验项 %s 的 SQL 不应引用审计表 %s", t.Table, c.ID, name)
				}
			}
		}
		for _, cat := range forbiddenCats {
			if !cats[cat] {
				return fmt.Errorf("%s 校验清单缺少类别 %q", t.Table, cat)
			}
		}
	}
	rollback := strings.Join(p.RollbackSteps, "\n")
	if !strings.Contains(rollback, "DETACH PARTITION") || !strings.Contains(rollback, "CONCURRENTLY") {
		return errors.New("回滚说明缺少 DETACH PARTITION CONCURRENTLY")
	}
	return nil
}

// String 输出人可读的只读分区规划报告。
func (p *PartitionPlanData) String() string {
	if p == nil {
		return "分区规划：无数据"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== 3C 非审计表按月 RANGE 分区只读规划（dry-run，生成于 %s，只读=%v，执行=%v）===\n",
		p.GeneratedAt.Format(time.RFC3339), p.ReadOnly, !p.DryRun)
	b.WriteString("严禁自动重建/改写现役表；以下清单与 SQL 仅供人工复核，审计链零触碰。\n\n")
	for _, s := range p.Tables {
		fmt.Fprintf(&b, "[表] %s  时间列=%s  行数=%d  NULL=%d  min=%s  max=%s  已分区=%v\n",
			s.Table, s.TSColumn, s.Rows, s.NullTS, formatPartitionTS(s.OldestTS), formatPartitionTS(s.NewestTS), s.AlreadyPartitioned)
		if s.Error != "" {
			fmt.Fprintf(&b, "  盘点错误：%s\n", s.Error)
		}
		if s.PKDef != "" {
			fmt.Fprintf(&b, "  现役主键：%s\n", s.PKDef)
		}
		if len(s.OutgoingFKDefs) > 0 {
			fmt.Fprintf(&b, "  现役出向外键：%s\n", strings.Join(s.OutgoingFKDefs, "; "))
		}
		if len(s.IncomingFKDefs) > 0 {
			fmt.Fprintf(&b, "  现役入向外键：%s\n", strings.Join(s.IncomingFKDefs, "; "))
		}
		roleKeys := make([]string, 0, len(s.RoleGrants))
		for k := range s.RoleGrants {
			roleKeys = append(roleKeys, k)
		}
		sort.Strings(roleKeys)
		for _, k := range roleKeys {
			fmt.Fprintf(&b, "  角色授权 %s：%s\n", k, strings.Join(s.RoleGrants[k], ","))
		}
		fmt.Fprintf(&b, "  建议分区月份（UTC 左闭右开）：\n")
		for _, m := range s.SuggestedMonths {
			rowsText := ""
			if m.HasRows {
				rowsText = fmt.Sprintf("  est_rows=%d", m.EstRows)
			}
			fmt.Fprintf(&b, "    %s  [%s, %s)%s\n",
				m.Label, m.Start.Format(time.RFC3339), m.End.Format(time.RFC3339), rowsText)
		}
		fmt.Fprintf(&b, "  剪枝条件：\n")
		for _, pr := range s.Pruning {
			fmt.Fprintf(&b, "    %s  (%s)\n", pr.Predicate, pr.Note)
		}
		fmt.Fprintf(&b, "  校验清单（按序执行，Blocking=true 项未通过禁止切换）：\n")
		for _, c := range s.Checks {
			fmt.Fprintf(&b, "    - [%s/%s] %s\n", c.Category, c.ID, c.Detail)
			if c.SQL != "" {
				for _, line := range strings.Split(c.SQL, "\n") {
					fmt.Fprintf(&b, "        %s\n", line)
				}
			}
		}
		b.WriteByte('\n')
	}
	b.WriteString("审计链禁止清单（严禁任何分区/DETACH/DELETE/TRUNCATE/重建）：\n")
	for _, a := range p.AuditProtected {
		cnt := "未盘点"
		if a.Counted {
			cnt = fmt.Sprintf("只读行数=%d", a.Rows)
		}
		fmt.Fprintf(&b, "  %s (%s)：%s\n", a.Table, cnt, a.Reason)
	}
	b.WriteString("\n回滚清单：\n")
	for _, step := range p.RollbackSteps {
		fmt.Fprintf(&b, "  %s\n", step)
	}
	b.WriteString("\nDryRun SQL 预览（仅预览，不执行；只含只读核对与影子表 DDL）：\n")
	b.WriteString(p.DryRunSQL)
	return b.String()
}

func formatPartitionTS(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format(time.RFC3339)
}

// WritePartitionPlan 生成只读分区规划并写入 w。
func WritePartitionPlan(ctx context.Context, d *DB, w io.Writer) error {
	plan, err := PartitionPlan(ctx, d)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, plan.String())
	return err
}
