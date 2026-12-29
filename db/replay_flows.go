package db

// L-04（0.15.242）WebFuzz 发包工作台：replay_flows 重放历史的存取层。
// 职责边界：本层是纯存取（建表幂等 + 写入 + 按项目列历史 + 单任务次数原子预留）；
// 范围预检（目标 host 必须在项目 scope 内，否则 403 且不落行）、高价值门槛、
// 受控出口发包、PNG 出图都在 server/webfuzz_api.go（业务规则不进存储层）。

import (
	"database/sql"
	_ "embed" // go:embed 的载体包
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrWebfuzzQuotaExceeded 是单任务 WebFuzz 次数上限已达的闸门错误。
var ErrWebfuzzQuotaExceeded = errors.New("webfuzz: 单任务重放次数上限已达")

// replayFlowsSchemaSQL 是 replay_flows 的 DDL（db/schema_replay_flows.sql，幂等）。
//
//go:embed schema_replay_flows.sql
var replayFlowsSchemaSQL string

// replayFlowsSchemaReady 按 *sql.DB 记 schema 应用状态（EnsureNotifyTeamsSchema 同款缓存）。
var replayFlowsSchemaReady sync.Map

// EnsureReplayFlowsSchema 应用 replay_flows DDL（幂等，重复启动不报错）。
func (d *DB) EnsureReplayFlowsSchema() error {
	if _, ok := replayFlowsSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(replayFlowsSchemaSQL); err != nil {
		return fmt.Errorf("应用 replay_flows schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	replayFlowsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

func (d *DB) ensureReplayFlowsSchema() error { return d.EnsureReplayFlowsSchema() }

// ReplayFlow 是一次改包重放的事实记录（请求原文 + 真实响应的元数据）。
type ReplayFlow struct {
	ID           int64     `json:"id"`
	ProjectID    int64     `json:"project_id"`
	FlowID       string    `json:"flow_id"`
	Request      string    `json:"request"`
	StatusCode   int       `json:"status_code"`
	ResponseHead string    `json:"response_head"`
	RespLen      int       `json:"resp_len"`
	CapturePNG   string    `json:"capture_png"`
	CreatedAt    time.Time `json:"created_at"`
	// ARCH-2.3：归属任务、高价值标签、触发来源、异常响应证据绑定。
	TaskID            int64  `json:"task_id"`
	HighValueTags     string `json:"high_value_tags"`
	Trigger           string `json:"trigger"`
	EvidenceBindingID int64  `json:"evidence_binding_id"`
}

const replayFlowCols = `id, project_id, flow_id, request, status_code, response_head, resp_len, capture_png, created_at,
	task_id, high_value_tags, trigger, evidence_binding_id`

func scanReplayFlow(row rowScanner) (*ReplayFlow, error) {
	var f ReplayFlow
	if err := row.Scan(&f.ID, &f.ProjectID, &f.FlowID, &f.Request, &f.StatusCode,
		&f.ResponseHead, &f.RespLen, &f.CapturePNG, &f.CreatedAt,
		&f.TaskID, &f.HighValueTags, &f.Trigger, &f.EvidenceBindingID); err != nil {
		return nil, err
	}
	return &f, nil
}

// SaveReplayFlow 落一条重放记录，返回新行 id。request 必填（发包的原文就是
// 证据本身）；其余字段允许零值（连接失败等场景下也要留痕尝试过什么）。
func (d *DB) SaveReplayFlow(projectID int64, flowID, request string, statusCode int, responseHead string, respLen int) (int64, error) {
	return d.SaveReplayFlowWithMeta(projectID, 0, flowID, request, statusCode, responseHead, respLen, "", "", 0)
}

// SaveReplayFlowWithMeta 落一条带任务归属/高价值标签/触发来源/证据绑定的重放记录。
func (d *DB) SaveReplayFlowWithMeta(projectID, taskID int64, flowID, request string,
	statusCode int, responseHead string, respLen int,
	highValueTags, trigger string, evidenceBindingID int64) (int64, error) {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return 0, err
	}
	if request == "" {
		return 0, fmt.Errorf("重放请求原文必填")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO replay_flows
		(project_id, task_id, flow_id, request, status_code, response_head, resp_len,
		 high_value_tags, trigger, evidence_binding_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING id`,
		projectID, taskID, flowID, request, statusCode, responseHead, respLen,
		highValueTags, trigger, evidenceBindingID).Scan(&id); err != nil {
		return 0, fmt.Errorf("重放记录落库失败: %w", err)
	}
	return id, nil
}

// ReserveWebfuzzQuota 在发包前为 taskID 原子预留一次重放配额。
// 单个事务语句完成 INSERT/UPDATE + 上限判定，返回已用次数；达上限返回
// ErrWebfuzzQuotaExceeded（不发包、不落 replay_flows 行）。
func (d *DB) ReserveWebfuzzQuota(taskID int64, limit int) (int, error) {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return 0, err
	}
	if taskID <= 0 || limit <= 0 {
		return 0, fmt.Errorf("webfuzz: 非法任务或次数上限")
	}
	var used int
	err := d.QueryRow(`INSERT INTO webfuzz_task_budget(task_id, used) VALUES ($1, 1)
		ON CONFLICT (task_id) DO UPDATE SET used = webfuzz_task_budget.used + 1, updated_at = now()
		WHERE webfuzz_task_budget.used < $2
		RETURNING used`, taskID, limit).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return limit, ErrWebfuzzQuotaExceeded
	}
	return used, err
}

// RefundWebfuzzQuota 连接层失败时返还一次预留配额（P2-54）。
func (d *DB) RefundWebfuzzQuota(taskID int64) error {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return err
	}
	if taskID <= 0 {
		return nil
	}
	_, err := d.Exec(`UPDATE webfuzz_task_budget SET used = used - 1, updated_at = now()
		WHERE task_id=$1 AND used > 0`, taskID)
	return err
}

// CountWebfuzzTaskReplays 查单任务已预留的重放次数（观测面）。
func (d *DB) CountWebfuzzTaskReplays(taskID int64) (int, error) {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return 0, err
	}
	var used int
	err := d.QueryRow(`SELECT used FROM webfuzz_task_budget WHERE task_id=$1`, taskID).Scan(&used)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

// GetReplayFlow 按 id 取重放记录（不存在返回 nil, nil）。
func (d *DB) GetReplayFlow(id int64) (*ReplayFlow, error) {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return nil, err
	}
	f, err := scanReplayFlow(d.QueryRow(`SELECT `+replayFlowCols+`
		FROM replay_flows WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return f, err
}

// SetReplayFlowCapture 回写 PNG 证据产物路径（SetReplayFlowCapture 后 capture_png
// 非空 = 证据已出图，历史页可打开）。
func (d *DB) SetReplayFlowCapture(id int64, path string) error {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE replay_flows SET capture_png=$2 WHERE id=$1`, id, path)
	return err
}

// SetReplayFlowEvidence 回写异常响应绑定的 evidence 证据 id。
func (d *DB) SetReplayFlowEvidence(id, bindingID int64) error {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE replay_flows SET evidence_binding_id=$2 WHERE id=$1`, id, bindingID)
	return err
}

// ListReplayFlows 列项目的重放历史（新→旧；limit 兜底 200——工作台历史是
// 操作者自用的滚动列表，翻 beyond 200 的场景交给 host/项目切换过滤）。
func (d *DB) ListReplayFlows(projectID int64, limit int) ([]*ReplayFlow, error) {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := d.Query(`SELECT `+replayFlowCols+`
		FROM replay_flows WHERE project_id=$1
		ORDER BY id DESC LIMIT `+fmt.Sprintf("%d", limit), projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ReplayFlow{}
	for rows.Next() {
		f, err := scanReplayFlow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
