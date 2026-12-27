package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

func ArchiveEvidenceSnapshots(snapshot *TaskArchiveSnapshot) ([]TrafficEvidenceSnapshot, error) {
	var out []TrafficEvidenceSnapshot
	if rawRowCount(snapshot.Tables["traffic_evidence_snapshots"]) == 0 {
		return out, nil
	}
	if snapshot.FormatVersion < 3 {
		return nil, ErrTaskArchiveFormatMismatch
	}
	err := json.Unmarshal(snapshot.Tables["traffic_evidence_snapshots"], &out)
	return out, err
}

// findingTrafficArchiveBatchSize 是归档恢复的单批行数：归属校验、绑定写入与
// unreferenced_at 清理均按批执行，避免逐行 SQL 风暴和全表相关 UPDATE。
const findingTrafficArchiveBatchSize = 200

func restoreFindingTrafficTx(tx *sql.Tx, snapshot *TaskArchiveSnapshot) error {
	snapshots, err := ArchiveEvidenceSnapshots(snapshot)
	if err != nil {
		return err
	}
	allowed := map[string]bool{}
	for _, v := range snapshots {
		if allowed[v.ID] {
			return errors.New("duplicate archived evidence snapshot")
		}
		allowed[v.ID] = true
		if err = InsertEvidenceSnapshotTx(tx, v); err != nil {
			return err
		}
	}
	rows, err := decodeArchiveRows(snapshot.Tables["finding_traffic_bindings"])
	if err != nil {
		return err
	}
	if len(rows) > 0 && snapshot.FormatVersion < 3 {
		return ErrTaskArchiveFormatMismatch
	}
	clearIDs := []string{}
	clearSeen := map[string]bool{}
	for start := 0; start < len(rows); start += findingTrafficArchiveBatchSize {
		end := start + findingTrafficArchiveBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		batch := rows[start:end]
		fids := make([]int64, 0, len(batch))
		for _, row := range batch {
			fid, ok := jsonInt64(row["finding_id"])
			if !ok {
				return errors.New("invalid archived evidence finding id")
			}
			sid, _ := row["snapshot_id"].(string)
			role, _ := row["role"].(string)
			if !allowed[sid] || !ValidTrafficRole(role) {
				return errors.New("invalid archived evidence binding")
			}
			fids = append(fids, fid)
			if !clearSeen[sid] {
				clearSeen[sid] = true
				clearIDs = append(clearIDs, sid)
			}
		}
		// 按批查归属，替代逐行 SELECT EXISTS（N 行绑定 → 1 次查询/批）。
		qrows, err := tx.Query(`SELECT id FROM findings WHERE id = ANY($1::bigint[]) AND task_id=$2`, fids, snapshot.TaskID)
		if err != nil {
			return err
		}
		owned := map[int64]bool{}
		for qrows.Next() {
			var id int64
			if err = qrows.Scan(&id); err != nil {
				qrows.Close()
				return err
			}
			owned[id] = true
		}
		if err = qrows.Err(); err != nil {
			qrows.Close()
			return err
		}
		qrows.Close()
		for _, fid := range fids {
			if !owned[fid] {
				return fmt.Errorf("evidence references finding outside archived task: %d", fid)
			}
		}
		raw, _ := json.Marshal(batch)
		if _, err = tx.Exec(`INSERT INTO finding_traffic_bindings SELECT * FROM json_populate_recordset(NULL::finding_traffic_bindings,$1::json)`, string(raw)); err != nil {
			return err
		}
	}
	for start := 0; start < len(clearIDs); start += findingTrafficArchiveBatchSize {
		end := start + findingTrafficArchiveBatchSize
		if end > len(clearIDs) {
			end = len(clearIDs)
		}
		// 只按本批绑定涉及的快照 ID 清理，替代全表相关 UPDATE。
		if _, err := tx.Exec(`UPDATE traffic_evidence_snapshots SET unreferenced_at=NULL WHERE id = ANY($1::text[])`, clearIDs[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func normalizeArchivedFindingVersions(raw json.RawMessage) (json.RawMessage, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		for _, key := range []string{"evidence_version", "report_evidence_version"} {
			if row[key] == nil {
				row[key] = 0
			}
		}
		// C-04A：旧快照没有三维分级列。json_populate_record 对缺键给 NULL，
		// 会绕过 DEFAULT 1 / 空串，直接撞 NOT NULL。这里补回默认，不按正文升级。
		for _, key := range []string{"impact_level", "evidence_level", "evidence_level_requested"} {
			if row[key] == nil {
				row[key] = 1
			}
		}
		if row["evidence_level_reason"] == nil {
			row["evidence_level_reason"] = ""
		}
	}
	return json.Marshal(rows)
}
