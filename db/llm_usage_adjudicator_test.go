package db

// K-07（模型判官 token 单独计量）聚合测试：
//   - 零填充：days=30 恒返回 30 行（含 0 的天——柱图 30 柱的验收前提）；
//   - 五项求和与窗口内库内 SUM 一致（窗口与填充范围精确对齐）；
//   - 分账：worker≠'adjudicator' 的行不参与聚合；
//   - 窗口：窗口外的判官行不计入；
//   - 夹取：days=0 → 30，days=500 → 90。

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// k07InsertUsage 插一行可指定 worker/天龄的计量行（InsertLLMUsage 只写 now()，
// 跨天桶要用带 ts 的原始插入；按唯一 profile_name 清理，不踩同包其它用例数据）。
func k07InsertUsage(t *testing.T, d *DB, prof, worker string, daysAgo int, in, out, cr, cw int) {
	t.Helper()
	_, err := d.Exec(`INSERT INTO llm_usage(task_id, worker, model, profile_name, latency_ms, input_tokens, output_tokens, cache_read, cache_write, status, ts)
VALUES ('k07-db', $1, 'm', $2, 1, $3, $4, $5, $6, 'ok', now() - ($7 * interval '1 day'))`,
		worker, prof, in, out, cr, cw, daysAgo)
	if err != nil {
		t.Fatalf("insert usage: %v", err)
	}
}

func TestAdjudicatorDailyStats(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}

	prof := "k07-db-" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_usage WHERE profile_name=$1`, prof)
	})

	// 判官行：今天（2 桶合一）+ 前天；普通 worker 行今天（不得计入）；
	// 判官行 40 天前（窗口外）。
	k07InsertUsage(t, d, prof, "adjudicator", 0, 120, 40, 10, 5)
	k07InsertUsage(t, d, prof, "adjudicator", 0, 80, 20, 0, 0)
	k07InsertUsage(t, d, prof, "adjudicator", 2, 1000, 100, 50, 25)
	k07InsertUsage(t, d, prof, "worker", 0, 999_000, 999_000, 999_999, 999_999)
	k07InsertUsage(t, d, prof, "adjudicator", 40, 777_777, 777_777, 0, 0)

	stats, err := d.AdjudicatorDailyStats(30)
	if err != nil {
		t.Fatalf("AdjudicatorDailyStats: %v", err)
	}
	// ① 零填充：恒 30 行、日期升序无重复。
	if len(stats) != 30 {
		t.Fatalf("len(stats) = %d, want 30（零填充）", len(stats))
	}
	seen := map[string]bool{}
	for i, day := range stats {
		if day.Day == "" {
			t.Fatalf("stats[%d].Day 为空", i)
		}
		if seen[day.Day] {
			t.Fatalf("日期重复: %s", day.Day)
		}
		seen[day.Day] = true
		if i > 0 && stats[i-1].Day >= day.Day {
			t.Fatalf("日期未升序: %s >= %s", stats[i-1].Day, day.Day)
		}
	}

	// ② 五项逐日与窗口内库内 SUM 一致（验收锚）。
	var wantCalls int
	var wantIn, wantOut, wantCR, wantCW int64
	if err := d.QueryRow(`SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_write),0)
FROM llm_usage WHERE worker='adjudicator' AND profile_name=$1
  AND ts >= date_trunc('day', now() AT TIME ZONE 'UTC') - 29 * interval '1 day'`, prof).
		Scan(&wantCalls, &wantIn, &wantOut, &wantCR, &wantCW); err != nil {
		t.Fatal(err)
	}
	gotCalls, gotIn, gotOut, gotCR, gotCW := 0, int64(0), int64(0), int64(0), int64(0)
	for _, day := range stats {
		gotCalls += day.Calls
		gotIn += day.InputTokens
		gotOut += day.OutputTokens
		gotCR += day.CacheRead
		gotCW += day.CacheWrite
	}
	if gotCalls != wantCalls || gotIn != wantIn || gotOut != wantOut || gotCR != wantCR || gotCW != wantCW {
		t.Fatalf("五项求和与库内不一致: got calls=%d in=%d out=%d cr=%d cw=%d, want calls=%d in=%d out=%d cr=%d cw=%d",
			gotCalls, gotIn, gotOut, gotCR, gotCW, wantCalls, wantIn, wantOut, wantCR, wantCW)
	}
	if wantIn != 1200 || wantOut != 160 {
		t.Fatalf("窗口内判官量与布点不符: in=%d out=%d, want in=1200 out=160", wantIn, wantOut)
	}

	// ③ 逐桶精确值：今天两行合一、前天一行、昨天为 0（零填充不丢桶）。
	today := time.Now().UTC().Format("2006-01-02")
	yesterday := time.Now().UTC().AddDate(0, 0, -1).Format("2006-01-02")
	dayBefore := time.Now().UTC().AddDate(0, 0, -2).Format("2006-01-02")
	bucket := func(day string) *AdjudicatorDay {
		for _, s := range stats {
			if s.Day == day {
				return s
			}
		}
		t.Fatalf("缺日桶 %s", day)
		return nil
	}
	tb, yb, db2 := bucket(today), bucket(yesterday), bucket(dayBefore)
	if tb.Calls != 2 || tb.InputTokens != 200 || tb.OutputTokens != 60 || tb.CacheRead != 10 || tb.CacheWrite != 5 {
		t.Fatalf("今日桶错: %+v", tb)
	}
	if db2.Calls != 1 || db2.InputTokens != 1000 || db2.CacheWrite != 25 {
		t.Fatalf("前天桶错: %+v", db2)
	}
	if yb.Calls != 0 || yb.InputTokens != 0 || yb.CacheWrite != 0 {
		t.Fatalf("昨日桶应零填充: %+v", yb)
	}
}

func TestAdjudicatorDailyStatsClamp(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	if err := d.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, want int }{{0, 30}, {-5, 30}, {500, 90}, {7, 7}} {
		stats, err := d.AdjudicatorDailyStats(tc.in)
		if err != nil {
			t.Fatalf("days=%d: %v", tc.in, err)
		}
		if len(stats) != tc.want {
			t.Fatalf("days=%d → len=%d, want %d", tc.in, len(stats), tc.want)
		}
	}
}
