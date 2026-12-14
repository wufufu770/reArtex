package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

// TOK-1：graph_overview 两处注入块（hints + cold_digests body）的单条截断、
// 总预算与留痕。全部为确定性构造（不触任何 LLM）。

func tok1Fixture(t *testing.T) (d *db.DB, callerID, callerExp, sourceID, sourceExp int64) {
	t.Helper()
	d = testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	stamp := time.Now().UnixNano()
	source, err := d.CreateTask(fmt.Sprintf("tok1 source %d", stamp), "tok1 source", nil, 0, 0)
	if err != nil {
		t.Fatalf("create source task: %v", err)
	}
	caller, err := d.CreateTaskWithOptions(fmt.Sprintf("tok1 caller %d", stamp), "tok1 caller", db.TaskCreateOptions{
		SourceTaskIDs: []int64{source.ID},
	})
	if err != nil {
		t.Fatalf("create caller task: %v", err)
	}
	t.Cleanup(func() {
		_ = d.DeleteTask(caller.ID)
		_ = d.DeleteTask(source.ID)
	})
	return d, caller.ID, caller.ExplorationID, source.ID, source.ExplorationID
}

func tok1ToolSet(d *db.DB, taskID, expID int64) *ToolSet {
	ts := NewToolSet(d.Exploration(expID), "planner")
	ts.SetTaskID(taskID)
	return ts
}

func tok1AddHint(t *testing.T, store *db.ExplorationStore, text string) int64 {
	t.Helper()
	id, err := store.AddNode(db.KindHint, map[string]any{"text": text}, 0, "active", "human", nil)
	if err != nil {
		t.Fatalf("add hint: %v", err)
	}
	return id
}

func tok1AddDigest(t *testing.T, store *db.ExplorationStore, body string) int64 {
	t.Helper()
	member, err := store.AddNode(db.KindFact, map[string]any{"summary": "member"}, 0, "candidate", "worker", nil)
	if err != nil {
		t.Fatalf("add digest member: %v", err)
	}
	id, err := store.AddDigest(map[string]any{"body": body}, []int64{member})
	if err != nil {
		t.Fatalf("add digest: %v", err)
	}
	return id
}

func tok1HintEntries(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	entries, ok := out["hints"].([]map[string]any)
	if !ok {
		t.Fatalf("overview hints type = %T", out["hints"])
	}
	return entries
}

func tok1DigestEntries(t *testing.T, block map[string]any) []map[string]any {
	t.Helper()
	entries, ok := block["cold_digests"].([]map[string]any)
	if !ok {
		t.Fatalf("cold_digests type = %T", block["cold_digests"])
	}
	return entries
}

func TestOverviewHintsSingleTruncationAndUntruncatedPreserved(t *testing.T) {
	d, callerID, callerExp, _, _ := tok1Fixture(t)
	store := d.Exploration(callerExp)
	short := "短提示原文"
	long := strings.Repeat("长", overviewHintTextRunes+150)
	shortID := tok1AddHint(t, store, short)
	longID := tok1AddHint(t, store, long)

	out := tok1ToolSet(d, callerID, callerExp).graphOverviewCompute()
	entries := tok1HintEntries(t, out)
	var sawShort, sawLong bool
	for _, h := range entries {
		id, _ := h["id"].(int64)
		switch id {
		case shortID:
			sawShort = true
			if h["text"] != short {
				t.Fatalf("short hint changed: got=%q want=%q", h["text"], short)
			}
			if _, has := h["text_truncated"]; has {
				t.Fatalf("short hint unexpectedly marked truncated: %+v", h)
			}
		case longID:
			sawLong = true
			text, _ := h["text"].(string)
			if !strings.HasSuffix(text, "…") {
				t.Fatalf("long hint missing ellipsis: tail=%q", text[len(text)-min(len(text), 8):])
			}
			if !utf8.ValidString(text) || utf8.RuneCountInString(text) != overviewHintTextRunes {
				t.Fatalf("long hint rune count=%d valid=%v want=%d", utf8.RuneCountInString(text), utf8.ValidString(text), overviewHintTextRunes)
			}
			if h["text_truncated"] != true {
				t.Fatalf("long hint missing text_truncated marker: %+v", h)
			}
			if h["text_full_via"] != "node_detail(id)" {
				t.Fatalf("long hint full-text path = %v", h["text_full_via"])
			}
			// 留痕路径可读回全文：图上 hint 节点原样保存完整 text。
			n, err := store.GetNode(longID)
			if err != nil || n == nil {
				t.Fatalf("reload hint node: n=%v err=%v", n, err)
			}
			if !strings.Contains(string(n.Payload), long) {
				t.Fatalf("full hint text not preserved on hint node")
			}
		}
	}
	if !sawShort || !sawLong {
		t.Fatalf("missing hints in overview: short=%v long=%v", sawShort, sawLong)
	}
}

func TestOverviewHintsTotalBudgetAndCountCapUnchanged(t *testing.T) {
	d, callerID, callerExp, _, _ := tok1Fixture(t)
	store := d.Exploration(callerExp)
	long := strings.Repeat("提", overviewHintTextRunes+50)
	for i := 0; i < 55; i++ {
		tok1AddHint(t, store, long)
	}
	out := tok1ToolSet(d, callerID, callerExp).graphOverviewCompute()
	entries := tok1HintEntries(t, out)
	if len(entries) != 50 {
		t.Fatalf("hints count cap changed: got=%d want=50", len(entries))
	}
	total := 0
	marked := 0
	for _, h := range entries {
		text, _ := h["text"].(string)
		total += utf8.RuneCountInString(text)
		if h["text_truncated"] == true {
			marked++
		}
	}
	if total > overviewHintsTotalRunes {
		t.Fatalf("hints total runes=%d exceeds budget=%d", total, overviewHintsTotalRunes)
	}
	if total != overviewHintsTotalRunes {
		t.Fatalf("hints total runes=%d want saturated budget=%d", total, overviewHintsTotalRunes)
	}
	if marked != len(entries) {
		t.Fatalf("hints truncated markers=%d want=%d", marked, len(entries))
	}
}

func TestOverviewColdDigestsCurrentTaskTruncationCapAndBudget(t *testing.T) {
	d, callerID, callerExp, _, _ := tok1Fixture(t)
	store := d.Exploration(callerExp)
	long := strings.Repeat("摘", coldDigestBodyMaxRunes+300)
	for i := 0; i < 17; i++ {
		tok1AddDigest(t, store, long)
	}
	// 最新（成员 id 最大 → 排序靠前）的一条短 body：逐字保留、不带留痕。
	short := "短摘要原文"
	shortDigestID := tok1AddDigest(t, store, short)

	out := tok1ToolSet(d, callerID, callerExp).graphOverviewCompute()
	entries := tok1DigestEntries(t, out)
	if len(entries) != 15 {
		t.Fatalf("cold_digests count cap changed: got=%d want=15", len(entries))
	}
	more, _ := out["cold_digests_more"].([]int64)
	if len(more) != 3 {
		t.Fatalf("cold_digests_more len=%d want=3", len(more))
	}
	total := 0
	sawShort := false
	for _, cd := range entries {
		id, _ := cd["id"].(int64)
		body, _ := cd["body"].(string)
		total += utf8.RuneCountInString(body)
		if id == shortDigestID {
			sawShort = true
			if body != short {
				t.Fatalf("short digest body changed: got=%q want=%q", body, short)
			}
			if _, has := cd["body_truncated"]; has {
				t.Fatalf("short digest unexpectedly marked truncated: %+v", cd)
			}
			continue
		}
		if cd["body_truncated"] != true {
			t.Fatalf("long digest missing body_truncated: %+v", cd)
		}
		if cd["body_full_via"] != "expand_digest(id)" {
			t.Fatalf("long digest full-text path = %v", cd["body_full_via"])
		}
		if body != "" {
			if !strings.HasSuffix(body, "…") || !utf8.ValidString(body) {
				t.Fatalf("long digest body not ellipsis-terminated/valid: len=%d", len(body))
			}
			if n := utf8.RuneCountInString(body); n > coldDigestBodyMaxRunes {
				t.Fatalf("long digest body runes=%d exceeds per-entry cap=%d", n, coldDigestBodyMaxRunes)
			}
		}
	}
	if !sawShort {
		t.Fatalf("short digest not included in newest-first window")
	}
	if total != coldDigestsTotalRunes {
		t.Fatalf("cold_digests total runes=%d want saturated budget=%d", total, coldDigestsTotalRunes)
	}
}

func TestRelatedTaskOverviewsColdDigestsTruncationAndCap(t *testing.T) {
	d, callerID, callerExp, sourceID, sourceExp := tok1Fixture(t)
	source := d.Exploration(sourceExp)
	long := strings.Repeat("关", coldDigestBodyMaxRunes+300)
	for i := 0; i < 7; i++ {
		tok1AddDigest(t, source, long)
	}
	short := "来源短摘要"
	shortDigestID := tok1AddDigest(t, source, short)

	related := tok1ToolSet(d, callerID, callerExp).relatedTaskOverviews()
	if len(related) != 1 {
		t.Fatalf("related tasks len=%d want=1", len(related))
	}
	item := related[0]
	if item["source_task_id"] != sourceID {
		t.Fatalf("source_task_id=%v want=%d", item["source_task_id"], sourceID)
	}
	entries := tok1DigestEntries(t, item)
	if len(entries) != relatedOverviewMaxDigestsPerSource {
		t.Fatalf("related cold_digests cap changed: got=%d want=%d", len(entries), relatedOverviewMaxDigestsPerSource)
	}
	more, _ := item["cold_digests_more"].([]int64)
	if len(more) != 2 {
		t.Fatalf("related cold_digests_more len=%d want=2", len(more))
	}
	sawShort := false
	for _, cd := range entries {
		if cd["inherited"] != true || cd["source_task_id"] != sourceID {
			t.Fatalf("inherited markers lost: %+v", cd)
		}
		id, _ := cd["id"].(int64)
		body, _ := cd["body"].(string)
		if id == shortDigestID {
			sawShort = true
			if body != short {
				t.Fatalf("related short digest body changed: got=%q want=%q", body, short)
			}
			if _, has := cd["body_truncated"]; has {
				t.Fatalf("related short digest unexpectedly marked truncated: %+v", cd)
			}
			continue
		}
		if cd["body_truncated"] != true || cd["body_full_via"] != "expand_digest(id)" {
			t.Fatalf("related long digest missing truncation markers: %+v", cd)
		}
		if !strings.HasSuffix(body, "…") || utf8.RuneCountInString(body) != coldDigestBodyMaxRunes {
			t.Fatalf("related long digest body runes=%d suffix-ok=%v want=%d", utf8.RuneCountInString(body), strings.HasSuffix(body, "…"), coldDigestBodyMaxRunes)
		}
	}
	if !sawShort {
		t.Fatalf("related short digest not included")
	}
}

func TestOverviewTextBudgetTakeWithinKeepsTakeSemantics(t *testing.T) {
	b := overviewTextBudget{remaining: 5}
	got, truncated := b.takeWithin(strings.Repeat("中", 10), 20)
	if !truncated || utf8.RuneCountInString(got) != 5 || b.remaining != 0 || !b.truncated {
		t.Fatalf("takeWithin unexpected: got=%q truncated=%v budget=%+v", got, truncated, b)
	}
	if tail := b.take("more", 20); tail != "" {
		t.Fatalf("take exhausted budget returned text: %q", tail)
	}
	b = overviewTextBudget{remaining: 100}
	text, truncated := b.takeWithin("short", 400)
	if truncated || text != "short" || b.remaining != 95 || b.truncated {
		t.Fatalf("takeWithin untruncated unexpected: got=%q truncated=%v budget=%+v", text, truncated, b)
	}
}
