package db

import (
	"bytes"
	"encoding/json"
	"testing"
)

// jsonbNormalize 的端到端效果：NUL 剥离、孤立代理项/非法 UTF-8 → U+FFFD、
// 合法代理对 → 真实 UTF-8、超大整数不丢精度。
func TestContextSnapshotJSONBNormalization(t *testing.T) {
	d := snapTestDB(t)
	// 注意：\u0000、\ud800、\ud83d\ude00 是 JSON 转义（源码里双反斜杠），
	// \xff 是真正的非法 UTF-8 字节。
	msgs := json.RawMessage("{\"nul\":\"a\\u0000b\",\"lone\":\"\\ud800\",\"pair\":\"\\ud83d\\ude00\",\"bad\":\"\xff\",\"big\":123456789012345678901234567890}")
	id, err := d.SaveContextSnapshot(&ContextSnapshot{
		SessionID: "conv-jsonb-normalize", Name: "normalize", Kind: "manual", CreatedBy: "agent", Messages: msgs,
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := d.RestoreContextSnapshot(id)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(snap.Messages))
	dec.UseNumber()
	var got map[string]any
	if err := dec.Decode(&got); err != nil {
		t.Fatalf("恢复的 messages 不是合法 JSON: %s %v", snap.Messages, err)
	}
	if got["nul"] != "ab" {
		t.Fatalf("NUL 未剥离: %q", got["nul"])
	}
	if got["lone"] != "\uFFFD" {
		t.Fatalf("孤立代理项未替换: %q", got["lone"])
	}
	if got["pair"] != "😀" {
		t.Fatalf("合法代理对未还原: %q", got["pair"])
	}
	if got["bad"] != "\uFFFD" {
		t.Fatalf("非法 UTF-8 未替换: %q", got["bad"])
	}
	if n, ok := got["big"].(json.Number); !ok || n.String() != "123456789012345678901234567890" {
		t.Fatalf("大整数丢精度: %#v", got["big"])
	}
}

// 非法 JSON / 多余尾随内容在进 PG 之前就报错，且一行都不落。
func TestSaveContextSnapshotRejectsInvalidJSONBeforePostgres(t *testing.T) {
	d := snapTestDB(t)
	const session = "conv-jsonb-invalid"
	for _, raw := range []string{`{"broken":`, `[] {}`, `not json`} {
		_, err := d.SaveContextSnapshot(&ContextSnapshot{
			SessionID: session, Name: "invalid", Kind: "manual", CreatedBy: "agent", Messages: json.RawMessage(raw),
		})
		if err == nil {
			t.Fatalf("%q 应报错", raw)
		}
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM context_snapshots WHERE session_id=$1`, session).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("非法 JSON 落库 %d 行", n)
	}
}
