package server

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// D-09-W2（0.15.140）：四类健康探针。PG 用例：无库自动跳过。
// 探针失败不杀任务——测试同时断言故障探针轮不触碰任务生命周期。

func newHealthTest(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	// 共享 PG 库上，先跑的测试可能把 llm_health 行打熔断（boot 时恢复 1/5/30min
	// 冷却窗口，llm 探针会踩进窗口全链熔断）——夹具清掉进程内熔断状态，让
	// 「四探针全过」用例只测探针自身逻辑，不背跨测试遗留状态（J 批回归实录）。
	s.llmHealth.ResetAll()
	if err := pg.EnsureHealthSchema(); err != nil {
		t.Fatalf("health schema: %v", err)
	}
	return s, pg
}

func testScheduler(s *Server, pg *db.DB) *Scheduler {
	return &Scheduler{s: s, pg: pg, now: func() time.Time { return time.Now() }}
}

// closedTestDB 开一个库再关掉（探针 fail 用例的确定性故障源）。
func closedTestDB(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v)", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	_ = d.Close()
	return d
}

// TestHealthProbesAllOK：健康库上四探针全过（llm 未配置视为正常；egress 未
// 归属基线成立），结果落表（每探针恰好一行最新值）。
func TestHealthProbesAllOK(t *testing.T) {
	s, pg := newHealthTest(t)
	sc := testScheduler(s, pg)
	results := sc.healthProbes()
	if len(results) != 4 {
		t.Fatalf("应有四探针，实际 %d", len(results))
	}
	for _, r := range results {
		if !r.OK {
			t.Errorf("探针 %s 应 ok，实际 fail：%s", r.Probe, r.Detail)
		}
		if r.LatencyMs < 0 {
			t.Errorf("探针 %s 延时应非负，实际 %d", r.Probe, r.LatencyMs)
		}
	}
	for _, r := range results {
		if err := pg.UpsertHealthStatus(r.Probe, r.OK, r.Detail); err != nil {
			t.Fatalf("落表: %v", err)
		}
	}
	rows, err := pg.LatestHealthStatus()
	if err != nil {
		t.Fatalf("读表: %v", err)
	}
	if len(rows) != 4 {
		t.Fatalf("health_status 应 4 行（每探针一行），实际 %d", len(rows))
	}
	seen := map[string]bool{}
	for _, row := range rows {
		seen[row.Probe] = true
		if !row.OK {
			t.Errorf("表内 %s 应 ok=true", row.Probe)
		}
		if row.At == "" {
			t.Errorf("表内 %s 应带时间戳", row.Probe)
		}
	}
	for _, want := range []string{"db", "worker_pool", "llm", "egress"} {
		if !seen[want] {
			t.Errorf("缺探针行 %q", want)
		}
	}
}

// TestHealthProbesFailIsolated：故障库上四探针各自独立失败（无 panic、无相互
// 干扰、每个都给出明确 detail）。
func TestHealthProbesFailIsolated(t *testing.T) {
	s, _ := newHealthTest(t)
	closed := closedTestDB(t)
	sc := testScheduler(s, closed)
	results := sc.healthProbes()
	if len(results) != 4 {
		t.Fatalf("应有四探针，实际 %d", len(results))
	}
	for _, r := range results {
		if r.OK {
			t.Errorf("故障库上探针 %s 应 fail，实际 ok", r.Probe)
		}
		if r.Detail == "" {
			t.Errorf("探针 %s 失败应带 detail", r.Probe)
		}
	}
}

// TestHealthProbesDoNotKillTask：探针失败不杀任务——故障探针轮跑完后任务仍在、
// 状态不变、无 panic（卡面安全要求）。
func TestHealthProbesDoNotKillTask(t *testing.T) {
	s, pg := newHealthTest(t)
	task, _ := concurrencyTestTask(t, s, pg, "探针不杀任务")
	before := s.m.TaskStatus(task.ID)

	closed := closedTestDB(t)
	sc := testScheduler(s, closed)
	sc.runHealthProbes() // 全部探针失败 + 落表失败——必须不 panic、不触碰任务

	if after := s.m.TaskStatus(task.ID); after != before {
		t.Errorf("探针失败不得改任务状态：%s → %s", before, after)
	}
	fr, err := task.Store.Frontier(10)
	if err != nil || len(fr) != 0 {
		t.Errorf("探针失败不得改探索图：err=%v frontier=%d", err, len(fr))
	}
}

// TestHealthProbeThrottle：60s 水位节流——同一窗口内第二轮不重复跑（写表时间
// 戳不推进）。
func TestHealthProbeThrottle(t *testing.T) {
	s, pg := newHealthTest(t)
	sc := testScheduler(s, pg)
	sc.runHealthProbes() // 首轮：跑
	rows1, err := pg.LatestHealthStatus()
	if err != nil || len(rows1) == 0 {
		t.Fatalf("首轮应落表: %v", err)
	}
	sc.runHealthProbes() // 立即第二轮：被节流跳过
	rows2, err := pg.LatestHealthStatus()
	if err != nil {
		t.Fatalf("读表: %v", err)
	}
	byProbe := map[string]string{}
	for _, r := range rows2 {
		byProbe[r.Probe] = r.At
	}
	for _, r1 := range rows1 {
		if byProbe[r1.Probe] != r1.At {
			t.Errorf("节流期内探针 %s 不得重跑（时间戳应不变）", r1.Probe)
		}
	}
}
