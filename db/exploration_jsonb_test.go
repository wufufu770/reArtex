package db

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestExplorationJSONBWriteCleaningPG exercises the four exploration write
// points against a real jsonb column: node payload / goal payload must be
// cleaned and rejected on failure; activity metadata is cleaned and degrades
// to {} (the activity row still lands) when it cannot be repaired.
func TestExplorationJSONBWriteCleaningPG(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()

	task, err := d.CreateTaskWithOptions("exploration jsonb cleaning", "goal", TaskCreateOptions{Name: "exploration-jsonb"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	store := d.Exploration(task.ExplorationID)

	payloadText := func(t *testing.T, id int64) string {
		t.Helper()
		var raw string
		if err := d.QueryRow(`SELECT payload::text FROM exploration_nodes WHERE id=$1`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("AddNode payload 含 NUL 可写", func(t *testing.T) {
		id, err := store.AddNode(KindFact, map[string]any{"summary": "a\x00b"}, 1, "confirmed", "worker", nil)
		if err != nil {
			t.Fatalf("含 NUL 的 payload 写库失败: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(payloadText(t, id)), &m); err != nil {
			t.Fatal(err)
		}
		if m["summary"] != "ab" {
			t.Fatalf("summary = %q, want %q（NUL 应被删除）", m["summary"], "ab")
		}
	})

	t.Run("AddNode 孤立代理项换成 U+FFFD", func(t *testing.T) {
		id, err := store.AddNode(KindFact, map[string]any{"raw": json.RawMessage(`"\uD800"`)}, 1, "confirmed", "worker", nil)
		if err != nil {
			t.Fatalf("含孤立代理项的 payload 写库失败: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(payloadText(t, id)), &m); err != nil {
			t.Fatal(err)
		}
		if m["raw"] != "\uFFFD" {
			t.Fatalf("raw = %q, want U+FFFD", m["raw"])
		}
	})

	t.Run("AddNode 不可编码 payload 被拒绝", func(t *testing.T) {
		if _, err := store.AddNode(KindFact, map[string]any{"bad": json.RawMessage(`{`)}, 0, "open", "worker", nil); err == nil {
			t.Fatal("不可编码的 payload 必须被拒绝")
		}
	})

	t.Run("UpdateGoalPayload 含 NUL 可写", func(t *testing.T) {
		goalID, err := store.AddNode(KindGoal, map[string]any{"text": "旧目标"}, 1, "open", "planner", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateGoalPayload(goalID, "新\x00目标", ""); err != nil {
			t.Fatalf("含 NUL 的目标改写失败: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(payloadText(t, goalID)), &m); err != nil {
			t.Fatal(err)
		}
		if m["text"] != "新目标" {
			t.Fatalf("text = %q, want %q", m["text"], "新目标")
		}
	})

	t.Run("AppendActivity metadata 含 NUL 可写", func(t *testing.T) {
		id, err := store.AppendActivity(Activity{
			Kind: "result", Summary: "nul metadata",
			Metadata: json.RawMessage(`{"note":"a\u0000b"}`),
		})
		if err != nil {
			t.Fatalf("含 NUL 的 metadata 写库失败: %v", err)
		}
		var raw string
		if err := d.QueryRow(`SELECT metadata::text FROM activity WHERE id=$1`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		if m["note"] != "ab" {
			t.Fatalf("note = %q, want %q", m["note"], "ab")
		}
	})

	t.Run("AppendActivity 非法 metadata 降级且 activity 仍落", func(t *testing.T) {
		id, err := store.AppendActivity(Activity{
			Kind: "result", Summary: "fallback metadata",
			Metadata: json.RawMessage(`{"broken":`),
		})
		if err != nil {
			t.Fatalf("非法 metadata 应降级 {}，而不是让 activity 丢失: %v", err)
		}
		var raw string
		if err := d.QueryRow(`SELECT metadata::text FROM activity WHERE id=$1`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(raw) != "{}" {
			t.Fatalf("metadata = %s, want {}", raw)
		}
	})
}
