// 3A 留存只读盘点：统计高增长表的行数、时间边界与引用情况，给出默认留存策略的
// dry-run 视图；不删、不改、不建表、不执行任何 GC，审计哈希链显式标注不可删。
package evidence

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// RetentionPolicy 是一张高增长表的默认留存策略（仅用于 dry-run 估算，不执行删除）。
type RetentionPolicy struct {
	MaxAgeDays int    // 0 表示不按时间清理
	TSColumn   string // 判龄时间列
	Scope      string // 人类可读的适用行范围
	ScopeSQL   string // 仅来自本文件常量，追加到 dry-run 计数谓词
	Rationale  string
}

// RetentionTableStat 是一张高增长表的只读盘点结果。
type RetentionTableStat struct {
	Table              string
	TSColumn           string
	Rows               int64
	NullTS             int64
	OldestTS           *time.Time
	NewestTS           *time.Time
	Referenced         int64 // 被其它表行引用的快照数（有入向引用时）
	Unreferenced       int64 // 无入向引用的快照数
	MarkedUnreferenced int64 // 已打 unreferenced_at 标记的快照数
	ParentLinked       *int64
	OrphanParent       *int64
	RefNote            string
	Policy             RetentionPolicy
	ExpiredRows        int64 // dry-run 估算：超过默认保留期且命中 Scope 的行数
	Error              string
}

// ImmutableTableStat 是哈希链 / 外部锚点的只读盘点结果。
type ImmutableTableStat struct {
	Table    string
	Rows     int64
	OldestTS *time.Time
	Note     string
	MaxSeq   *int64
	Error    string
}

// RetentionDryRunAction 是默认留存策略的一条 dry-run 预估，绝不执行。
type RetentionDryRunAction struct {
	Table           string
	Policy          RetentionPolicy
	Cutoff          time.Time
	WouldDeleteRows int64
	SQLPreview      string
}

// AnchorGapStat 描述审计链尾与外部锚点的水位差（只读诊断）。
type AnchorGapStat struct {
	ChainMaxSeq  int64
	AnchorMaxSeq int64
	BehindBy     int64
	Advice       string
	Error        string
}

// RetentionReportData 是 RetentionReport 的结构化输出。
type RetentionReportData struct {
	GeneratedAt time.Time
	Tables      []RetentionTableStat
	Immutable   []ImmutableTableStat
	DryRun      []RetentionDryRunAction
	AnchorGap   *AnchorGapStat
	ReadOnly    bool
}

var immutableChainNote = "哈希链不可删、仅冷备+外部锚点归档（digest 逐条链接 prev_digest，删改即断链）"
var immutableAnchorNote = "外部锚点不可删、仅冷备+外部锚点归档（第二介质留痕，用于识破链尾重写）"

// DefaultRetentionPolicies 返回默认留存策略的副本（纯 dry-run 口径）。
func DefaultRetentionPolicies() map[string]RetentionPolicy {
	out := make(map[string]RetentionPolicy, len(defaultRetentionPolicies))
	for k, v := range defaultRetentionPolicies {
		out[k] = v
	}
	return out
}

var defaultRetentionPolicies = map[string]RetentionPolicy{
	"server_logs": {
		MaxAgeDays: 30, TSColumn: "created_at", Scope: "全表",
		Rationale: "后端日志纯追加、无入向引用；30 天后仅冷备归档",
	},
	"activity": {
		MaxAgeDays: 180, TSColumn: "created_at", Scope: "全表",
		Rationale: "任务取证与交叉验证依据，保守保留 180 天；explorations 删除时由外键级联",
	},
	"llm_usage": {
		MaxAgeDays: 365, TSColumn: "ts", Scope: "全表",
		Rationale: "token 计量台账（无正文），按年留存供成本对账",
	},
	"llm_records": {
		MaxAgeDays: 14, TSColumn: "ts", Scope: "全表",
		Rationale: "全量请求/响应原文调试记录，高增长且含敏感内容，默认 14 天",
	},
	"traffic_evidence_snapshots": {
		MaxAgeDays: 0, TSColumn: "created_at", Scope: "不按时间清理",
		Rationale: "由 evidence.Store.Collect 按 finding_traffic_bindings 引用 + 24h 宽限回收；本报告不执行 GC",
	},
	"context_snapshots": {
		MaxAgeDays: 90, TSColumn: "created_at", Scope: "仅 kind='auto'",
		ScopeSQL:  " AND kind='auto'",
		Rationale: "自动检查点保留 90 天；manual/pre_compact/pre_promote 永不自动删",
	},
}

var inventoryOrder = []string{
	"server_logs", "activity", "llm_usage", "llm_records",
	"traffic_evidence_snapshots", "context_snapshots",
}

// RetentionReport 输出高增长表的只读盘点与默认留存策略 dry-run 视图。
// 纯只读：所有语句均为 SELECT，不删行、不改行、不建表、不触发 GC。
func RetentionReport(ctx context.Context, d *db.DB) (*RetentionReportData, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配，无法生成留存盘点")
	}
	out := &RetentionReportData{
		GeneratedAt: time.Now().UTC(),
		Tables:      make([]RetentionTableStat, 0, len(inventoryOrder)),
		Immutable:   make([]ImmutableTableStat, 0, 2),
		DryRun:      []RetentionDryRunAction{},
		ReadOnly:    true,
	}
	for _, table := range inventoryOrder {
		stat := inventoryTable(ctx, d, table)
		out.Tables = append(out.Tables, stat)
		if stat.Policy.MaxAgeDays > 0 && stat.Error == "" {
			cutoff := out.GeneratedAt.Add(-time.Duration(stat.Policy.MaxAgeDays) * 24 * time.Hour)
			sqlPreview := fmt.Sprintf("SELECT count(*) FROM %s WHERE %s < now() - interval '%d days'%s"+
				"  -- dry-run only，本报告不执行任何删除",
				table, stat.Policy.TSColumn, stat.Policy.MaxAgeDays, stat.Policy.ScopeSQL)
			out.DryRun = append(out.DryRun, RetentionDryRunAction{
				Table: table, Policy: stat.Policy, Cutoff: cutoff,
				WouldDeleteRows: stat.ExpiredRows, SQLPreview: sqlPreview,
			})
		}
	}
	out.Immutable = append(out.Immutable, inventoryImmutable(ctx, d, "audit_events", "created_at", "seq", immutableChainNote))
	out.Immutable = append(out.Immutable, inventoryImmutable(ctx, d, "audit_anchors", "anchored_at", "seq", immutableAnchorNote))
	out.AnchorGap = inventoryAnchorGap(ctx, d)
	return out, nil
}

func inventoryTable(ctx context.Context, d *db.DB, table string) RetentionTableStat {
	policy := defaultRetentionPolicies[table]
	stat := RetentionTableStat{Table: table, TSColumn: policy.TSColumn, Policy: policy}
	var oldest, newest sql.NullTime
	query := fmt.Sprintf(`SELECT count(*), count(*) FILTER (WHERE %s IS NULL), min(%s), max(%s) FROM %s`,
		policy.TSColumn, policy.TSColumn, policy.TSColumn, table)
	if err := d.QueryRowContext(ctx, query).Scan(&stat.Rows, &stat.NullTS, &oldest, &newest); err != nil {
		stat.Error = err.Error()
		return stat
	}
	if oldest.Valid {
		t := oldest.Time.UTC()
		stat.OldestTS = &t
	}
	if newest.Valid {
		t := newest.Time.UTC()
		stat.NewestTS = &t
	}

	switch table {
	case "server_logs":
		stat.RefNote = "无入向引用、无外键依赖；纯追加日志，按 created_at 归档"
	case "activity":
		stat.RefNote = "无入向引用；exploration_id 外键指向 explorations(id) ON DELETE CASCADE"
		linked, orphan, err := parentLinkCounts(ctx, d,
			`SELECT count(*) FILTER (WHERE e.id IS NOT NULL), count(*) FILTER (WHERE e.id IS NULL)
FROM activity a LEFT JOIN explorations e ON e.id=a.exploration_id`)
		if err != nil {
			stat.Error = joinStatError(stat.Error, err.Error())
		} else {
			stat.ParentLinked, stat.OrphanParent = &linked, &orphan
		}
	case "llm_usage":
		stat.RefNote = "无入向引用、无外键依赖；轻量 token 计量台账（不含正文）"
	case "llm_records":
		stat.RefNote = "无入向引用、无外键依赖；含请求/响应原文，最高增长源之一"
	case "traffic_evidence_snapshots":
		stat.RefNote = "入向引用 = finding_traffic_bindings.snapshot_id；blob 引用见 db.ListTrafficSnapshotBlobRefs"
		query := `SELECT
  count(*) FILTER (WHERE EXISTS (SELECT 1 FROM finding_traffic_bindings b WHERE b.snapshot_id=s.id)),
  count(*) FILTER (WHERE NOT EXISTS (SELECT 1 FROM finding_traffic_bindings b WHERE b.snapshot_id=s.id)),
  count(*) FILTER (WHERE s.unreferenced_at IS NOT NULL)
FROM traffic_evidence_snapshots s`
		if err := d.QueryRowContext(ctx, query).Scan(&stat.Referenced, &stat.Unreferenced, &stat.MarkedUnreferenced); err != nil {
			stat.Error = joinStatError(stat.Error, err.Error())
		}
	case "context_snapshots":
		stat.RefNote = "无入向引用；session_id 对应 conversations.id（text），manual/pre_compact/pre_promote 永不自动删"
		linked, orphan, err := parentLinkCounts(ctx, d,
			`SELECT count(*) FILTER (WHERE c.id IS NOT NULL), count(*) FILTER (WHERE c.id IS NULL)
FROM context_snapshots cs LEFT JOIN conversations c ON c.id::text=cs.session_id`)
		if err != nil {
			stat.Error = joinStatError(stat.Error, err.Error())
		} else {
			stat.ParentLinked, stat.OrphanParent = &linked, &orphan
		}
	}

	if policy.MaxAgeDays > 0 && stat.Error == "" {
		expiredQuery := fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s < now() - ($1 * interval '1 day')%s`,
			table, policy.TSColumn, policy.ScopeSQL)
		if err := d.QueryRowContext(ctx, expiredQuery, policy.MaxAgeDays).Scan(&stat.ExpiredRows); err != nil {
			stat.Error = joinStatError(stat.Error, err.Error())
		}
	}
	return stat
}

func parentLinkCounts(ctx context.Context, d *db.DB, query string) (int64, int64, error) {
	var linked, orphan int64
	err := d.QueryRowContext(ctx, query).Scan(&linked, &orphan)
	return linked, orphan, err
}

func inventoryImmutable(ctx context.Context, d *db.DB, table, tsColumn, seqColumn, note string) ImmutableTableStat {
	stat := ImmutableTableStat{Table: table, Note: note}
	var oldest sql.NullTime
	var maxSeq sql.NullInt64
	query := fmt.Sprintf(`SELECT count(*), min(%s), max(%s) FROM %s`, tsColumn, seqColumn, table)
	if err := d.QueryRowContext(ctx, query).Scan(&stat.Rows, &oldest, &maxSeq); err != nil {
		stat.Error = err.Error()
		return stat
	}
	if oldest.Valid {
		t := oldest.Time.UTC()
		stat.OldestTS = &t
	}
	if maxSeq.Valid {
		v := maxSeq.Int64
		stat.MaxSeq = &v
	}
	return stat
}

func inventoryAnchorGap(ctx context.Context, d *db.DB) *AnchorGapStat {
	out := &AnchorGapStat{}
	var chainSeq, anchorSeq sql.NullInt64
	if err := d.QueryRowContext(ctx, `SELECT max(seq) FROM audit_events`).Scan(&chainSeq); err != nil {
		out.Error = err.Error()
		return out
	}
	if err := d.QueryRowContext(ctx, `SELECT max(seq) FROM audit_anchors`).Scan(&anchorSeq); err != nil {
		out.Error = err.Error()
		return out
	}
	if chainSeq.Valid {
		out.ChainMaxSeq = chainSeq.Int64
	}
	if anchorSeq.Valid {
		out.AnchorMaxSeq = anchorSeq.Int64
	}
	if out.ChainMaxSeq > out.AnchorMaxSeq {
		out.BehindBy = out.ChainMaxSeq - out.AnchorMaxSeq
		out.Advice = fmt.Sprintf("外部锚点落后链尾 %d 条：请按运维流程执行 scripts/audit-anchor.sh 同步到第二介质（本报告不执行）", out.BehindBy)
	} else {
		out.Advice = "外部锚点已覆盖当前链尾"
	}
	return out
}

func joinStatError(prev, next string) string {
	if prev == "" {
		return next
	}
	return prev + "; " + next
}

// String 输出人可读的只读盘点报告。
func (r *RetentionReportData) String() string {
	if r == nil {
		return "留存盘点：无数据"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "=== 留存只读盘点（dry-run，生成于 %s，只读=%v）===\n", r.GeneratedAt.Format(time.RFC3339), r.ReadOnly)
	b.WriteString("高增长表：\n")
	for _, s := range r.Tables {
		fmt.Fprintf(&b, "  %-28s rows=%-12d oldest=%s newest=%s\n",
			s.Table, s.Rows, formatTS(s.OldestTS), formatTS(s.NewestTS))
		fmt.Fprintf(&b, "    引用：%s", s.RefNote)
		if s.ParentLinked != nil && s.OrphanParent != nil {
			fmt.Fprintf(&b, "（存活父行=%d，孤儿=%d）", *s.ParentLinked, *s.OrphanParent)
		}
		if s.Table == "traffic_evidence_snapshots" {
			fmt.Fprintf(&b, "（被绑定引用=%d，未引用=%d，已标记=%d）",
				s.Referenced, s.Unreferenced, s.MarkedUnreferenced)
		}
		b.WriteByte('\n')
		fmt.Fprintf(&b, "    默认策略：%d 天 / 判龄列 %s / 范围 %s（%s）\n",
			s.Policy.MaxAgeDays, s.Policy.TSColumn, s.Policy.Scope, s.Policy.Rationale)
		if s.Error != "" {
			fmt.Fprintf(&b, "    盘点错误：%s\n", s.Error)
		}
	}
	b.WriteString("默认留存策略 dry-run 视图（仅估算，绝无 DELETE/UPDATE/DDL）：\n")
	if len(r.DryRun) == 0 {
		b.WriteString("  （无按时间清理项）\n")
	}
	for _, a := range r.DryRun {
		fmt.Fprintf(&b, "  %-28s cutoff=%s  预计超期=%d 行\n",
			a.Table, a.Cutoff.Format(time.RFC3339), a.WouldDeleteRows)
		fmt.Fprintf(&b, "    %s\n", a.SQLPreview)
	}
	b.WriteString("不可删表（仅冷备 + 外部锚点归档）：\n")
	for _, s := range r.Immutable {
		seqText := ""
		if s.MaxSeq != nil {
			seqText = fmt.Sprintf(" max_seq=%d", *s.MaxSeq)
		}
		fmt.Fprintf(&b, "  %-28s rows=%-12d oldest=%s%s\n", s.Table, s.Rows, formatTS(s.OldestTS), seqText)
		fmt.Fprintf(&b, "    %s\n", s.Note)
		if s.Error != "" {
			fmt.Fprintf(&b, "    盘点错误：%s\n", s.Error)
		}
	}
	if r.AnchorGap != nil {
		if r.AnchorGap.Error != "" {
			fmt.Fprintf(&b, "锚点水位：盘点失败 %s\n", r.AnchorGap.Error)
		} else {
			fmt.Fprintf(&b, "锚点水位：chain_max_seq=%d anchor_max_seq=%d — %s\n",
				r.AnchorGap.ChainMaxSeq, r.AnchorGap.AnchorMaxSeq, r.AnchorGap.Advice)
		}
	}
	return b.String()
}

// WriteRetentionReport 将只读盘点写入 w（便于运维命令直接输出）。
func WriteRetentionReport(ctx context.Context, d *db.DB, w io.Writer) error {
	report, err := RetentionReport(ctx, d)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, report.String())
	return err
}

func formatTS(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Format(time.RFC3339)
}

// sortedPolicyTables 返回默认策略覆盖的表名有序列表（供自检/调用方使用）。
func sortedPolicyTables() []string {
	out := make([]string, 0, len(defaultRetentionPolicies))
	for name := range defaultRetentionPolicies {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
