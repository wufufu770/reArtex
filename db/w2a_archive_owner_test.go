package db

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// W2A-P1-4：归档恢复必须逐行校验归属并绑定到当前恢复任务；混装/缺列/非法值
// 一律拒绝整单恢复，合法归档恢复后所有行归属均为当前任务。

type archiveOwnerTaskRows struct {
	assetID         int64
	nodeID          int64
	beginNodeID     int64
	parentFindingID int64
	childFindingID  int64
	sessionKey      string
	requestID       string
	constraintID    int64
	activityID      int64
	linkAssetID     int64
	llmRecordID     int64
	llmUsageID      int64
	skillUsageID    int64
	toolUsageID     int64
}

func populateArchiveOwnerTaskRows(t *testing.T, d *DB, task *Task, tag string) archiveOwnerTaskRows {
	t.Helper()
	assetID, err := d.Assets().UpsertRootDomain(UpsertRootDomainReq{
		Domain: fmt.Sprintf("w2a-owner-%s-%d.example", tag, task.ID), TaskID: task.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := d.Exploration(task.ExplorationID)
	nodeID, err := store.AddNode(KindFact, map[string]any{
		"summary": "w2a owner fact " + tag, "asset_ids": []int64{assetID},
	}, 1, "confirmed", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Anchor(nodeID, assetID); err != nil {
		t.Fatal(err)
	}
	var beginNodeID int64
	if err := d.QueryRow(`SELECT min(id) FROM exploration_nodes WHERE exploration_id=$1 AND id<>$2`, task.ExplorationID, nodeID).Scan(&beginNodeID); err != nil {
		t.Fatal(err)
	}
	if beginNodeID == 0 {
		beginNodeID, err = store.AddNode(KindBegin, map[string]any{"summary": "w2a begin"}, 0, "open", "worker", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec(`INSERT INTO exploration_edges(exploration_id,src_id,dst_id,rel) VALUES($1,$2,$3,'spawns')`,
		task.ExplorationID, beginNodeID, nodeID); err != nil {
		t.Fatal(err)
	}
	var constraintID int64
	if err := d.QueryRow(`INSERT INTO task_constraints(exploration_id,kind,text) VALUES($1,'allow',$2) RETURNING id`,
		task.ExplorationID, "w2a constraint "+tag).Scan(&constraintID); err != nil {
		t.Fatal(err)
	}
	var activityID int64
	if err := d.QueryRow(`INSERT INTO activity(exploration_id,node_id,worker,kind,summary) VALUES($1,$2,'worker','test','w2a activity') RETURNING id`,
		task.ExplorationID, nodeID).Scan(&activityID); err != nil {
		t.Fatal(err)
	}
	sessionKey := fmt.Sprintf("w2a-owner-session-%s-%d", tag, task.ID)
	if _, err := d.Exec(`INSERT INTO side_question_sessions(session_key,task_id,exploration_id,intent_id,run_id,version,snapshot)
 VALUES($1,$2,$3,$4,1,1,'{}')`, sessionKey, task.ID, task.ExplorationID, nodeID); err != nil {
		t.Fatal(err)
	}
	requestID := sessionKey + "-req"
	if _, err := d.Exec(`INSERT INTO side_question_requests(id,session_key,generation,client_id,question,status,model,snapshot_at)
 VALUES($1,$2,1,'client','question','completed','{}',now())`, requestID, sessionKey); err != nil {
		t.Fatal(err)
	}
	// UpsertRootDomain 的 asset 触发器已同步 task_asset_links，这里补 source_node_id。
	res, err := d.Exec(`UPDATE task_asset_links SET source_node_id=$3 WHERE task_id=$1 AND asset_id=$2`,
		task.ID, assetID, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("task_asset_links 同步行 n=%d err=%v", n, err)
	}
	parentFindingID, err := d.AddFinding(task.ID, nodeID, "w2a-vuln-"+tag, "parent", "high", "summary", "evidence", "worker", []int64{assetID})
	if err != nil {
		t.Fatal(err)
	}
	var childFindingID int64
	if err := d.QueryRow(`INSERT INTO findings(task_id,node_id,parent_finding_id,summary,asset_ids)
 VALUES($1,$2,$3,'child','[]') RETURNING id`, task.ID, nodeID, parentFindingID).Scan(&childFindingID); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertLLMRecord(&LLMRecord{TaskID: fmt.Sprint(task.ID), Model: "w2a-model", Status: "ok"}); err != nil {
		t.Fatal(err)
	}
	var llmRecordID int64
	if err := d.QueryRow(`SELECT max(id) FROM llm_records WHERE task_id=$1`, fmt.Sprint(task.ID)).Scan(&llmRecordID); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertLLMUsage(&LLMUsage{TaskID: fmt.Sprint(task.ID), ExplorationID: task.ExplorationID, Model: "w2a-model"}); err != nil {
		t.Fatal(err)
	}
	var llmUsageID, skillUsageID, toolUsageID int64
	if err := d.QueryRow(`SELECT max(id) FROM llm_usage WHERE task_id=$1`, fmt.Sprint(task.ID)).Scan(&llmUsageID); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertSkillUsage(&SkillUsage{Skill: "w2a-skill-" + tag, TaskID: task.ID, ExplorationID: task.ExplorationID, Found: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT max(id) FROM skill_usage WHERE task_id=$1`, task.ID).Scan(&skillUsageID); err != nil {
		t.Fatal(err)
	}
	if err := d.InsertToolUsage(&ToolUsage{ToolKey: "w2a-tool-" + tag, TaskID: task.ID, ExplorationID: task.ExplorationID}); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT max(id) FROM tool_usage WHERE task_id=$1`, task.ID).Scan(&toolUsageID); err != nil {
		t.Fatal(err)
	}
	return archiveOwnerTaskRows{
		assetID: assetID, nodeID: nodeID, beginNodeID: beginNodeID,
		parentFindingID: parentFindingID, childFindingID: childFindingID,
		sessionKey: sessionKey, requestID: requestID,
		constraintID: constraintID, activityID: activityID, linkAssetID: assetID,
		llmRecordID: llmRecordID, llmUsageID: llmUsageID, skillUsageID: skillUsageID, toolUsageID: toolUsageID,
	}
}

type archiveOwnerFixture struct {
	d             *DB
	task          *Task
	foreignTask   *Task
	archiveID     int64
	snapshot      *TaskArchiveSnapshot
	foreignTables map[string]json.RawMessage
	rows          archiveOwnerTaskRows
	foreignRows   archiveOwnerTaskRows
}

func newArchiveOwnerFixture(t *testing.T, d *DB) *archiveOwnerFixture {
	t.Helper()
	stamp := time.Now().UnixNano()
	task, err := d.CreateTaskWithOptions(fmt.Sprintf("w2a owner %d", stamp), "w2a goal",
		TaskCreateOptions{Name: fmt.Sprintf("w2a-owner-%d", stamp)})
	if err != nil {
		t.Fatal(err)
	}
	foreignTask, err := d.CreateTaskWithOptions(fmt.Sprintf("w2a foreign %d", stamp), "w2a foreign goal",
		TaskCreateOptions{Name: fmt.Sprintf("w2a-foreign-%d", stamp)})
	if err != nil {
		t.Fatal(err)
	}
	rows := populateArchiveOwnerTaskRows(t, d, task, fmt.Sprintf("t%d", stamp))
	foreignRows := populateArchiveOwnerTaskRows(t, d, foreignTask, fmt.Sprintf("f%d", stamp))
	foreignSnapshot, err := d.SnapshotTaskArchive(foreignTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	archive, err := d.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE task_archives SET state=$2 WHERE id=$1`, archive.ID, Archiving); err != nil {
		t.Fatal(err)
	}
	snapshot, err := d.SnapshotTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CompleteTaskArchive(archive.ID, snapshot, "/tmp/w2a-owner-test.tar.zst", "w2a", 100, 50); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE task_archives SET state=$2 WHERE id=$1`, archive.ID, Restoring); err != nil {
		t.Fatal(err)
	}
	fx := &archiveOwnerFixture{
		d: d, task: task, foreignTask: foreignTask, archiveID: archive.ID,
		snapshot: snapshot, foreignTables: foreignSnapshot.Tables,
		rows: rows, foreignRows: foreignRows,
	}
	t.Cleanup(func() {
		purgeArchiveOwnerFixtureRows(t, d, fx)
		_, _ = d.Exec(`DELETE FROM task_archives WHERE id=$1`, archive.ID)
		_, _ = d.Exec(`DELETE FROM tasks WHERE id IN ($1,$2)`, task.ID, foreignTask.ID)
		_, _ = d.Exec(`DELETE FROM explorations WHERE id IN ($1,$2)`, task.ExplorationID, foreignTask.ExplorationID)
		_, _ = d.Exec(`DELETE FROM assets WHERE id IN ($1,$2)`, rows.assetID, foreignRows.assetID)
	})
	return fx
}

// purgeArchiveOwnerFixtureRows resets the fixture to its archived-stub state
// and clears any rows a failing (unfixed) restore may have committed, keeping
// subtests independent.
func purgeArchiveOwnerFixtureRows(t *testing.T, d *DB, fx *archiveOwnerFixture) {
	t.Helper()
	t1, t2 := fx.task.ID, fx.foreignTask.ID
	e1, e2 := fx.task.ExplorationID, fx.foreignTask.ExplorationID
	a1, a2 := fx.rows.assetID, fx.foreignRows.assetID
	s1, s2 := fmt.Sprint(t1), fmt.Sprint(t2)
	statements := []struct {
		query string
		args  []any
	}{
		{`DELETE FROM side_question_requests r USING side_question_sessions s WHERE r.session_key=s.session_key AND s.task_id IN ($1,$2)`, []any{t1, t2}},
		{`DELETE FROM side_question_sessions WHERE task_id IN ($1,$2)`, []any{t1, t2}},
		{`DELETE FROM findings WHERE task_id IN ($1,$2) OR node_id IN (SELECT id FROM exploration_nodes WHERE exploration_id IN ($3,$4))`, []any{t1, t2, e1, e2}},
		{`DELETE FROM activity WHERE exploration_id IN ($1,$2)`, []any{e1, e2}},
		{`DELETE FROM task_constraints WHERE exploration_id IN ($1,$2)`, []any{e1, e2}},
		{`DELETE FROM task_asset_links WHERE task_id IN ($1,$2)`, []any{t1, t2}},
		{`DELETE FROM exploration_anchors WHERE node_id IN (SELECT id FROM exploration_nodes WHERE exploration_id IN ($1,$2))`, []any{e1, e2}},
		{`DELETE FROM exploration_edges WHERE exploration_id IN ($1,$2)`, []any{e1, e2}},
		{`DELETE FROM exploration_nodes WHERE exploration_id IN ($1,$2)`, []any{e1, e2}},
		{`DELETE FROM llm_records WHERE task_id IN ($1,$2)`, []any{s1, s2}},
		{`DELETE FROM llm_usage WHERE task_id IN ($1,$2) OR exploration_id IN ($3,$4)`, []any{s1, s2, e1, e2}},
		{`DELETE FROM skill_usage WHERE task_id IN ($1,$2) OR exploration_id IN ($3,$4)`, []any{t1, t2, e1, e2}},
		{`DELETE FROM tool_usage WHERE task_id IN ($1,$2) OR exploration_id IN ($3,$4)`, []any{t1, t2, e1, e2}},
		{`UPDATE task_archives SET state=$2,phase='database_restored',warnings='[]' WHERE id=$1`, []any{fx.archiveID, Restoring}},
		{`UPDATE tasks SET deleted_at=now(),archived_at=now() WHERE id=$1`, []any{t1}},
		{`UPDATE explorations SET description='',goal='',status='open' WHERE id=$1`, []any{e1}},
		{`UPDATE assets SET task_ids='{}' WHERE id IN ($1,$2)`, []any{a1, a2}},
	}
	for _, stmt := range statements {
		if _, err := d.Exec(stmt.query, stmt.args...); err != nil {
			t.Errorf("清理归档归属测试行失败: %v", err)
		}
	}
}

func cloneArchiveOwnerTables(tables map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(tables))
	for name, raw := range tables {
		out[name] = append(json.RawMessage(nil), raw...)
	}
	return out
}

func archiveOwnerTableRows(t *testing.T, raw json.RawMessage) []map[string]any {
	t.Helper()
	rows, err := decodeArchiveRows(raw)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func appendForeignArchiveRow(t *testing.T, tables map[string]json.RawMessage, name string) {
	t.Helper()
	foreign := archiveOwnerTableRows(t, tables["__foreign__"+name])
	if len(foreign) == 0 {
		t.Fatalf("foreign table %s has no fixture rows", name)
	}
	rows := archiveOwnerTableRows(t, tables[name])
	rows = append(rows, foreign[0])
	encoded, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	tables[name] = encoded
}

func assertArchiveOwnerRejected(t *testing.T, fx *archiveOwnerFixture, tables map[string]json.RawMessage, llmStream []byte, label string) {
	t.Helper()
	purgeArchiveOwnerFixtureRows(t, fx.d, fx)
	snapshot := *fx.snapshot
	snapshot.Tables = tables
	var err error
	if llmStream != nil {
		snapshot.StreamedTables = map[string]string{"llm_records": TaskArchiveLLMRecordsPath}
		snapshot.DataCounts["llm_records"] = int64(bytes.Count(llmStream, []byte("\n")))
		_, err = fx.d.RestoreTaskArchiveWithLLMRecords(fx.archiveID, &snapshot, 0, bytes.NewReader(llmStream))
	} else {
		_, err = fx.d.RestoreTaskArchive(fx.archiveID, &snapshot, 0)
	}
	var state string
	if err := fx.d.QueryRow(`SELECT state FROM task_archives WHERE id=$1`, fx.archiveID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if err == nil {
		t.Fatalf("%s: 混装/非法归档必须拒绝整单恢复（archive state=%q）", label, state)
	}
	if state != Restoring {
		t.Fatalf("%s: 拒绝后 archive state=%q, want %q (err=%v)", label, state, Restoring, err)
	}
	var nodeCount int
	if err := fx.d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1`, fx.task.ExplorationID).Scan(&nodeCount); err != nil {
		t.Fatal(err)
	}
	if nodeCount != 0 {
		t.Fatalf("%s: 拒绝恢复后残留节点 %d 行", label, nodeCount)
	}
}

func TestArchiveOwnerMixedRowsRejected(t *testing.T) {
	d, _, _ := testSetup(t)
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureLLMRecordsTable(); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	fx := newArchiveOwnerFixture(t, d)

	tables := []string{
		"exploration_nodes", "exploration_edges", "exploration_anchors", "task_constraints", "activity",
		"side_question_sessions", "side_question_requests", "task_asset_links", "findings",
		"llm_records", "llm_usage", "skill_usage", "tool_usage",
	}
	for _, table := range tables {
		t.Run("混装/"+table, func(t *testing.T) {
			copied := cloneArchiveOwnerTables(fx.snapshot.Tables)
			copied["__foreign__"+table] = fx.foreignTables[table]
			appendForeignArchiveRow(t, copied, table)
			delete(copied, "__foreign__"+table)
			assertArchiveOwnerRejected(t, fx, copied, nil, table)
		})
	}

	t.Run("流式llm_records混装", func(t *testing.T) {
		local := archiveOwnerTableRows(t, fx.snapshot.Tables["llm_records"])
		foreign := archiveOwnerTableRows(t, fx.foreignTables["llm_records"])
		localRaw, _ := json.Marshal(local[0])
		foreignRaw, _ := json.Marshal(foreign[0])
		var stream bytes.Buffer
		stream.Write(localRaw)
		stream.WriteByte('\n')
		stream.Write(foreignRaw)
		stream.WriteByte('\n')
		copied := cloneArchiveOwnerTables(fx.snapshot.Tables)
		assertArchiveOwnerRejected(t, fx, copied, stream.Bytes(), "streamed llm_records")
	})

	t.Run("资产task_ids混入其它任务", func(t *testing.T) {
		purgeArchiveOwnerFixtureRows(t, fx.d, fx)
		copied := cloneArchiveOwnerTables(fx.snapshot.Tables)
		assetRows := archiveOwnerTableRows(t, copied["assets"])
		assetRows[0]["task_ids"] = []int64{fx.task.ID, fx.foreignTask.ID}
		encoded, _ := json.Marshal(assetRows)
		copied["assets"] = encoded
		if _, err := fx.d.RestoreTaskArchive(fx.archiveID, &TaskArchiveSnapshot{
			FormatVersion: fx.snapshot.FormatVersion, TaskID: fx.task.ID, ExplorationID: fx.task.ExplorationID,
			Tables: copied, DataCounts: map[string]int64{}, AggregateStats: map[string]any{},
		}, 0); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := fx.d.QueryRow(`SELECT task_ids::text FROM assets WHERE id=$1`, fx.rows.assetID).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("{%d}", fx.task.ID); raw != want {
			t.Fatalf("恢复后资产 task_ids=%s，只应属于当前任务 %s", raw, want)
		}
		// 复原归档态，供后续用例继续使用同一 fixture。
		purgeArchiveOwnerFixtureRows(t, fx.d, fx)
	})
}

func TestArchiveOwnerMissingOrInvalidColumnsRejected(t *testing.T) {
	d, _, _ := testSetup(t)
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureLLMRecordsTable(); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	fx := newArchiveOwnerFixture(t, d)

	mutators := []struct {
		name   string
		table  string
		mutate func(row map[string]any, fx *archiveOwnerFixture)
		index  int
	}{
		{"缺exploration_id/nodes", "exploration_nodes", func(row map[string]any, fx *archiveOwnerFixture) { delete(row, "exploration_id") }, 0},
		{"非法exploration_id/edges", "exploration_edges", func(row map[string]any, fx *archiveOwnerFixture) {
			row["exploration_id"] = fx.foreignTask.ExplorationID
		}, 0},
		{"缺task_id/sessions", "side_question_sessions", func(row map[string]any, fx *archiveOwnerFixture) { delete(row, "task_id") }, 0},
		{"缺task_id/links", "task_asset_links", func(row map[string]any, fx *archiveOwnerFixture) { delete(row, "task_id") }, 0},
		{"缺task_id/findings", "findings", func(row map[string]any, fx *archiveOwnerFixture) { delete(row, "task_id") }, 0},
		{"缺task_id/llm_records", "llm_records", func(row map[string]any, fx *archiveOwnerFixture) { delete(row, "task_id") }, 0},
		{"非法文本task_id/llm_records", "llm_records", func(row map[string]any, fx *archiveOwnerFixture) { row["task_id"] = fmt.Sprint(fx.foreignTask.ID) }, 0},
		{"双归属列缺失/llm_usage", "llm_usage", func(row map[string]any, fx *archiveOwnerFixture) {
			delete(row, "task_id")
			delete(row, "exploration_id")
		}, 0},
		{"非法task_id/llm_usage", "llm_usage", func(row map[string]any, fx *archiveOwnerFixture) { row["task_id"] = fmt.Sprint(fx.foreignTask.ID) }, 0},
		{"非法task_id/skill_usage", "skill_usage", func(row map[string]any, fx *archiveOwnerFixture) { row["task_id"] = fx.foreignTask.ID }, 0},
		{"非法探索ID/tool_usage", "tool_usage", func(row map[string]any, fx *archiveOwnerFixture) {
			row["exploration_id"] = fx.foreignTask.ExplorationID
		}, 0},
		{"间接node_id属外来任务/edges", "exploration_edges", func(row map[string]any, fx *archiveOwnerFixture) { row["dst_id"] = fx.foreignRows.nodeID }, 0},
		{"间接node_id属外来任务/anchors", "exploration_anchors", func(row map[string]any, fx *archiveOwnerFixture) { row["node_id"] = fx.foreignRows.nodeID }, 0},
		{"间接asset_id属外来任务/anchors", "exploration_anchors", func(row map[string]any, fx *archiveOwnerFixture) { row["asset_id"] = fx.foreignRows.assetID }, 0},
		{"间接node_id属外来任务/activity", "activity", func(row map[string]any, fx *archiveOwnerFixture) { row["node_id"] = fx.foreignRows.nodeID }, 0},
		{"间接intent_id属外来任务/sessions", "side_question_sessions", func(row map[string]any, fx *archiveOwnerFixture) { row["intent_id"] = fx.foreignRows.nodeID }, 0},
		{"间接session_key属外来任务/requests", "side_question_requests", func(row map[string]any, fx *archiveOwnerFixture) { row["session_key"] = fx.foreignRows.sessionKey }, 0},
		{"间接source_node_id属外来任务/links", "task_asset_links", func(row map[string]any, fx *archiveOwnerFixture) { row["source_node_id"] = fx.foreignRows.nodeID }, 0},
		{"间接node_id属外来任务/findings", "findings", func(row map[string]any, fx *archiveOwnerFixture) { row["node_id"] = fx.foreignRows.nodeID }, 0},
		{"间接parent_finding_id属外来任务/findings", "findings", func(row map[string]any, fx *archiveOwnerFixture) {
			row["parent_finding_id"] = fx.foreignRows.parentFindingID
		}, 1},
		{"间接asset_ids属外来任务/findings", "findings", func(row map[string]any, fx *archiveOwnerFixture) {
			if row["parent_finding_id"] == nil {
				row["asset_ids"] = []int64{fx.foreignRows.assetID}
			}
		}, 0},
		{"间接payload.asset_ids属外来任务/nodes", "exploration_nodes", func(row map[string]any, fx *archiveOwnerFixture) {
			if payload, ok := row["payload"].(map[string]any); ok {
				payload["asset_ids"] = []int64{fx.foreignRows.assetID}
			}
		}, 0},
	}
	for _, tc := range mutators {
		t.Run(tc.name, func(t *testing.T) {
			copied := cloneArchiveOwnerTables(fx.snapshot.Tables)
			rows := archiveOwnerTableRows(t, copied[tc.table])
			tc.mutate(rows[tc.index], fx)
			encoded, err := json.Marshal(rows)
			if err != nil {
				t.Fatal(err)
			}
			copied[tc.table] = encoded
			assertArchiveOwnerRejected(t, fx, copied, nil, tc.name)
		})
	}
}

func TestArchiveValidOwnerRowsBoundToTask(t *testing.T) {
	d, _, _ := testSetup(t)
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureLLMRecordsTable(); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	fx := newArchiveOwnerFixture(t, d)
	if _, err := fx.d.RestoreTaskArchive(fx.archiveID, fx.snapshot, 0); err != nil {
		t.Fatalf("合法归档恢复失败: %v", err)
	}

	// 仅核查本夹具插入并由归档恢复的行（共享派生库可能含其它任务的存量行）。
	direct := []struct {
		table    string
		column   string
		want     int64
		text     bool
		pkColumn string
		pkValue  any
	}{
		{"exploration_nodes", "exploration_id", fx.task.ExplorationID, false, "id", fx.rows.nodeID},
		{"exploration_edges", "exploration_id", fx.task.ExplorationID, false, "src_id", fx.rows.beginNodeID},
		{"task_constraints", "exploration_id", fx.task.ExplorationID, false, "id", fx.rows.constraintID},
		{"activity", "exploration_id", fx.task.ExplorationID, false, "id", fx.rows.activityID},
		{"side_question_sessions", "task_id", fx.task.ID, false, "session_key", fx.rows.sessionKey},
		{"side_question_sessions", "exploration_id", fx.task.ExplorationID, false, "session_key", fx.rows.sessionKey},
		{"task_asset_links", "task_id", fx.task.ID, false, "asset_id", fx.rows.linkAssetID},
		{"findings", "task_id", fx.task.ID, false, "id", fx.rows.childFindingID},
		{"llm_records", "task_id", fx.task.ID, true, "id", fx.rows.llmRecordID},
		{"llm_usage", "task_id", fx.task.ID, true, "id", fx.rows.llmUsageID},
		{"skill_usage", "task_id", fx.task.ID, false, "id", fx.rows.skillUsageID},
		{"tool_usage", "task_id", fx.task.ID, false, "id", fx.rows.toolUsageID},
	}
	for _, item := range direct {
		var bad int
		want := fmt.Sprint(item.want)
		if item.text {
			err := fx.d.QueryRow(`SELECT count(*) FROM `+item.table+` WHERE `+item.pkColumn+`=$1 AND COALESCE(`+item.column+`,'')<>$2`, item.pkValue, want).Scan(&bad)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			err := fx.d.QueryRow(`SELECT count(*) FROM `+item.table+` WHERE `+item.pkColumn+`=$1 AND COALESCE(`+item.column+`,0)<>$2`, item.pkValue, item.want).Scan(&bad)
			if err != nil {
				t.Fatal(err)
			}
		}
		if bad != 0 {
			t.Fatalf("%s.%s 有 %d 行未绑定当前任务/探索", item.table, item.column, bad)
		}
	}
	var badIndirect int
	if err := fx.d.QueryRow(`SELECT count(*) FROM side_question_requests r
 LEFT JOIN side_question_sessions s ON s.session_key=r.session_key
 WHERE r.id=$3 AND (s.task_id IS DISTINCT FROM $1 OR s.exploration_id IS DISTINCT FROM $2)`, fx.task.ID, fx.task.ExplorationID, fx.rows.requestID).Scan(&badIndirect); err != nil {
		t.Fatal(err)
	}
	if badIndirect != 0 {
		t.Fatalf("side_question_requests 有 %d 行未绑定当前任务的 session", badIndirect)
	}
	if err := fx.d.QueryRow(`SELECT count(*) FROM exploration_anchors a
 LEFT JOIN exploration_nodes n ON n.id=a.node_id
 WHERE a.node_id=$3 AND (n.exploration_id IS DISTINCT FROM $1 OR a.asset_id<>$2)`, fx.task.ExplorationID, fx.rows.assetID, fx.rows.nodeID).Scan(&badIndirect); err != nil {
		t.Fatal(err)
	}
	if badIndirect != 0 {
		t.Fatalf("exploration_anchors 有 %d 行未绑定当前任务节点/资产", badIndirect)
	}
	var childParent int64
	if err := fx.d.QueryRow(`SELECT COALESCE(parent_finding_id,0) FROM findings WHERE id=$1`, fx.rows.childFindingID).Scan(&childParent); err != nil {
		t.Fatal(err)
	}
	if childParent != fx.rows.parentFindingID {
		t.Fatalf("parent_finding_id=%d, want %d", childParent, fx.rows.parentFindingID)
	}
	var taskIDs string
	if err := fx.d.QueryRow(`SELECT task_ids::text FROM assets WHERE id=$1`, fx.rows.assetID).Scan(&taskIDs); err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("{%d}", fx.task.ID); taskIDs != want {
		t.Fatalf("恢复资产 task_ids=%s, want %s", taskIDs, want)
	}
	var nodeCount int
	if err := fx.d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1`, fx.task.ExplorationID).Scan(&nodeCount); err != nil {
		t.Fatal(err)
	}
	if nodeCount < 2 {
		t.Fatalf("恢复后节点数=%d", nodeCount)
	}
	if strings.Contains(taskIDs, fmt.Sprint(fx.foreignTask.ID)) {
		t.Fatal("恢复资产带入了外来任务 ID")
	}
}
