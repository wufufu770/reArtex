package db

import (
	"context"
	"database/sql"
	"time"
)

// DBLog is one persisted backend log row from the server_logs table.
type DBLog struct {
	ID        int64
	CreatedAt time.Time
	Level     string
	Tag       string
	Text      string
}

// InsertLog appends one log line and returns its auto-assigned id.
func (d *DB) InsertLog(level, tag, text string) (int64, error) {
	var id int64
	err := d.QueryRowContext(context.Background(),
		"INSERT INTO server_logs(level,tag,text) VALUES($1,$2,$3) RETURNING id",
		level, tag, text,
	).Scan(&id)
	return id, err
}

// RecentLogs returns the most recent limit rows, oldest-first.
func (d *DB) RecentLogs(limit int) ([]*DBLog, error) {
	rows, err := d.QueryContext(context.Background(),
		`SELECT id, created_at, level, tag, text
		   FROM server_logs
		  ORDER BY id DESC
		  LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DBLog
	for rows.Next() {
		l := &DBLog{}
		if err := rows.Scan(&l.ID, &l.CreatedAt, &l.Level, &l.Tag, &l.Text); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to oldest-first
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// EnsureLogsRetentionIndex 幂等补建 server_logs.created_at 索引。
//
// schema.sql 里只有 id DESC 索引，而保留清扫按 created_at 删除旧行；
// 缺索引时每轮清除都要全表扫描并长时间持锁。启动期调用一次即可，
// 受限运行角色无 DDL 权限时由调用方记录告警并继续（不影响服务）。
func (d *DB) EnsureLogsRetentionIndex(ctx context.Context) error {
	_, err := d.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_server_logs_created_at ON server_logs(created_at DESC)`)
	return err
}

// DeleteLogsBefore 删除 created_at < cutoff 的旧日志，最多删 limit 条
// （limit <= 0 表示不设上限），返回实际删除行数。
//
// 分批删除以免首轮积压数百万行时长时间持锁；调用方按周期反复清扫直到追平。
func (d *DB) DeleteLogsBefore(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	var res sql.Result
	var err error
	if limit > 0 {
		res, err = d.ExecContext(ctx,
			`DELETE FROM server_logs
			  WHERE id IN (
			      SELECT id FROM server_logs WHERE created_at < $1 ORDER BY created_at LIMIT $2
			  )`, cutoff, limit)
	} else {
		res, err = d.ExecContext(ctx,
			`DELETE FROM server_logs WHERE created_at < $1`, cutoff)
	}
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListLogsBefore returns up to limit rows with id < beforeID, oldest-first.
func (d *DB) ListLogsBefore(beforeID int64, limit int) ([]*DBLog, error) {
	rows, err := d.QueryContext(context.Background(),
		`SELECT id, created_at, level, tag, text
		   FROM server_logs
		  WHERE id < $1
		  ORDER BY id DESC
		  LIMIT $2`, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DBLog
	for rows.Next() {
		l := &DBLog{}
		if err := rows.Scan(&l.ID, &l.CreatedAt, &l.Level, &l.Tag, &l.Text); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to oldest-first
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
