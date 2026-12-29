package db

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"time"
)

// lockArchiveAndTaskTx 统一锁序 tasks → task_archives（与 QueueTaskArchive 一致），
// 避免「归档排队持 tasks 等 task_archives」与「归档恢复持 task_archives 等 tasks」
// 构成 AB-BA 40P01 死锁。先按 archive.id 无锁读出 task_id，再依次 FOR UPDATE。
func lockArchiveAndTaskTx(tx *sql.Tx, archiveID int64) (taskID, expID int64, state string, err error) {
	if err := tx.QueryRow(`SELECT task_id, state FROM task_archives WHERE id=$1`, archiveID).Scan(&taskID, &state); err != nil {
		return 0, 0, "", err
	}
	if err := tx.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 FOR UPDATE`, taskID).Scan(&expID); err != nil {
		return 0, 0, "", err
	}
	if err := tx.QueryRow(`SELECT state FROM task_archives WHERE id=$1 FOR UPDATE`, archiveID).Scan(&state); err != nil {
		return 0, 0, "", err
	}
	return taskID, expID, state, nil
}

// CompleteTaskArchive performs the hot-store compaction only after the external
// package has been fully written and checksummed. The task/exploration rows remain
// as minimal ID stubs; all heavyweight task-owned rows move into the package.
func (d *DB) CompleteTaskArchive(
	archiveID int64,
	snapshot *TaskArchiveSnapshot,
	archivePath, sha256 string,
	originalSize, compressedSize int64,
) error {
	if snapshot == nil || snapshot.FormatVersion != TaskArchiveFormatVersion {
		return ErrTaskArchiveFormatMismatch
	}
	countsRaw, err := json.Marshal(snapshot.DataCounts)
	if err != nil {
		return err
	}
	// 恢复对账依赖 data_counts：不可写就拒绝，绝不静默改写。
	if countsRaw, err = CleanJSONB(countsRaw); err != nil {
		return fmt.Errorf("归档 data_counts 清洗失败: %w", err)
	}
	statsRaw, err := json.Marshal(snapshot.AggregateStats)
	if err != nil {
		return err
	}
	if cleaned, err := CleanJSONB(statsRaw); err != nil {
		log.Printf("[archive] aggregate_stats 不可写，降级 {}: %v", err)
		statsRaw = []byte(`{}`)
	} else {
		statsRaw = cleaned
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	taskID, expID, state, err := lockArchiveAndTaskTx(tx, archiveID)
	if err != nil {
		return err
	}
	if state != Archiving || taskID != snapshot.TaskID || expID != snapshot.ExplorationID {
		return fmt.Errorf("%w: archive snapshot identity/state mismatch", ErrTaskArchiveState)
	}
	var dependent int64
	err = tx.QueryRow(`SELECT child.id FROM task_relations relation
JOIN tasks child ON child.id=relation.task_id AND child.deleted_at IS NULL
WHERE relation.source_task_id=$1 LIMIT 1`, taskID).Scan(&dependent)
	if err == nil {
		return fmt.Errorf("%w: task %d", ErrTaskArchiveDependent, dependent)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Prevent task/asset ownership from changing while exclusivity is rechecked.
	if _, err := tx.Exec(`LOCK TABLE assets, exploration_anchors IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM intercept_pending WHERE COALESCE(task_id,'')=$1`, strconv.FormatInt(taskID, 10)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM llm_records WHERE COALESCE(task_id,'')=$1`, strconv.FormatInt(taskID, 10)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM llm_usage WHERE COALESCE(task_id,'')=$1 OR exploration_id=$2`, strconv.FormatInt(taskID, 10), expID); err != nil {
		return err
	}
	for _, table := range []string{"skill_usage", "tool_usage"} {
		if _, err := tx.Exec(`DELETE FROM `+table+` WHERE task_id=$1 OR exploration_id=$2`, taskID, expID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DELETE FROM side_question_sessions WHERE task_id=$1`, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM findings WHERE task_id=$1`, taskID); err != nil {
		return err
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM task_relations WHERE task_id=$1 OR source_task_id=$1`, []any{taskID}},
		{`DELETE FROM task_asset_links WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_llm_profiles WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_scope WHERE task_id=$1`, []any{taskID}},
		{`DELETE FROM task_constraints WHERE exploration_id=$1`, []any{expID}},
		{`DELETE FROM activity WHERE exploration_id=$1`, []any{expID}},
		{`DELETE FROM exploration_nodes WHERE exploration_id=$1`, []any{expID}},
	} {
		if _, err := tx.Exec(statement.query, statement.args...); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE assets SET task_ids=array_remove(task_ids,$1) WHERE $1=ANY(task_ids)`, taskID); err != nil {
		return err
	}
	if len(snapshot.ExclusiveAssetIDs) > 0 {
		if _, err := tx.Exec(`DELETE FROM assets asset
WHERE asset.id=ANY($2::bigint[]) AND asset.company_id IS NULL
AND NOT EXISTS (SELECT 1 FROM tasks task WHERE task.id<>$1 AND task.deleted_at IS NULL AND task.id=ANY(asset.task_ids))
AND NOT EXISTS (
 SELECT 1 FROM exploration_anchors anchor JOIN exploration_nodes node ON node.id=anchor.node_id
 JOIN tasks task ON task.exploration_id=node.exploration_id
 WHERE anchor.asset_id=asset.id AND task.id<>$1 AND task.deleted_at IS NULL
)`, taskID, snapshot.ExclusiveAssetIDs); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE explorations SET description='',goal='',status='open' WHERE id=$1`, expID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE tasks SET
 name='',category_id=NULL,description='',goal='',paused=true,queued=false,queued_at=NULL,queue_mode='',
 llm_profile_id=NULL,active_llm_profile_id=NULL,llm_chain_revision=llm_chain_revision+1,
 company_id=NULL,parent_ref=NULL,timeout_seconds=0,coverage_enabled=true,pinned_at=NULL,
 first_run_at=NULL,deadline_at=NULL,archived_at=now(),deleted_at=now()
WHERE id=$1`, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE task_archives SET
	 state=$2,phase='ready',progress=100,error='',archive_path=$3,sha256=$4,
	 original_size=$5,compressed_size=$6,data_counts=$7,aggregate_stats=$8,
	 format_version=$9,archived_at=now(),warnings='[]'
WHERE id=$1`, archiveID, ArchiveReady, archivePath, sha256, originalSize, compressedSize,
		string(countsRaw), string(statsRaw), snapshot.FormatVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// RestoreTaskArchive restores PostgreSQL rows from a verified manifest. It is
// idempotent for accounting/traffic retry scenarios and returns non-fatal
// warnings for global objects that intentionally are not recreated.
func (d *DB) RestoreTaskArchive(archiveID int64, snapshot *TaskArchiveSnapshot, remainingTimeoutSeconds int64) ([]string, error) {
	return d.restoreTaskArchive(archiveID, snapshot, remainingTimeoutSeconds, nil)
}

// RestoreTaskArchiveWithLLMRecords restores a v2 package whose heavyweight LLM
// record history is stored as a sequence of JSON objects outside manifest.json.
func (d *DB) RestoreTaskArchiveWithLLMRecords(
	archiveID int64,
	snapshot *TaskArchiveSnapshot,
	remainingTimeoutSeconds int64,
	llmRecords io.Reader,
) ([]string, error) {
	if llmRecords == nil {
		return nil, errors.New("nil streamed LLM record reader")
	}
	return d.restoreTaskArchive(archiveID, snapshot, remainingTimeoutSeconds, llmRecords)
}

func (d *DB) restoreTaskArchive(
	archiveID int64,
	snapshot *TaskArchiveSnapshot,
	remainingTimeoutSeconds int64,
	llmRecords io.Reader,
) ([]string, error) {
	if snapshot == nil || !IsTaskArchiveFormatSupported(snapshot.FormatVersion) {
		return nil, ErrTaskArchiveFormatMismatch
	}
	streamedLLMRecords := snapshot.StreamedTables["llm_records"]
	if (len(snapshot.StreamedTables) > 0 && snapshot.FormatVersion < 2) ||
		len(snapshot.StreamedTables) > 1 ||
		(len(snapshot.StreamedTables) == 1 && streamedLLMRecords != TaskArchiveLLMRecordsPath) {
		return nil, fmt.Errorf("%w: unsupported streamed table metadata", ErrTaskArchiveFormatMismatch)
	}
	if streamedLLMRecords != "" && llmRecords == nil {
		return nil, fmt.Errorf("%w: streamed LLM records are missing", ErrTaskArchiveFormatMismatch)
	}
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return nil, err
	}
	taskID, expID, state, err := lockArchiveAndTaskTx(tx, archiveID)
	if err != nil {
		return nil, err
	}
	if state != Restoring || taskID != snapshot.TaskID || expID != snapshot.ExplorationID {
		return nil, fmt.Errorf("%w: restore snapshot identity/state mismatch", ErrTaskArchiveState)
	}
	warnings := []string{}
	assetMap, assetWarnings, err := restoreArchiveAssets(tx, taskID, snapshot.Tables["assets"])
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, assetWarnings...)

	// The task row exists as an archived stub. Restore its global references only
	// when the current instance still owns them; never recreate categories/profiles.
	taskRows, err := decodeArchiveRows(snapshot.Tables["tasks"])
	if err != nil || len(taskRows) != 1 {
		return nil, fmt.Errorf("restore task row: expected one row: %w", err)
	}
	taskRow := taskRows[0]
	categoryID, _ := jsonInt64(taskRow["category_id"])
	if categoryID > 0 {
		ok, err := rowExists(tx, "task_categories", categoryID)
		if err != nil {
			return nil, err
		}
		if !ok {
			taskRow["category_id"] = nil
			warnings = append(warnings, fmt.Sprintf("任务分类 %d 已删除，已恢复为未分类", categoryID))
		}
	}
	companyID, _ := jsonInt64(taskRow["company_id"])
	if companyID > 0 {
		ok, err := rowExists(tx, "companies", companyID)
		if err != nil {
			return nil, err
		}
		if !ok {
			taskRow["company_id"] = nil
			warnings = append(warnings, fmt.Sprintf("任务企业 %d 已删除，企业关联已跳过", companyID))
		}
	}
	for _, key := range []string{"llm_profile_id", "active_llm_profile_id"} {
		profileID, _ := jsonInt64(taskRow[key])
		if profileID > 0 {
			ok, err := rowExists(tx, "llm_profiles", profileID)
			if err != nil {
				return nil, err
			}
			if !ok {
				taskRow[key] = nil
				warnings = append(warnings, fmt.Sprintf("LLM 配置 %d 已删除，已从任务配置中移除", profileID))
			}
		}
	}
	if err := restoreExplorationStub(tx, snapshot.Tables["explorations"], expID); err != nil {
		return nil, err
	}
	if err := restoreTaskStub(tx, taskRow, taskID, remainingTimeoutSeconds); err != nil {
		return nil, err
	}

	// 本事务允许归档行引用的资产 ID：仅限当前任务已恢复/已持有的资产。
	allowedAssetIDs := make(map[int64]bool, len(assetMap))
	for _, id := range assetMap {
		allowedAssetIDs[id] = true
	}
	ownedAssets, err := tx.Query(`SELECT id FROM assets WHERE $1=ANY(task_ids)`, taskID)
	if err != nil {
		return nil, err
	}
	for ownedAssets.Next() {
		var id int64
		if err := ownedAssets.Scan(&id); err != nil {
			ownedAssets.Close()
			return nil, err
		}
		allowedAssetIDs[id] = true
	}
	if err := ownedAssets.Err(); err != nil {
		ownedAssets.Close()
		return nil, err
	}
	ownedAssets.Close()

	remappedTables, err := remapArchiveAssetReferences(snapshot.Tables, assetMap)
	if err != nil {
		return nil, err
	}
	remappedTables["findings"], err = normalizeArchivedFindingVersions(remappedTables["findings"])
	if err != nil {
		return nil, err
	}
	// Insert graph rows in foreign-key order. The archived stub has no graph rows,
	// so an ID conflict signals external corruption and must stop the restore.
	for _, table := range []string{"exploration_nodes", "exploration_edges", "exploration_anchors", "task_constraints", "activity"} {
		if err := bindArchiveRowsForTask(tx, table, remappedTables[table], taskID, expID, allowedAssetIDs); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if warning, err := restoreTaskRelations(tx, taskID, remappedTables["task_relations"]); err != nil {
		return nil, err
	} else {
		warnings = append(warnings, warning...)
	}
	for _, table := range []string{"side_question_sessions", "side_question_requests"} {
		if err := bindArchiveRowsForTask(tx, table, remappedTables[table], taskID, expID, allowedAssetIDs); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if warning, err := restoreTaskScopesForTask(tx, taskID, remappedTables["task_scope"]); err != nil {
		return nil, err
	} else {
		warnings = append(warnings, warning...)
	}
	if warning, err := restoreTaskLLMProfilesForTask(tx, taskID, remappedTables["task_llm_profiles"]); err != nil {
		return nil, err
	} else {
		warnings = append(warnings, warning...)
	}
	for _, table := range []string{"task_asset_links", "findings"} {
		if err := bindArchiveRowsForTask(tx, table, remappedTables[table], taskID, expID, allowedAssetIDs); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if err := restoreFindingTrafficTx(tx, snapshot); err != nil {
		return nil, fmt.Errorf("restore finding traffic: %w", err)
	}
	if streamedLLMRecords != "" {
		count, err := insertArchiveJSONSequenceRows(tx, "llm_records", llmRecords, taskID)
		if err != nil {
			return nil, fmt.Errorf("restore llm_records: %w", err)
		}
		if expected := snapshot.DataCounts["llm_records"]; count != expected {
			return nil, fmt.Errorf("restore llm_records: row count %d does not match manifest %d", count, expected)
		}
	} else if err := bindArchiveRowsForTask(tx, "llm_records", remappedTables["llm_records"], taskID, expID, allowedAssetIDs); err != nil {
		return nil, fmt.Errorf("restore llm_records: %w", err)
	}
	for _, table := range []string{"llm_usage", "skill_usage", "tool_usage"} {
		if err := bindArchiveRowsForTask(tx, table, remappedTables[table], taskID, expID, allowedAssetIDs); err != nil {
			return nil, fmt.Errorf("restore %s: %w", table, err)
		}
	}
	if err := restoreInterceptRowsForTask(tx, taskID, remappedTables["intercept_pending"]); err != nil {
		return nil, err
	}
	warningsRaw, _ := json.Marshal(warnings)
	if cleaned, err := CleanJSONB(warningsRaw); err != nil {
		log.Printf("[archive] warnings 不可写，降级 []: %v", err)
		warningsRaw = []byte(`[]`)
	} else {
		warningsRaw = cleaned
	}
	if _, err := tx.Exec(`UPDATE task_archives SET warnings=$2,phase='database_restored',progress=85,error='' WHERE id=$1`, archiveID, string(warningsRaw)); err != nil {
		return nil, err
	}
	return warnings, tx.Commit()
}

func restoreExplorationStub(tx *sql.Tx, raw json.RawMessage, expID int64) error {
	_, err := tx.Exec(`UPDATE explorations current SET
 description=archived.description,goal=archived.goal,status=archived.status,
 created_at=archived.created_at,updated_at=archived.updated_at
FROM json_populate_record(NULL::explorations,$2::json) archived
WHERE current.id=$1 AND archived.id=$1`, expID, string(firstArchiveRow(raw)))
	return err
}

func restoreTaskStub(tx *sql.Tx, row map[string]any, taskID, remaining int64) error {
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	if raw, err = CleanJSONB(raw); err != nil {
		return fmt.Errorf("恢复任务行清洗失败: %w", err)
	}
	_, err = tx.Exec(`UPDATE tasks current SET
 name=archived.name,category_id=archived.category_id,description=archived.description,goal=archived.goal,
 status=archived.status,paused=archived.paused,queued=false,queued_at=NULL,queue_mode='',
 llm_profile_id=archived.llm_profile_id,active_llm_profile_id=archived.active_llm_profile_id,
 llm_chain_revision=archived.llm_chain_revision,company_id=archived.company_id,parent_ref=archived.parent_ref,
 timeout_seconds=archived.timeout_seconds,plan_heartbeat_seconds=archived.plan_heartbeat_seconds,
 coverage_enabled=archived.coverage_enabled,pinned_at=archived.pinned_at,first_run_at=archived.first_run_at,
 -- C-01A：旧快照没有这两列时 json_populate_record 给出 NULL。直接赋值会撞
 -- NOT NULL，所以缺列回落迁移默认（medium / 空理由），有列则原样恢复。
 difficulty=COALESCE(archived.difficulty, 'medium'),
 difficulty_reason=COALESCE(archived.difficulty_reason, ''),
 -- C-02B：旧快照没有 execution_mode 时 json_populate_record 给出 NULL。
 -- 直接赋值会撞 NOT NULL。缺列回落空串（跟随难度），有列则原样恢复，
 -- 不把空值改写成某一档。非法快照值留给 CHECK 拒绝。
 execution_mode=COALESCE(archived.execution_mode, ''),
 -- C-03B：旧快照没有评级三列时 json_populate_record 给出 NULL。
 -- grade / grade_summary 是 NOT NULL，缺列回落空串（还没评）。
 -- grade_score 本身可空，缺列保持 NULL，不能写成 0（0 分是评过的 C）。
 grade=COALESCE(archived.grade, ''),
 grade_summary=COALESCE(archived.grade_summary, ''),
 grade_score=archived.grade_score,
 deadline_at=CASE WHEN archived.paused AND $3>0 THEN now()+make_interval(secs=>$3::double precision)
                  ELSE archived.deadline_at END,
 deleted_at=NULL,archived_at=NULL,completed_at=archived.completed_at,
 created_at=archived.created_at,updated_at=archived.updated_at
FROM json_populate_record(NULL::tasks,$2::json) archived
WHERE current.id=$1 AND archived.id=$1`, taskID, string(raw), remaining)
	return err
}

func firstArchiveRow(raw json.RawMessage) json.RawMessage {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 {
		return json.RawMessage("{}")
	}
	return rows[0]
}

func decodeArchiveRows(raw json.RawMessage) ([]map[string]any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var rows []map[string]any
	if err := decoder.Decode(&rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// ARCHIVE-RESTORE-ERR-1：SELECT EXISTS 的 SQL 错误不得吞成 exists=false，
// 否则会把「数据库坏了」误判成「引用已删除」，静默清空外键/关联并成功提交还原。
func rowExists(tx *sql.Tx, table string, id int64) (bool, error) {
	if table != "task_categories" && table != "llm_profiles" && table != "companies" && table != "tasks" && table != "assets" {
		return false, fmt.Errorf("rowExists 非法表名 %q", table)
	}
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=$1)`, id).Scan(&exists); err != nil {
		return false, fmt.Errorf("检查 %s 行 %d 是否存在失败: %w", table, id, err)
	}
	return exists, nil
}

// bindArchiveRowsForTask 逐行解码并校验归档行的任务/探索归属，再按原表插入。
// 混装其它任务行、缺归属列、非法归属值或指向非本事务已插入 ID 的间接引用一律
// 显式报错拒绝整单恢复，绝不静默改写归档自带的归属值。
func bindArchiveRowsForTask(
	tx *sql.Tx,
	table string,
	raw json.RawMessage,
	taskID, expID int64,
	allowedAssetIDs map[int64]bool,
) error {
	if !archiveOwnerCheckableTable(table) {
		return fmt.Errorf("archive restore table %q is not allowed", table)
	}
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return insertArchiveRows(tx, table, raw)
	}
	textTaskID := strconv.FormatInt(taskID, 10)
	batchFindingIDs := map[int64]bool{}
	if table == "findings" {
		for _, row := range rows {
			if id, ok := jsonInt64(row["id"]); ok && id > 0 {
				batchFindingIDs[id] = true
			}
		}
	}
	for i, row := range rows {
		if err := assertArchiveRowOwner(tx, table, row, taskID, expID, textTaskID, allowedAssetIDs, batchFindingIDs); err != nil {
			return fmt.Errorf("归档表 %s 第 %d 行归属校验失败: %w", table, i+1, err)
		}
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return insertArchiveRows(tx, table, encoded)
}

func archiveOwnerCheckableTable(table string) bool {
	switch table {
	case "exploration_nodes", "exploration_edges", "exploration_anchors", "task_constraints", "activity",
		"side_question_sessions", "side_question_requests", "task_asset_links", "findings",
		"llm_records", "llm_usage", "skill_usage", "tool_usage":
		return true
	default:
		return false
	}
}

func assertArchiveRowOwner(
	tx *sql.Tx,
	table string,
	row map[string]any,
	taskID, expID int64,
	textTaskID string,
	allowedAssetIDs map[int64]bool,
	batchFindingIDs map[int64]bool,
) error {
	expectExplorationID := func(key string) error {
		value, present := row[key]
		if !present || value == nil {
			return fmt.Errorf("缺少 %s 归属列", key)
		}
		id, ok := jsonInt64(value)
		if !ok || id != expID {
			return fmt.Errorf("%s=%v 与当前探索 %d 不匹配", key, value, expID)
		}
		return nil
	}
	expectTaskBigint := func(key string) error {
		value, present := row[key]
		if !present || value == nil {
			return fmt.Errorf("缺少 %s 归属列", key)
		}
		id, ok := jsonInt64(value)
		if !ok || id != taskID {
			return fmt.Errorf("%s=%v 与当前任务 %d 不匹配", key, value, taskID)
		}
		return nil
	}
	expectOwnedNode := func(key string, required bool) error {
		value, present := row[key]
		if !present {
			if required {
				return fmt.Errorf("缺少 %s 归属列", key)
			}
			return nil
		}
		if value == nil {
			return nil
		}
		id, ok := jsonInt64(value)
		if !ok || id <= 0 {
			return fmt.Errorf("%s=%v 非法", key, value)
		}
		exists, err := archiveNodeInExploration(tx, id, expID)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%s=%d 不属于当前探索 %d 已插入节点", key, id, expID)
		}
		return nil
	}
	expectOwnedAsset := func(key string, required bool) error {
		value, present := row[key]
		if !present {
			if required {
				return fmt.Errorf("缺少 %s 归属列", key)
			}
			return nil
		}
		if value == nil {
			return nil
		}
		id, ok := jsonInt64(value)
		if !ok || id <= 0 || !allowedAssetIDs[id] {
			return fmt.Errorf("%s=%v 不属于当前任务资产集合", key, value)
		}
		return nil
	}
	expectOwnedAssetIDs := func(container map[string]any, key string) error {
		value, present := container[key]
		if !present || value == nil {
			return nil
		}
		values, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%s 非 JSON 数组", key)
		}
		for _, item := range values {
			id, ok := jsonInt64(item)
			if !ok || id <= 0 || !allowedAssetIDs[id] {
				return fmt.Errorf("%s 含非法或非本任务资产 %v", key, item)
			}
		}
		return nil
	}
	switch table {
	case "exploration_nodes":
		if err := expectExplorationID("exploration_id"); err != nil {
			return err
		}
		if payload, ok := row["payload"].(map[string]any); ok {
			return expectOwnedAssetIDs(payload, "asset_ids")
		}
		return nil
	case "exploration_edges":
		if err := expectExplorationID("exploration_id"); err != nil {
			return err
		}
		if err := expectOwnedNode("src_id", true); err != nil {
			return err
		}
		return expectOwnedNode("dst_id", true)
	case "exploration_anchors":
		if err := expectOwnedNode("node_id", true); err != nil {
			return err
		}
		return expectOwnedAsset("asset_id", true)
	case "task_constraints":
		return expectExplorationID("exploration_id")
	case "activity":
		if err := expectExplorationID("exploration_id"); err != nil {
			return err
		}
		return expectOwnedNode("node_id", false)
	case "side_question_sessions":
		if err := expectTaskBigint("task_id"); err != nil {
			return err
		}
		if err := expectExplorationID("exploration_id"); err != nil {
			return err
		}
		if err := expectOwnedNode("intent_id", false); err != nil {
			return err
		}
		key, present := row["session_key"]
		if !present {
			return fmt.Errorf("缺少 session_key 归属列")
		}
		if _, ok := key.(string); !ok || key == "" {
			return fmt.Errorf("session_key=%v 非法", key)
		}
		return nil
	case "side_question_requests":
		rawKey, present := row["session_key"]
		if !present || rawKey == nil {
			return fmt.Errorf("缺少 session_key 归属列")
		}
		key, ok := rawKey.(string)
		if !ok || key == "" {
			return fmt.Errorf("session_key=%v 非法", rawKey)
		}
		exists, err := archiveSessionInTask(tx, key, taskID, expID)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("session_key=%q 不属于当前任务已插入会话", key)
		}
		return nil
	case "task_asset_links":
		if err := expectTaskBigint("task_id"); err != nil {
			return err
		}
		if err := expectOwnedAsset("asset_id", true); err != nil {
			return err
		}
		return expectOwnedNode("source_node_id", false)
	case "findings":
		if err := expectTaskBigint("task_id"); err != nil {
			return err
		}
		if err := expectOwnedNode("node_id", false); err != nil {
			return err
		}
		if rawParent, present := row["parent_finding_id"]; present && rawParent != nil {
			parentID, ok := jsonInt64(rawParent)
			if !ok || parentID <= 0 {
				return fmt.Errorf("parent_finding_id=%v 非法", rawParent)
			}
			if !batchFindingIDs[parentID] {
				exists, err := archiveFindingInTask(tx, parentID, taskID)
				if err != nil {
					return err
				}
				if !exists {
					return fmt.Errorf("parent_finding_id=%d 不属于当前任务已插入发现", parentID)
				}
			}
		}
		return expectOwnedAssetIDs(row, "asset_ids")
	case "llm_records":
		return assertArchiveTextTaskID(row, "task_id", textTaskID)
	case "llm_usage":
		return assertArchiveUsageOwner(row, "text", taskID, expID, textTaskID)
	case "skill_usage", "tool_usage":
		return assertArchiveUsageOwner(row, "bigint", taskID, expID, textTaskID)
	default:
		return fmt.Errorf("archive restore table %q is not allowed", table)
	}
}

func assertArchiveTextTaskID(row map[string]any, key, textTaskID string) error {
	value, present := row[key]
	if !present || value == nil {
		return fmt.Errorf("缺少 %s 归属列", key)
	}
	text, ok := value.(string)
	if !ok || text != textTaskID {
		return fmt.Errorf("%s=%v 与当前任务 %s 不匹配", key, value, textTaskID)
	}
	return nil
}

// assertArchiveUsageOwner 接受按 task_id 或 exploration_id 归属的账本行，
// 但两列都不得指向其它任务/探索，且至少一列必须绑定当前任务。
func assertArchiveUsageOwner(row map[string]any, taskKind string, taskID, expID int64, textTaskID string) error {
	rawTaskID, hasTask := row["task_id"]
	rawExpID, hasExp := row["exploration_id"]
	if !hasTask || !hasExp {
		return fmt.Errorf("缺少 task_id/exploration_id 归属列")
	}
	taskMatched, expMatched := false, false
	if rawTaskID != nil {
		if taskKind == "text" {
			text, ok := rawTaskID.(string)
			if !ok || text == "" {
				return fmt.Errorf("task_id=%v 非法", rawTaskID)
			}
			if text != textTaskID {
				return fmt.Errorf("task_id=%s 与当前任务 %s 不匹配", text, textTaskID)
			}
		} else {
			id, ok := jsonInt64(rawTaskID)
			if !ok || id <= 0 {
				return fmt.Errorf("task_id=%v 非法", rawTaskID)
			}
			if id != taskID {
				return fmt.Errorf("task_id=%d 与当前任务 %d 不匹配", id, taskID)
			}
		}
		taskMatched = true
	}
	if rawExpID != nil {
		id, ok := jsonInt64(rawExpID)
		if !ok || id <= 0 {
			return fmt.Errorf("exploration_id=%v 非法", rawExpID)
		}
		if id != expID {
			return fmt.Errorf("exploration_id=%d 与当前探索 %d 不匹配", id, expID)
		}
		expMatched = true
	}
	if !taskMatched && !expMatched {
		return fmt.Errorf("缺少可绑定的 task_id/exploration_id 归属值")
	}
	return nil
}

func archiveNodeInExploration(tx *sql.Tx, nodeID, expID int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM exploration_nodes WHERE id=$1 AND exploration_id=$2)`, nodeID, expID).Scan(&exists); err != nil {
		return false, fmt.Errorf("检查探索节点 %d 归属失败: %w", nodeID, err)
	}
	return exists, nil
}

func archiveSessionInTask(tx *sql.Tx, sessionKey string, taskID, expID int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM side_question_sessions WHERE session_key=$1 AND task_id=$2 AND exploration_id=$3)`,
		sessionKey, taskID, expID).Scan(&exists); err != nil {
		return false, fmt.Errorf("检查会话 %q 归属失败: %w", sessionKey, err)
	}
	return exists, nil
}

func archiveFindingInTask(tx *sql.Tx, findingID, taskID int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM findings WHERE id=$1 AND task_id=$2)`, findingID, taskID).Scan(&exists); err != nil {
		return false, fmt.Errorf("检查发现 %d 归属失败: %w", findingID, err)
	}
	return exists, nil
}

func insertArchiveRows(tx *sql.Tx, table string, raw json.RawMessage) error {
	// json_populate_recordset inserts NULL for absent columns, bypassing SQL
	// defaults. Preserve compatibility with v3 archives predating side memory.
	if (table == "side_question_sessions" || table == "side_question_requests") && len(raw) > 0 {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(raw, &rows); err != nil {
			return err
		}
		field := "memory"
		if table == "side_question_requests" {
			field = "context_info"
		}
		for _, row := range rows {
			if len(row[field]) == 0 || string(row[field]) == "null" {
				row[field] = json.RawMessage(`{}`)
			}
		}
		var err error
		raw, err = json.Marshal(rows)
		if err != nil {
			return err
		}
	}
	allowed := map[string]bool{
		"exploration_nodes": true, "exploration_edges": true, "exploration_anchors": true,
		"task_constraints": true, "activity": true, "task_asset_links": true, "findings": true,
		"llm_records": true, "llm_usage": true, "skill_usage": true, "tool_usage": true,
		"side_question_sessions": true, "side_question_requests": true,
	}
	if !allowed[table] {
		return fmt.Errorf("archive restore table %q is not allowed", table)
	}
	if rawRowCount(raw) == 0 {
		return nil
	}
	cleaned, err := CleanJSONB(raw)
	if err != nil {
		return fmt.Errorf("归档表 %s 行 JSON 清洗失败: %w", table, err)
	}
	_, err = tx.Exec(`INSERT INTO `+table+` SELECT * FROM json_populate_recordset(NULL::`+table+`,$1::json)`, string(cleaned))
	return err
}

func insertArchiveJSONSequenceRows(tx *sql.Tx, table string, reader io.Reader, taskID int64) (int64, error) {
	if table != "llm_records" {
		return 0, fmt.Errorf("archive streamed restore table %q is not allowed", table)
	}
	statement, err := tx.Prepare(`INSERT INTO llm_records SELECT * FROM json_populate_record(NULL::llm_records,$1::json)`)
	if err != nil {
		return 0, err
	}
	defer statement.Close()
	decoder := json.NewDecoder(reader)
	textTaskID := strconv.FormatInt(taskID, 10)
	var count int64
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return 0, err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return 0, errors.New("streamed archive row must be a JSON object")
		}
		rowDecoder := json.NewDecoder(bytes.NewReader(trimmed))
		rowDecoder.UseNumber()
		var row map[string]any
		if err := rowDecoder.Decode(&row); err != nil {
			return 0, err
		}
		if err := assertArchiveTextTaskID(row, "task_id", textTaskID); err != nil {
			return 0, fmt.Errorf("流式归档 llm_records 行归属校验失败: %w", err)
		}
		if _, err := statement.Exec(string(trimmed)); err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

func restoreArchiveAssets(tx *sql.Tx, taskID int64, raw json.RawMessage) (map[int64]int64, []string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, nil, err
	}
	mapping := make(map[int64]int64, len(rows))
	warnings := []string{}
	for _, row := range rows {
		oldID, ok := jsonInt64(row["id"])
		if !ok || oldID <= 0 {
			return nil, nil, errors.New("archived asset has invalid id")
		}
		if companyID, ok := jsonInt64(row["company_id"]); ok && companyID > 0 {
			exists, err := rowExists(tx, "companies", companyID)
			if err != nil {
				return nil, nil, err
			}
			if !exists {
				row["company_id"] = nil
				row["company_source"] = "explicit"
				warnings = append(warnings, fmt.Sprintf("资产 %d 的企业 %d 已删除，已恢复为未归属", oldID, companyID))
			}
		}
		if existing, found, err := findArchiveAssetNaturalID(tx, row); err != nil {
			return nil, nil, err
		} else if found {
			mapping[oldID] = existing
			if _, err := tx.Exec(`UPDATE assets SET task_ids=CASE WHEN $1=ANY(task_ids) THEN task_ids ELSE array_append(task_ids,$1) END WHERE id=$2`, taskID, existing); err != nil {
				return nil, nil, err
			}
			continue
		}
		candidate := oldID
		assetExists, err := rowExists(tx, "assets", oldID)
		if err != nil {
			return nil, nil, err
		}
		if assetExists {
			if err := tx.QueryRow(`SELECT nextval(pg_get_serial_sequence('assets','id'))`).Scan(&candidate); err != nil {
				return nil, nil, err
			}
			row["id"] = candidate
			warnings = append(warnings, fmt.Sprintf("资产 ID %d 已被占用，恢复为 %d", oldID, candidate))
		}
		row["task_ids"] = mergeJSONTaskID(row["task_ids"], taskID)
		assetRaw, err := json.Marshal(row)
		if err != nil {
			return nil, nil, err
		}
		if assetRaw, err = CleanJSONB(assetRaw); err != nil {
			return nil, nil, fmt.Errorf("恢复资产 %d 清洗失败: %w", oldID, err)
		}
		res, err := tx.Exec(`INSERT INTO assets SELECT * FROM json_populate_record(NULL::assets,$1::json) ON CONFLICT DO NOTHING`, string(assetRaw))
		if err != nil {
			return nil, nil, err
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			return nil, nil, fmt.Errorf("读取资产恢复插入影响行数: %w", err)
		}
		if inserted == 0 {
			existing, found, findErr := findArchiveAssetNaturalID(tx, row)
			if findErr != nil || !found {
				return nil, nil, errors.Join(findErr, fmt.Errorf("could not restore asset %d", oldID))
			}
			candidate = existing
			if _, err := tx.Exec(`UPDATE assets SET task_ids=CASE WHEN $1=ANY(task_ids) THEN task_ids ELSE array_append(task_ids,$1) END WHERE id=$2`, taskID, existing); err != nil {
				return nil, nil, err
			}
		}
		mapping[oldID] = candidate
	}
	return mapping, warnings, nil
}

// mergeJSONTaskID 只绑定当前恢复任务，绝不并入归档 task_ids 里的其它任务 ID。
func mergeJSONTaskID(value any, taskID int64) []int64 {
	return []int64{taskID}
}

func findArchiveAssetNaturalID(tx *sql.Tx, row map[string]any) (int64, bool, error) {
	typeName, _ := row["type"].(string)
	stringValue := func(key string) string {
		value, _ := row[key].(string)
		return value
	}
	var query string
	var args []any
	switch typeName {
	case "root_domain":
		query, args = `SELECT id FROM assets WHERE type='root_domain' AND domain=$1`, []any{stringValue("domain")}
	case "ip":
		query, args = `SELECT id FROM assets WHERE type='ip' AND ip=$1`, []any{stringValue("ip")}
	case "subdomain":
		query, args = `SELECT id FROM assets WHERE type='subdomain' AND domain=$1 AND COALESCE(record_type,'')=$2`, []any{stringValue("domain"), stringValue("record_type")}
	case "app":
		if bundle := stringValue("bundle_id"); bundle != "" {
			query, args = `SELECT id FROM assets WHERE type='app' AND bundle_id=$1`, []any{bundle}
		} else {
			query, args = `SELECT id FROM assets WHERE type='app' AND bundle_id IS NULL AND app_name=$1`, []any{stringValue("app_name")}
		}
	case "service":
		if stringValue("service_type") == "http" {
			query, args = `SELECT id FROM assets WHERE type='service' AND service_type='http' AND url=$1`, []any{stringValue("url")}
		} else {
			port, _ := jsonInt64(row["port"])
			query, args = `SELECT id FROM assets WHERE type='service' AND service_type='other' AND COALESCE(domain,'')=$1 AND COALESCE(ip,'')=$2 AND port=$3 AND service_name=$4`, []any{stringValue("domain"), stringValue("ip"), port, stringValue("service_name")}
		}
	case "endpoint":
		query, args = `SELECT id FROM assets WHERE type='endpoint' AND url=$1 AND method=$2`, []any{stringValue("url"), stringValue("method")}
	default:
		return 0, false, fmt.Errorf("unsupported archived asset type %q", typeName)
	}
	var id int64
	err := tx.QueryRow(query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

func remapArchiveAssetReferences(tables map[string]json.RawMessage, mapping map[int64]int64) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(tables))
	for name, raw := range tables {
		out[name] = raw
	}
	for _, table := range []string{"exploration_anchors", "task_asset_links"} {
		rows, err := decodeArchiveRows(tables[table])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if old, ok := jsonInt64(row["asset_id"]); ok {
				if replacement, exists := mapping[old]; exists {
					row["asset_id"] = replacement
				}
			}
		}
		out[table], _ = json.Marshal(rows)
	}
	for _, table := range []string{"exploration_nodes", "findings"} {
		rows, err := decodeArchiveRows(tables[table])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			key := "asset_ids"
			container := row
			if table == "exploration_nodes" {
				payload, ok := row["payload"].(map[string]any)
				if !ok {
					continue
				}
				container = payload
			}
			if values, ok := container[key].([]any); ok {
				for i, value := range values {
					if old, ok := jsonInt64(value); ok {
						if replacement, exists := mapping[old]; exists {
							values[i] = replacement
						}
					}
				}
				container[key] = values
			}
		}
		out[table], _ = json.Marshal(rows)
	}
	return out, nil
}

func restoreTaskRelations(tx *sql.Tx, taskID int64, raw json.RawMessage) ([]string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	for _, row := range rows {
		sourceID, ok := jsonInt64(row["source_task_id"])
		if !ok {
			warnings = append(warnings, fmt.Sprintf("来源任务 %d 不可用，继承关系已跳过", sourceID))
			continue
		}
		alive, err := liveTaskExists(tx, sourceID)
		if err != nil {
			return nil, err
		}
		if !alive {
			warnings = append(warnings, fmt.Sprintf("来源任务 %d 不可用，继承关系已跳过", sourceID))
			continue
		}
		created, _ := row["created_at"].(string)
		if _, err := tx.Exec(`INSERT INTO task_relations(task_id,source_task_id,created_at) VALUES($1,$2,COALESCE($3::timestamptz,now())) ON CONFLICT DO NOTHING`, taskID, sourceID, nilIfEmptyString(created)); err != nil {
			return nil, err
		}
	}
	return warnings, nil
}

// restoreTaskScopes 是兼容旧调用的入口：从归档行推断统一 task_id，混装即拒绝。
func restoreTaskScopes(tx *sql.Tx, raw json.RawMessage) ([]string, error) {
	return restoreTaskScopesForTask(tx, 0, raw)
}

// restoreTaskScopesForTask 逐行核验并绑定当前恢复任务的 task_id 后再整批插入：
// 整行 json_populate_recordset 不再信任归档自带的 task_id，跨任务/混装范围行
// 一律拒绝，防止恢复时把范围写到别的任务上。
func restoreTaskScopesForTask(tx *sql.Tx, expectedTaskID int64, raw json.RawMessage) ([]string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	kept := make([]map[string]any, 0, len(rows))
	boundTaskID := expectedTaskID
	for _, row := range rows {
		if rawTaskID, present := row["task_id"]; present && rawTaskID != nil {
			archivedTaskID, ok := jsonInt64(rawTaskID)
			if !ok || archivedTaskID <= 0 {
				return nil, fmt.Errorf("归档 task_scope 行 task_id=%v 非法，拒绝恢复", rawTaskID)
			}
			if boundTaskID > 0 && archivedTaskID != boundTaskID {
				return nil, fmt.Errorf("归档 task_scope 行 task_id=%d 与恢复任务 %d 不匹配，拒绝恢复", archivedTaskID, boundTaskID)
			}
			boundTaskID = archivedTaskID
		}
		if companyID, ok := jsonInt64(row["company_id"]); ok && companyID > 0 {
			exists, err := rowExists(tx, "companies", companyID)
			if err != nil {
				return nil, err
			}
			if !exists {
				warnings = append(warnings, fmt.Sprintf("企业 %d 已删除，关联范围已跳过", companyID))
				continue
			}
		}
		row["task_id"] = boundTaskID
		kept = append(kept, row)
	}
	if len(kept) == 0 {
		return warnings, nil
	}
	encoded, _ := json.Marshal(kept)
	_, err = tx.Exec(`INSERT INTO task_scope SELECT * FROM json_populate_recordset(NULL::task_scope,$1::json) ON CONFLICT DO NOTHING`, string(encoded))
	return warnings, err
}

// restoreTaskLLMProfiles 是兼容旧调用的入口：从归档行推断统一的 task_id。
func restoreTaskLLMProfiles(tx *sql.Tx, raw json.RawMessage) ([]string, error) {
	return restoreTaskLLMProfilesForTask(tx, 0, raw)
}

// restoreTaskLLMProfilesForTask 逐行核验并绑定当前恢复任务的 task_id 后再插入：
// 归档里混入其它任务的配置链项一律拒绝，不按行自带的 task_id 写到别的任务上。
func restoreTaskLLMProfilesForTask(tx *sql.Tx, expectedTaskID int64, raw json.RawMessage) ([]string, error) {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	position := 0
	boundTaskID := expectedTaskID
	for _, row := range rows {
		if rawTaskID, present := row["task_id"]; present && rawTaskID != nil {
			archivedTaskID, ok := jsonInt64(rawTaskID)
			if !ok || archivedTaskID <= 0 {
				return nil, fmt.Errorf("归档 task_llm_profiles 行 task_id=%v 非法，拒绝恢复", rawTaskID)
			}
			if boundTaskID > 0 && archivedTaskID != boundTaskID {
				return nil, fmt.Errorf("归档 task_llm_profiles 行 task_id=%d 与恢复任务 %d 不匹配，拒绝恢复", archivedTaskID, boundTaskID)
			}
			boundTaskID = archivedTaskID
		}
		if boundTaskID <= 0 {
			return nil, fmt.Errorf("归档 task_llm_profiles 行缺少可绑定的 task_id，拒绝恢复")
		}
		profileID, ok := jsonInt64(row["profile_id"])
		if !ok {
			warnings = append(warnings, fmt.Sprintf("LLM 配置 %d 已删除，配置链项已跳过", profileID))
			continue
		}
		exists, err := rowExists(tx, "llm_profiles", profileID)
		if err != nil {
			return nil, err
		}
		if !exists {
			warnings = append(warnings, fmt.Sprintf("LLM 配置 %d 已删除，配置链项已跳过", profileID))
			continue
		}
		status, _ := row["status"].(string)
		lastError, _ := row["last_error"].(string)
		exhaustedAt, _ := row["exhausted_at"].(string)
		createdAt, _ := row["created_at"].(string)
		updatedAt, _ := row["updated_at"].(string)
		if _, err := tx.Exec(`INSERT INTO task_llm_profiles(task_id,profile_id,position,status,last_error,exhausted_at,created_at,updated_at)
	VALUES($1,$2,$3,$4,NULLIF($5,''),$6::timestamptz,COALESCE($7::timestamptz,now()),COALESCE($8::timestamptz,now()))
	ON CONFLICT DO NOTHING`, boundTaskID, profileID, position, status, lastError,
			nilIfEmptyString(exhaustedAt), nilIfEmptyString(createdAt), nilIfEmptyString(updatedAt)); err != nil {
			return nil, err
		}
		position++
	}
	return warnings, nil
}

// restoreInterceptRows 是兼容旧调用的入口：从归档行推断统一的文本 task_id。
func restoreInterceptRows(tx *sql.Tx, raw json.RawMessage) error {
	return restoreInterceptRowsForTask(tx, 0, raw)
}

// restoreInterceptRowsForTask 恢复审批行时逐行核验 task_id 并绑定当前恢复任务，
// 防止归档里混入其它任务的审批行。
func restoreInterceptRowsForTask(tx *sql.Tx, expectedTaskID int64, raw json.RawMessage) error {
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		return err
	}
	boundTaskID := ""
	if expectedTaskID > 0 {
		boundTaskID = strconv.FormatInt(expectedTaskID, 10)
	}
	for _, row := range rows {
		if expectedTaskID > 0 {
			// 生产恢复：归档行若自带 task_id，必须是当前恢复任务 id；缺列则补当前 id。
			if rawTaskID, present := row["task_id"]; present && rawTaskID != nil {
				archivedTaskID, ok := jsonInt64(rawTaskID)
				if !ok || archivedTaskID != expectedTaskID {
					return fmt.Errorf("归档 intercept_pending 行 task_id=%v 与恢复任务 %d 不匹配，拒绝恢复", rawTaskID, expectedTaskID)
				}
			}
			row["task_id"] = boundTaskID
		} else {
			// 兼容旧调用：推断归档内统一的 task_id（允许历史文本形态），混装即拒绝。
			if rawTaskID, present := row["task_id"]; present && rawTaskID != nil {
				textID := fmt.Sprint(rawTaskID)
				if n, ok := jsonInt64(rawTaskID); ok {
					textID = strconv.FormatInt(n, 10)
				}
				if boundTaskID != "" && textID != boundTaskID {
					return fmt.Errorf("归档 intercept_pending 行 task_id=%s 与 %s 不一致，拒绝恢复", textID, boundTaskID)
				}
				boundTaskID = textID
			}
			if boundTaskID == "" {
				return fmt.Errorf("归档 intercept_pending 行缺少可绑定的 task_id，拒绝恢复")
			}
			row["task_id"] = boundTaskID
		}
		// Archives predating approval snapshots lack this NOT NULL column.
		if source, _ := row["decision_source"].(string); source == "" {
			source = "unknown"
			if row["rule_id"] != nil {
				source = "rule"
			} else if reason, _ := row["reason"].(string); strings.HasPrefix(reason, "[模型]") {
				source = "model"
			}
			row["decision_source"] = source
		}
		if status, _ := row["status"].(string); status == "pending" {
			row["status"] = "timeout"
			row["reason"] = "任务归档期间审批已超时"
			row["decided_at"] = time.Now().UTC()
			if audit, ok := row["audit"].(map[string]any); ok {
				audit["effective_action"] = "deny"
				audit["decision_reason"] = "任务归档期间审批已超时"
				audit["execution_status"] = "not_executed"
			}
		} else if audit, ok := row["audit"].(map[string]any); ok && audit["execution_status"] == "awaiting_result" {
			// An archived run cannot resume its former result callback.
			audit["execution_status"] = "unknown"
		}
	}
	if len(rows) == 0 {
		return nil
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	if encoded, err = CleanJSONB(encoded); err != nil {
		return fmt.Errorf("恢复审批行清洗失败: %w", err)
	}
	_, err = tx.Exec(`INSERT INTO intercept_pending SELECT * FROM json_populate_recordset(NULL::intercept_pending,$1::json)`, string(encoded))
	return err
}

func liveTaskExists(tx *sql.Tx, id int64) (bool, error) {
	var exists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, id).Scan(&exists); err != nil {
		return false, fmt.Errorf("检查存活任务 %d 失败: %w", id, err)
	}
	return exists, nil
}

func nilIfEmptyString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

// CompleteTaskArchiveRestore removes compact metadata after every external
// component has been verified and the package has been consumed.
func (d *DB) CompleteTaskArchiveRestore(archiveID int64) error {
	res, err := d.Exec(`DELETE FROM task_archives archive USING tasks task
WHERE archive.id=$1 AND archive.task_id=task.id AND task.deleted_at IS NULL AND task.archived_at IS NULL`, archiveID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("检查任务归档清理影响行数: %w", err)
	}
	if n != 1 {
		return ErrTaskArchiveState
	}
	return nil
}

// DeleteTaskArchiveStub permanently removes the cold task after its package has
// been staged for deletion. Dependency protection is rechecked transactionally.
func (d *DB) DeleteTaskArchiveStub(archiveID int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := coordinateWithSchemaMigration(tx); err != nil {
		return err
	}
	taskID, expID, state, err := lockArchiveAndTaskTx(tx, archiveID)
	if err != nil {
		return err
	}
	if state != Deleting {
		return ErrTaskArchiveState
	}
	var dependent int64
	err = tx.QueryRow(`SELECT task_id FROM task_archives WHERE id<>$1 AND $2=ANY(source_task_ids) LIMIT 1`, archiveID, taskID).Scan(&dependent)
	if err == nil {
		return fmt.Errorf("%w: task %d", ErrTaskArchiveDeleteBlocked, dependent)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tasks WHERE id=$1 AND archived_at IS NOT NULL`, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM explorations WHERE id=$1`, expID); err != nil {
		return err
	}
	return tx.Commit()
}

// ArchivedAggregateStats returns compact summaries used by global dashboards so
// cold data does not disappear from historical totals.
func (d *DB) ArchivedAggregateStats() ([]json.RawMessage, error) {
	rows, err := d.Query(`SELECT archive.aggregate_stats
FROM task_archives archive
JOIN tasks task ON task.id=archive.task_id
WHERE task.archived_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []json.RawMessage
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, rows.Err()
}
