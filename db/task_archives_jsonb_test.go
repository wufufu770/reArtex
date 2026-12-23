package db

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// archiveJSONBFixture builds a Restoring archive for a live task plus a
// snapshot whose row payloads are re-insertable: the exploration node and the
// side-question session are removed from the hot store (the restore puts them
// back by primary key), and manifest rows get NULs injected to simulate an
// archive that carries bytes PostgreSQL jsonb refuses.
type archiveJSONBFixture struct {
	task       *Task
	archiveID  int64
	snapshot   *TaskArchiveSnapshot
	nodeID     int64
	sessionKey string
	baseline   int // exploration_nodes rows for the exploration after removals
}

func queryArchiveJSONRows(t *testing.T, d *DB, query string, args ...any) []map[string]any {
	t.Helper()
	var raw string
	if err := d.QueryRow(query, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("%s: got %d rows, want 1", query, len(rows))
	}
	return rows
}

func newArchiveJSONBFixture(t *testing.T, d *DB) *archiveJSONBFixture {
	t.Helper()
	stamp := time.Now().UnixNano()
	task, err := d.CreateTaskWithOptions(
		fmt.Sprintf("archive jsonb restore %d", stamp), "jsonb goal",
		TaskCreateOptions{Name: fmt.Sprintf("archive-jsonb-%d", stamp)})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.SetPaused(task.ID, true); err != nil {
		t.Fatal(err)
	}
	store := d.Exploration(task.ExplorationID)
	nodeID, err := store.AddNode(KindFact, map[string]any{"summary": "keep"}, 1, "confirmed", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	sessionKey := fmt.Sprintf("archive-jsonb-%d", stamp)
	if _, err := d.Exec(`INSERT INTO side_question_sessions(session_key, task_id, exploration_id, run_id, version, snapshot)
VALUES($1,$2,$3,1,1,'{}')`, sessionKey, task.ID, task.ExplorationID); err != nil {
		t.Fatal(err)
	}
	archive, err := d.QueueTaskArchive(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE task_archives SET state=$2 WHERE id=$1`, archive.ID, Restoring); err != nil {
		t.Fatal(err)
	}

	rows := map[string][]map[string]any{
		"tasks":                  queryArchiveJSONRows(t, d, `SELECT json_agg(t)::text FROM tasks t WHERE t.id=$1`, task.ID),
		"explorations":           queryArchiveJSONRows(t, d, `SELECT json_agg(e)::text FROM explorations e WHERE e.id=$1`, task.ExplorationID),
		"exploration_nodes":      queryArchiveJSONRows(t, d, `SELECT json_agg(n)::text FROM exploration_nodes n WHERE n.id=$1`, nodeID),
		"side_question_sessions": queryArchiveJSONRows(t, d, `SELECT json_agg(s)::text FROM side_question_sessions s WHERE s.session_key=$1`, sessionKey),
	}
	// 恢复会按原主键重新插入：先删掉库内原行，否则冲突。
	if _, err := d.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`DELETE FROM side_question_sessions WHERE session_key=$1`, sessionKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM side_question_sessions WHERE session_key=$1`, sessionKey)
		_, _ = d.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, nodeID)
		_, _ = d.Exec(`DELETE FROM task_archives WHERE id=$1`, archive.ID)
		_ = d.DeleteTask(task.ID)
	})
	var baseline int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1`, task.ExplorationID).Scan(&baseline); err != nil {
		t.Fatal(err)
	}

	rows["tasks"][0]["description"] = "archived\x00description"
	rows["tasks"][0]["goal"] = "archived\x00goal"
	rows["exploration_nodes"][0]["payload"] = map[string]any{"summary": "node\x00payload"}
	rows["side_question_sessions"][0]["snapshot"] = map[string]any{"payload": "side\x00question"}

	tables := map[string]json.RawMessage{}
	for _, name := range []string{
		"tasks", "explorations", "exploration_nodes", "exploration_edges", "exploration_anchors",
		"task_constraints", "activity", "task_relations", "task_asset_links", "task_llm_profiles",
		"task_scope", "findings", "finding_traffic_bindings", "traffic_evidence_snapshots",
		"llm_records", "llm_usage", "skill_usage", "tool_usage", "intercept_pending",
		"side_question_sessions", "side_question_requests", "assets",
	} {
		tables[name] = json.RawMessage("[]")
	}
	for name, rs := range rows {
		raw, err := json.Marshal(rs)
		if err != nil {
			t.Fatal(err)
		}
		tables[name] = raw
	}
	return &archiveJSONBFixture{
		task: task, archiveID: archive.ID, nodeID: nodeID, sessionKey: sessionKey, baseline: baseline,
		snapshot: &TaskArchiveSnapshot{
			FormatVersion: TaskArchiveFormatVersion,
			TaskID:        task.ID, ExplorationID: task.ExplorationID,
			Tables: tables, DataCounts: map[string]int64{}, AggregateStats: map[string]any{},
		},
	}
}

// TestTaskArchiveRestoreCleansJSONB pins that archive restore cleans whole-row
// JSONB payloads before json_populate_recordset: NUL-bearing rows restore, and
// an unrepairable payload aborts the transaction without residue.
func TestTaskArchiveRestoreCleansJSONB(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()

	t.Run("含 NUL 的行恢复成功", func(t *testing.T) {
		fx := newArchiveJSONBFixture(t, d)
		if _, err := d.RestoreTaskArchive(fx.archiveID, fx.snapshot, 0); err != nil {
			t.Fatalf("含 NUL 的归档行恢复失败: %v", err)
		}
		var taskDesc, taskGoal string
		if err := d.QueryRow(`SELECT description, goal FROM tasks WHERE id=$1`, fx.task.ID).Scan(&taskDesc, &taskGoal); err != nil {
			t.Fatal(err)
		}
		if taskDesc != "archiveddescription" || taskGoal != "archivedgoal" {
			t.Fatalf("任务行未按清洗后的值恢复: desc=%q goal=%q", taskDesc, taskGoal)
		}
		var payload string
		if err := d.QueryRow(`SELECT payload::text FROM exploration_nodes WHERE id=$1`, fx.nodeID).Scan(&payload); err != nil {
			t.Fatalf("节点行没恢复: %v", err)
		}
		if strings.Contains(payload, "u0000") {
			t.Fatalf("节点 payload 仍含 NUL: %s", payload)
		}
		var node map[string]string
		if err := json.Unmarshal([]byte(payload), &node); err != nil || node["summary"] != "nodepayload" {
			t.Fatalf("节点 payload = %s (%v)", payload, err)
		}
		var session string
		if err := d.QueryRow(`SELECT snapshot::text FROM side_question_sessions WHERE session_key=$1`, fx.sessionKey).Scan(&session); err != nil {
			t.Fatalf("side question 行没恢复: %v", err)
		}
		if strings.Contains(session, "u0000") {
			t.Fatalf("side question snapshot 仍含 NUL: %s", session)
		}
		var sessionObj map[string]string
		if err := json.Unmarshal([]byte(session), &sessionObj); err != nil || sessionObj["payload"] != "sidequestion" {
			t.Fatalf("side question snapshot = %s (%v)", session, err)
		}
	})

	t.Run("坏 JSON 返回错误且事务无残留", func(t *testing.T) {
		fx := newArchiveJSONBFixture(t, d)
		// exploration_nodes 在插入前先被资产重映射解码：坏 JSON 在这里失败，
		// 此时任务行已被改写，正好验证整笔恢复回滚。
		fx.snapshot.Tables["exploration_nodes"] = json.RawMessage(`[{"broken":}]`)
		if _, err := d.RestoreTaskArchive(fx.archiveID, fx.snapshot, 0); err == nil {
			t.Fatal("坏 JSON 必须让恢复失败，得到 nil error")
		}
		var nodes int
		if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1`, fx.task.ExplorationID).Scan(&nodes); err != nil {
			t.Fatal(err)
		}
		if nodes != fx.baseline {
			t.Fatalf("失败恢复留下了节点: baseline=%d now=%d", fx.baseline, nodes)
		}
		var sessions int
		if err := d.QueryRow(`SELECT count(*) FROM side_question_sessions WHERE session_key=$1`, fx.sessionKey).Scan(&sessions); err != nil {
			t.Fatal(err)
		}
		if sessions != 0 {
			t.Fatalf("失败恢复留下了 side question 行: %d", sessions)
		}
		var desc string
		if err := d.QueryRow(`SELECT description FROM tasks WHERE id=$1`, fx.task.ID).Scan(&desc); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(desc, "archived") {
			t.Fatalf("任务行更新没回滚: %q", desc)
		}
		var state string
		if err := d.QueryRow(`SELECT state FROM task_archives WHERE id=$1`, fx.archiveID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != Restoring {
			t.Fatalf("archive state = %q, want %q（warnings 更新必须回滚）", state, Restoring)
		}
	})
}
