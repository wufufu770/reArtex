package db

// H-12 上下文快照存储层测试：Save/Restore 往返、kind/created_by 校验、
// PruneAutoSnapshots（每会话 20 个 auto，manual/pre_compact 永不自动删）、List。

import (
	"encoding/json"
	"reflect"
	"testing"
)

// snapTestDB 开一个测试库连接（无配置跳过）。
func snapTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestContextSnapshotSaveRestoreRoundTrip(t *testing.T) {
	d := snapTestDB(t)
	msgs := json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"hi"}]}]`)
	id, err := d.SaveContextSnapshot(&ContextSnapshot{
		SessionID:     "conv-77",
		Name:          "checkpoint-1",
		Kind:          "manual",
		Messages:      msgs,
		UnlockedTools: []string{"mcp__s__a", "mcp__s__b"},
		UsageTokens:   1234,
		CreatedBy:     "human",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id <= 0 {
		t.Fatalf("应返回正 id: %d", id)
	}
	snap, err := d.RestoreContextSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	if snap.SessionID != "conv-77" || snap.Kind != "manual" || snap.Name != "checkpoint-1" {
		t.Fatalf("字段往返不一致: %+v", snap)
	}
	// JSONB 会规范化键序/空白——语义比较而非字节比较。
	var got, want any
	if err := json.Unmarshal(snap.Messages, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(msgs, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("messages 往返不一致:\n got %s\nwant %s", snap.Messages, msgs)
	}
	if len(snap.UnlockedTools) != 2 || snap.UnlockedTools[0] != "mcp__s__a" {
		t.Fatalf("unlocked_tools 往返不一致: %v", snap.UnlockedTools)
	}
	if snap.UsageTokens != 1234 || snap.CreatedBy != "human" {
		t.Fatalf("usage/created_by 不一致: %+v", snap)
	}
	if _, err := d.RestoreContextSnapshot(999999); err == nil {
		t.Fatal("不存在快照应报错")
	}
}

func TestContextSnapshotKindAndCreatorValidation(t *testing.T) {
	d := snapTestDB(t)
	base := ContextSnapshot{SessionID: "conv-1", Kind: "manual", CreatedBy: "human", Messages: json.RawMessage("[]")}
	if _, err := d.SaveContextSnapshot(&base); err != nil {
		t.Fatalf("合法快照应通过: %v", err)
	}
	bad := base
	bad.Kind = "sneaky"
	if _, err := d.SaveContextSnapshot(&bad); err == nil {
		t.Fatal("非法 kind 应拒")
	}
	bad2 := base
	bad2.Kind = "auto"
	bad2.CreatedBy = "robot"
	if _, err := d.SaveContextSnapshot(&bad2); err == nil {
		t.Fatal("非法 created_by 应拒")
	}
	var noSession ContextSnapshot
	noSession.Kind, noSession.CreatedBy = "auto", "system"
	if _, err := d.SaveContextSnapshot(&noSession); err == nil {
		t.Fatal("空 session_id 应拒")
	}
}

func TestPruneAutoSnapshotsKeeps20AndManuals(t *testing.T) {
	d := snapTestDB(t)
	// 25 个 auto：应只剩最新 20 个。
	for i := 0; i < 25; i++ {
		if _, err := d.SaveContextSnapshot(&ContextSnapshot{
			SessionID: "conv-p", Name: "a", Kind: "auto", CreatedBy: "system",
			Messages: json.RawMessage("[]"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// manual 与 pre_compact 各 1：永不自动删。
	for _, kind := range []string{"manual", "pre_compact", "pre_promote"} {
		if _, err := d.SaveContextSnapshot(&ContextSnapshot{
			SessionID: "conv-p", Name: "keep-" + kind, Kind: kind, CreatedBy: "human",
			Messages: json.RawMessage("[]"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.PruneAutoSnapshots("conv-p"); err != nil {
		t.Fatal(err)
	}
	items, err := d.ListContextSnapshots("conv-p", 100)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, it := range items {
		kinds[it.Kind]++
	}
	if kinds["auto"] != 20 {
		t.Fatalf("auto 应恰好保留 20: %d", kinds["auto"])
	}
	if kinds["manual"] != 1 || kinds["pre_compact"] != 1 || kinds["pre_promote"] != 1 {
		t.Fatalf("非 auto 快照不应被清: %v", kinds)
	}
	// 其它会话不受影响。
	if items2, _ := d.ListContextSnapshots("conv-other", 100); len(items2) != 0 {
		t.Fatalf("其它会话不应有快照: %d", len(items2))
	}
}

func TestListContextSnapshotsOrder(t *testing.T) {
	d := snapTestDB(t)
	for i := 0; i < 3; i++ {
		if _, err := d.SaveContextSnapshot(&ContextSnapshot{
			SessionID: "conv-l", Name: string(rune('a' + i)), Kind: "manual", CreatedBy: "human",
			Messages: json.RawMessage("[]"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	items, err := d.ListContextSnapshots("conv-l", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Name != "c" || items[1].Name != "b" {
		t.Fatalf("应按 created_at DESC 取最新 2: %+v", items)
	}
}
