package db

// L-04（0.15.242）WebFuzz 发包工作台：replay_flows 重放历史的存取层。
// 职责边界：本层是纯存取（建表幂等 + 写入 + 按项目列历史）；范围预检（目标
// host 必须在项目 scope 内，否则 403 且不落行）、受控出口发包、PNG 出图都在
// server/webfuzz_api.go（业务规则不进存储层）。

import (
	_ "embed" // go:embed 的载体包
	"database/sql"
	"fmt"
	"sync"
	"time"
)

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
	if _, err := d.Exec(replayFlowsSchemaSQL); err != nil {
		return fmt.Errorf("应用 replay_flows schema 失败: %w", err)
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
}

const replayFlowCols = `id, project_id, flow_id, request, status_code, response_head, resp_len, capture_png, created_at`

func scanReplayFlow(row rowScanner) (*ReplayFlow, error) {
	var f ReplayFlow
	if err := row.Scan(&f.ID, &f.ProjectID, &f.FlowID, &f.Request, &f.StatusCode,
		&f.ResponseHead, &f.RespLen, &f.CapturePNG, &f.CreatedAt); err != nil {
		return nil, err
	}
	return &f, nil
}

// SaveReplayFlow 落一条重放记录，返回新行 id。request 必填（发包的原文就是
// 证据本身）；其余字段允许零值（连接失败等场景下也要留痕尝试过什么）。
func (d *DB) SaveReplayFlow(projectID int64, flowID, request string, statusCode int, responseHead string, respLen int) (int64, error) {
	if err := d.ensureReplayFlowsSchema(); err != nil {
		return 0, err
	}
	if request == "" {
		return 0, fmt.Errorf("重放请求原文必填")
	}
	var id int64
	if err := d.QueryRow(`INSERT INTO replay_flows
		(project_id, flow_id, request, status_code, response_head, resp_len)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		projectID, flowID, request, statusCode, responseHead, respLen).Scan(&id); err != nil {
		return 0, fmt.Errorf("重放记录落库失败: %w", err)
	}
	return id, nil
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
