package db

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
)

func deadLetterCount(t *testing.T, d *DB, key string, runID, version int64) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM checkpoint_dead_letters WHERE session_key=$1 AND run_id=$2 AND version=$3`,
		key, runID, version).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func cleanupDeadLetters(t *testing.T, d *DB, key string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := d.Exec(`DELETE FROM checkpoint_dead_letters WHERE session_key=$1`, key); err != nil {
			t.Errorf("cleanup dead letters: %v", err)
		}
	})
}

// 混合 Parent 写入后：四列是会话单臂，snapshot JSON 里也是同一个单臂。
func TestSaveSideSnapshotNormalizesMixedParent(t *testing.T) {
	d, base := sideFixture(t)
	id := base.Parent.ConversationID
	mixed := sidequestion.Snapshot{
		Parent: sidequestion.Parent{ConversationID: id, TaskID: 999999, ExplorationID: 888888, IntentID: 777777},
		RunID:  2, Version: 1, CapturedAt: time.Now().UTC(),
		Request: llm.CompletionRequest{Messages: []llm.Message{llm.UserText("mixed identity")}},
	}
	if err := d.SaveSideSnapshot(t.Context(), mixed); err != nil {
		t.Fatalf("混合身份应归一化而不是拒绝: %v", err)
	}
	var conv, task, exp, intent sql.NullInt64
	var raw []byte
	if err := d.QueryRow(`SELECT conversation_id,task_id,exploration_id,intent_id,snapshot
FROM side_question_sessions WHERE session_key=$1`, base.Parent.Key()).Scan(&conv, &task, &exp, &intent, &raw); err != nil {
		t.Fatal(err)
	}
	if !conv.Valid || conv.Int64 != id || task.Valid || exp.Valid || intent.Valid {
		t.Fatalf("四列不是会话单臂: conv=%+v task=%+v exp=%+v intent=%+v", conv, task, exp, intent)
	}
	var got sidequestion.Snapshot
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Parent != (sidequestion.Parent{ConversationID: id}) {
		t.Fatalf("snapshot JSON 与四列不同臂: %+v", got.Parent)
	}
}

// StartSideRequest 直接收到内存里未归一化的快照也必须成功，且锁与 Key 同臂。
func TestStartSideRequestNormalizesMixedParent(t *testing.T) {
	d, base := sideFixture(t)
	mixed := base
	mixed.Parent.TaskID, mixed.Parent.ExplorationID, mixed.Parent.IntentID = 999999, 888888, 777777
	e, created, err := d.StartSideRequest(t.Context(), mixed, "mixed-client", "mixed question")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if e.SessionKey != base.Parent.Key() {
		t.Fatalf("session key = %q, want %q", e.SessionKey, base.Parent.Key())
	}
}

// 死信 payload 是 BYTEA：NUL、孤立代理项、非法 UTF-8 都按原字节读回；
// 同一 (session_key,run_id,version) 二次写仍只有一行。
func TestCheckpointDeadLetterPreservesPayloadBytes(t *testing.T) {
	d, base := sideFixture(t)
	key := base.Parent.Key()
	cleanupDeadLetters(t, d, key)
	runID := time.Now().UnixNano()
	snap := sidequestion.Snapshot{
		Parent: base.Parent, RunID: runID, Version: 3,
		Request: llm.CompletionRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockText, Text: "nul\x00byte"},
			{Type: llm.BlockToolUse, Input: json.RawMessage("{\"lone\":\"\\ud800\",\"broken\":\"\xff\"}")},
		}}}},
	}
	want, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(want, []byte(`\u0000`)) || !bytes.Contains(want, []byte(`\ud800`)) || !bytes.Contains(want, []byte{0xff}) {
		t.Fatalf("fixture 未覆盖三类字节: %q", want)
	}
	cause := errors.New("boom\x00" + strings.Repeat("错", 2100))
	for i := 0; i < 2; i++ {
		if err := d.SaveCheckpointDeadLetter(t.Context(), snap, cause); err != nil {
			t.Fatal(err)
		}
	}
	var payload []byte
	var storedCause string
	if err := d.QueryRow(`SELECT payload, cause FROM checkpoint_dead_letters WHERE session_key=$1 AND run_id=$2 AND version=$3`,
		key, runID, int64(3)).Scan(&payload, &storedCause); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, want) {
		t.Fatalf("payload 字节被改写:\n got %q\nwant %q", payload, want)
	}
	if n := deadLetterCount(t, d, key, runID, 3); n != 1 {
		t.Fatalf("重复写应仍只有一行: %d", n)
	}
	if strings.ContainsRune(storedCause, 0) {
		t.Fatal("cause 未清洗 NUL")
	}
	if got := len([]rune(storedCause)); got != 2000 {
		t.Fatalf("cause 未截断到 2000 rune: %d", got)
	}
}

// 无外键：父行删除后死信仍在，可继续取证。
func TestCheckpointDeadLetterSurvivesParentDeletion(t *testing.T) {
	d, base := sideFixture(t)
	key := base.Parent.Key()
	cleanupDeadLetters(t, d, key)
	runID := time.Now().UnixNano()
	snap := base
	snap.RunID, snap.Version = runID, 1
	if err := d.SaveCheckpointDeadLetter(t.Context(), snap, errors.New("poison")); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteConversation(base.Parent.ConversationID); err != nil {
		t.Fatal(err)
	}
	if n := deadLetterCount(t, d, key, runID, 1); n != 1 {
		t.Fatalf("父行删除后死信丢失: %d", n)
	}
}

// 快照本身不可序列化时，死信仍要落一行含 marshal_error 的最小 JSON。
func TestCheckpointDeadLetterMarshalFallback(t *testing.T) {
	d, base := sideFixture(t)
	key := base.Parent.Key()
	cleanupDeadLetters(t, d, key)
	runID := time.Now().UnixNano()
	snap := sidequestion.Snapshot{Parent: base.Parent, RunID: runID, Version: 1,
		Request: llm.CompletionRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, Input: json.RawMessage(`{invalid`)}}}}}}
	if _, err := json.Marshal(snap); err == nil {
		t.Fatal("fixture 应不可序列化")
	}
	if err := d.SaveCheckpointDeadLetter(t.Context(), snap, errors.New("poison")); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err := d.QueryRow(`SELECT payload FROM checkpoint_dead_letters WHERE session_key=$1 AND run_id=$2 AND version=$3`,
		key, runID, int64(1)).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var fallback map[string]string
	if err := json.Unmarshal(payload, &fallback); err != nil {
		t.Fatalf("兜底 payload 不是合法 JSON: %q %v", payload, err)
	}
	if fallback["marshal_error"] == "" {
		t.Fatalf("兜底 payload 缺 marshal_error: %s", payload)
	}
}
