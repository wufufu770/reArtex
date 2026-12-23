package server

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
)

func flushState() *sideQuestionState {
	return &sideQuestionState{
		pending: map[string]sidequestion.Snapshot{},
		latest:  map[string]sidequestion.Snapshot{},
		fails:   map[string]int{},
	}
}

func checkpointSnap(conv, run, version int64) sidequestion.Snapshot {
	return sidequestion.Snapshot{Parent: sidequestion.Parent{ConversationID: conv}, RunID: run, Version: version}
}

// 毒丸只出队自己：更新的 pending/latest 不能被旧快照连坐。
func TestReconcileCheckpointResultKeepsNewerPending(t *testing.T) {
	st := flushState()
	key := "conv-1"
	old, newer := checkpointSnap(1, 10, 1), checkpointSnap(1, 10, 2)
	st.pending[key], st.latest[key] = newer, newer
	if poison := reconcileCheckpointResult(st, key, old, errors.New("ERROR: check (SQLSTATE 23514)")); !poison {
		t.Fatal("永久错误应判毒丸")
	}
	if got := st.pending[key]; got.RunID != newer.RunID || got.Version != newer.Version {
		t.Fatalf("更新的 pending 被旧毒丸连坐: %+v", got)
	}
	if got := st.latest[key]; got.RunID != newer.RunID || got.Version != newer.Version {
		t.Fatalf("更新的 latest 被旧毒丸连坐: %+v", got)
	}
	if _, ok := st.fails[key]; ok {
		t.Fatal("毒丸出队后应清掉 fails")
	}
}

// 成功/父行消失：只在 latest 仍是同一快照时删除。
func TestReconcileCheckpointResultClearsMatchingLatest(t *testing.T) {
	st := flushState()
	key := "conv-2"
	snap, newer := checkpointSnap(2, 20, 1), checkpointSnap(2, 20, 2)
	st.latest[key] = snap
	if poison := reconcileCheckpointResult(st, key, snap, nil); poison {
		t.Fatal("成功不应判毒丸")
	}
	if _, ok := st.latest[key]; ok {
		t.Fatal("成功后应清 latest")
	}
	st.latest[key] = newer
	if poison := reconcileCheckpointResult(st, key, snap, db.ErrSideParentGone); poison {
		t.Fatal("父行消失不应判毒丸")
	}
	if _, ok := st.latest[key]; !ok {
		t.Fatal("父行消失只应条件删除同一快照")
	}
}

// 非永久错误：累计重试预算，耗尽后判毒丸并出队。
func TestReconcileCheckpointResultRetryBudget(t *testing.T) {
	st := flushState()
	key := "conv-3"
	snap := checkpointSnap(3, 30, 1)
	for i := 0; i < sidePersistMaxRetries; i++ {
		if poison := reconcileCheckpointResult(st, key, snap, errors.New("connection reset")); poison {
			t.Fatalf("第 %d 次就判毒丸", i+1)
		}
		if st.fails[key] != i+1 {
			t.Fatalf("fails = %d, want %d", st.fails[key], i+1)
		}
		if got := st.pending[key]; got.RunID != snap.RunID || got.Version != snap.Version {
			t.Fatalf("未重排队: %+v", got)
		}
	}
	if poison := reconcileCheckpointResult(st, key, snap, errors.New("connection reset")); !poison {
		t.Fatal("预算耗尽应判毒丸")
	}
	if _, ok := st.pending[key]; ok {
		t.Fatal("毒丸应出队")
	}
}

func TestSidePersistPermanentClassification(t *testing.T) {
	for _, code := range []string{"23514", "23503", "23505", "22P05", "22021"} {
		if !sidePersistPermanent(errors.New("ERROR: failure (SQLSTATE " + code + ")")) {
			t.Fatalf("%s 应判永久", code)
		}
	}
	for _, err := range []error{nil, errors.New("connection reset"), errors.New("i/o timeout")} {
		if sidePersistPermanent(err) {
			t.Fatalf("%v 不应判永久", err)
		}
	}
}

func deadLetterRows(t *testing.T, d *db.DB, key string, runID, version int64) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM checkpoint_dead_letters WHERE session_key=$1 AND run_id=$2 AND version=$3`,
		key, runID, version).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// 真实 flush：毒丸出队后死信恰一行，latest 被清掉；同一毒丸再入队仍是一行。
func TestFlushPoisonWritesOneDeadLetter(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	conversation, err := d.CreateConversation("mainagent", "dead letter flush", nil)
	if err != nil {
		t.Fatal(err)
	}
	key := (sidequestion.Parent{ConversationID: conversation.ID}).Key()
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM checkpoint_dead_letters WHERE session_key=$1`, key)
		_ = d.DeleteConversation(conversation.ID)
	})
	runID := time.Now().UnixNano()
	// 不可序列化的快照：SaveSideSnapshot 在 json.Marshal 处确定性失败，
	// 而死信写入会落到 marshal_error 兜底 payload。
	snap := sidequestion.Snapshot{
		Parent: sidequestion.Parent{ConversationID: conversation.ID},
		RunID:  runID, Version: 1,
		Request: llm.CompletionRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, Input: json.RawMessage(`{invalid`)},
		}}}},
	}
	if _, err := json.Marshal(snap); err == nil {
		t.Fatal("fixture 应不可序列化")
	}
	st := flushState()
	st.pending[key], st.latest[key], st.fails[key] = snap, snap, sidePersistMaxRetries
	s := &Server{m: &Manager{pg: d}, side: st}
	s.flushSideSnapshots()
	if n := deadLetterRows(t, d, key, runID, 1); n != 1 {
		t.Fatalf("毒丸死信行数 = %d, want 1", n)
	}
	if _, ok := st.latest[key]; ok {
		t.Fatal("毒丸仍在 latest（会继续被当成可用 checkpoint）")
	}
	// 同一毒丸再次入队：唯一键保证仍只有一行。
	st.pending[key], st.latest[key], st.fails[key] = snap, snap, sidePersistMaxRetries
	s.flushSideSnapshots()
	if n := deadLetterRows(t, d, key, runID, 1); n != 1 {
		t.Fatalf("二次毒丸后死信行数 = %d, want 1", n)
	}
	var cause string
	if err := d.QueryRow(`SELECT cause FROM checkpoint_dead_letters WHERE session_key=$1 AND run_id=$2 AND version=$3`,
		key, runID, int64(1)).Scan(&cause); err != nil {
		t.Fatal(err)
	}
	if cause == "" {
		t.Fatal("死信未记录失败原因")
	}
}
