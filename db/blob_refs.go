package db

import (
	"context"
	"database/sql"
	"fmt"
)

// BlobRef 是 traffic_evidence_snapshots 对 CAS blob 的一条只读引用。
// Side 取 "request" 或 "response"，Hash 为 64 位小写 sha256，Length 为快照声明的字节长度。
type BlobRef struct {
	Hash       string
	SnapshotID string
	Side       string
	Length     int64
}

// BlobRefQuerier 是 blob 引用盘点所需的最小只读查询面。
// *db.DB 与只读 *sql.DB 都满足它，便于离线核查工具在不跑 DDL 的前提下比对引用。
type BlobRefQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// ListTrafficSnapshotBlobRefs 列出证据快照对 CAS blob 的全部引用（请求体 + 响应体）。
// 纯只读：不建表、不改写、不删除任何行。
func ListTrafficSnapshotBlobRefs(ctx context.Context, q BlobRefQuerier) ([]BlobRef, error) {
	if q == nil {
		return nil, fmt.Errorf("blob 引用查询器未装配")
	}
	rows, err := q.QueryContext(ctx, `
SELECT snapshot_id, side, hash, length FROM (
    SELECT id AS snapshot_id, 'request' AS side, req_hash AS hash, req_len AS length FROM traffic_evidence_snapshots
    UNION ALL
    SELECT id, 'response', resp_hash, resp_len FROM traffic_evidence_snapshots
) refs
ORDER BY hash, snapshot_id, side`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BlobRef{}
	for rows.Next() {
		var ref BlobRef
		if err := rows.Scan(&ref.SnapshotID, &ref.Side, &ref.Hash, &ref.Length); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}
