package db

// I-06（0.15.216）Veto 确定性评估器 —— veto_runs 访问层。
//
// 职责只有一件事：如实落账。每次经 server/veto_client.go 的 Veto 评估（成对
// compare / pass^k）写一行（passed / evaluators / recomputed /
// recompute_verified），并按 suite_id 提供两个判定读面：
//   - LatestVetoRun：发布门读「该套件最近一次评估」；
//   - VetoVerifiedForScope：知识晋级门（Amber curator 的 Veto 输入位）读
//     「promo:<scope> 套件的最近一次评估是否 passed 且 recompute_verified」。
//
// fail-closed 不在本层：查不到行 = 调用方按「未验证」处理（server 侧职责），
// 本层只是不虚构记录。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// vetoSchemaSQL 是 veto_runs 的 DDL（db/schema_veto.sql，幂等）。
//
//go:embed schema_veto.sql
var vetoSchemaSQL string

// vetoSchemaReady 按 *sql.DB 记 schema 应用状态（与 EnsureKBSchema 同款缓存）。
var vetoSchemaReady sync.Map

// EnsureVetoSchema 应用 veto_runs DDL（幂等）。
func (d *DB) EnsureVetoSchema() error {
	if _, ok := vetoSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(vetoSchemaSQL); err != nil {
		return fmt.Errorf("应用 veto schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	vetoSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ensureVetoSchema 是访问层的幂等入口。
func (d *DB) ensureVetoSchema() error { return d.EnsureVetoSchema() }

// VetoPromoSuitePrefix 是知识晋级门专用套件前缀：suite_id = 前缀 + Amber scope
// （如 "promo:reartex:generalize:web"）。重放评估工具按此约定落行，curator 的
// Veto 输入位按同一约定读取（server/veto_client.go vetoVerifiedForScope）。
const VetoPromoSuitePrefix = "promo:"

// VetoRun 是一次 Veto 评估的台账行。
type VetoRun struct {
	ID                int64           `json:"id"`
	SuiteID           string          `json:"suite_id"`
	TaskIDs           []int64         `json:"task_ids"`
	Passed            bool            `json:"passed"`
	Evaluators        json.RawMessage `json:"evaluators"`
	Recomputed        bool            `json:"recomputed"`
	RecomputeVerified bool            `json:"recompute_verified"`
	CreatedAt         time.Time       `json:"created_at"`
}

// RecordVetoRun 落一行评估台账（evaluators 为各 evaluator 明细 JSON）。
func (d *DB) RecordVetoRun(run *VetoRun) (int64, error) {
	if run == nil {
		return 0, fmt.Errorf("run 为空")
	}
	if run.SuiteID == "" {
		return 0, fmt.Errorf("suite_id 必填")
	}
	if err := d.ensureVetoSchema(); err != nil {
		return 0, err
	}
	if run.Evaluators == nil {
		run.Evaluators = json.RawMessage("{}")
	}
	if run.TaskIDs == nil {
		run.TaskIDs = []int64{}
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO veto_runs
		(suite_id, task_ids, passed, evaluators, recomputed, recompute_verified)
		VALUES ($1, $2::bigint[], $3, $4, $5, $6) RETURNING id`,
		run.SuiteID, marshalInt64Array(run.TaskIDs), run.Passed, []byte(run.Evaluators),
		run.Recomputed, run.RecomputeVerified).Scan(&id); err != nil {
		return 0, fmt.Errorf("veto_runs 写入失败: %w", err)
	}
	run.ID = id
	return id, nil
}

// marshalInt64Array 把 int64 序列编成 PG bigint[] 字面量（{3,5} 形态）。
// 数值列无需引号转义；nil/空 ⇒ '{}'。
func marshalInt64Array(ids []int64) string {
	if len(ids) == 0 {
		return "{}"
	}
	out := make([]byte, 0, len(ids)*8+2)
	out = append(out, '{')
	for i, v := range ids {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, strconv.FormatInt(v, 10)...)
	}
	return string(append(out, '}'))
}

// parseInt64Array 解析 PG bigint[] 字面量（pgx stdlib 把数组列当 string 交回，
// 与 context_snapshot.go 的 text[] 字面量解析同一口径）。
func parseInt64Array(raw string) []int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" || raw == "NULL" {
		return []int64{}
	}
	raw = strings.TrimPrefix(strings.TrimSuffix(raw, "}"), "{")
	if raw == "" {
		return []int64{}
	}
	parts := strings.Split(raw, ",")
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if v, err := strconv.ParseInt(p, 10, 64); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// scanVetoRun 是行扫描的公共投影（task_ids 按 PG 字面量解析——pgx stdlib 把
// 数组列当 string 交回）。
func scanVetoRow(row *sql.Row) (*VetoRun, error) {
	var r VetoRun
	var eval []byte
	var taskIDsRaw string
	if err := row.Scan(&r.ID, &r.SuiteID, &taskIDsRaw, &r.Passed, &eval,
		&r.Recomputed, &r.RecomputeVerified, &r.CreatedAt); err != nil {
		return nil, err
	}
	r.TaskIDs = parseInt64Array(taskIDsRaw)
	if len(eval) > 0 {
		r.Evaluators = json.RawMessage(eval)
	} else {
		r.Evaluators = json.RawMessage("{}")
	}
	return &r, nil
}

const vetoRunCols = `id, suite_id, task_ids, passed, evaluators, recomputed, recompute_verified, created_at`

// LatestVetoRun 返回某套件最近一次评估（created_at 同秒按 id 兜底）。
// 无任何行 → (nil, nil)——调用方按「未验证」处理，不是错误。
func (d *DB) LatestVetoRun(suiteID string) (*VetoRun, error) {
	if err := d.ensureVetoSchema(); err != nil {
		return nil, err
	}
	r, err := scanVetoRow(d.QueryRow(`SELECT `+vetoRunCols+`
		FROM veto_runs WHERE suite_id=$1
		ORDER BY created_at DESC, id DESC LIMIT 1`, suiteID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// LatestVetoRunPrefix 返回 suite_id 以 prefix 开头的最近一次评估（I-08 黄金
// 发布门的台账读面：golden-<yyyymm> 按前缀取最新）。无行 → (nil, nil)。
func (d *DB) LatestVetoRunPrefix(prefix string) (*VetoRun, error) {
	if err := d.ensureVetoSchema(); err != nil {
		return nil, err
	}
	r, err := scanVetoRow(d.QueryRow(`SELECT `+vetoRunCols+`
		FROM veto_runs WHERE suite_id LIKE $1 || '%'
		ORDER BY created_at DESC, id DESC LIMIT 1`, prefix))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ListVetoRuns 列某套件（或全部，suiteID 为空）最近 limit 条评估台账。
func (d *DB) ListVetoRuns(suiteID string, limit int) ([]*VetoRun, error) {
	if err := d.ensureVetoSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT ` + vetoRunCols + ` FROM veto_runs`
	args := []any{}
	if suiteID != "" {
		q += ` WHERE suite_id=$1`
		args = append(args, suiteID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ` + fmt.Sprintf("%d", limit)
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*VetoRun{}
	for rows.Next() {
		var r VetoRun
		var eval []byte
		var taskIDsRaw string
		if err := rows.Scan(&r.ID, &r.SuiteID, &taskIDsRaw, &r.Passed, &eval,
			&r.Recomputed, &r.RecomputeVerified, &r.CreatedAt); err != nil {
			return nil, err
		}
		r.TaskIDs = parseInt64Array(taskIDsRaw)
		if len(eval) > 0 {
			r.Evaluators = json.RawMessage(eval)
		} else {
			r.Evaluators = json.RawMessage("{}")
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// VetoVerifiedForScope 是知识晋级门的读面（Amber curator 的 Veto 输入位）：
// scope 的 promo 套件最近一次评估 passed 且 recompute_verified 才算 verified。
// 查不到行 = false（不虚构 verified——I-05 落位时的显式契约）。
func (d *DB) VetoVerifiedForScope(scope string) bool {
	if scope == "" {
		return false
	}
	run, err := d.LatestVetoRun(VetoPromoSuitePrefix + scope)
	if err != nil || run == nil {
		return false
	}
	return run.Passed && run.RecomputeVerified
}
