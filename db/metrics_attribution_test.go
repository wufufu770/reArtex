package db

// 5A 成本归因校口 + 1A 前缀净成本账本（纯观测旁写）的定向回归用例。
//  1. priceOf 查价键序：model 命中优先 → profile_name 兜底 → 显式记 missing；
//  2. AttributionByTask 补 cache_write，三维成本合计 == RunMetricsSnapshot.CostTotal；
//  3. 多模型 failover 按 (worker,profile,model) 切片精确聚合，不静默按 0；
//  4. llm_prefix_usage 插入与 PrefixCostBreakdown 只读聚合。

import (
	"math"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

var metricsAttributionSeq atomic.Int64

func metricsAttributionTaskID() string {
	return strconv.FormatInt(96_000_000_0000+metricsAttributionSeq.Add(1), 10)
}

func openMetricsAttributionDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	for _, fn := range []func() error{d.EnsureLLMUsageTable, d.EnsureMetricsSchema, d.EnsureTokenBudgetSchema, d.EnsurePrefixUsageSchema} {
		if err := fn(); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func cleanupPriceKey(t *testing.T, d *DB, key string) {
	t.Helper()
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_profile_prices WHERE profile_name=$1`, key) })
}

// TestMetricsAttributionPriceOrderAndMissing 钉住查价键序与显式缺价上报：
// 模型名命中优先于 profile 名；profile 名≠模型名时用 profile 兜底且不误报 missing；
// 两者都缺价时把模型记入 prices_missing 并按 0 计（不猜价）。
func TestMetricsAttributionPriceOrderAndMissing(t *testing.T) {
	d := openMetricsAttributionDB(t)
	defer d.Close()

	prof := "ma-prof-" + uuid.NewString()
	override := "ma-model-" + uuid.NewString()
	unpricedProf := "ma-unpriced-prof-" + uuid.NewString()
	unpricedModel := "ma-unpriced-model-" + uuid.NewString()
	for _, p := range []ProfilePrice{
		{ProfileName: prof, Currency: "CNY", PerMInput: 10, PerMOutput: 20, PerMCacheRead: 1, PerMCacheWrite: 5},
		{ProfileName: override, Currency: "CNY", PerMInput: 100, PerMOutput: 200, PerMCacheRead: 10, PerMCacheWrite: 50},
	} {
		if err := d.SaveProfilePrice(p); err != nil {
			t.Fatal(err)
		}
		cleanupPriceKey(t, d, p.ProfileName)
	}
	taskID := metricsAttributionTaskID()
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, taskID) })

	for _, u := range []LLMUsage{
		// profile 名 ≠ 模型名，profile 兜底；cache_write 计入。
		{TaskID: taskID, Worker: "worker", ProfileName: prof, Model: "m-fallback",
			InputTokens: 1000, OutputTokens: 100, CacheRead: 600, CacheWrite: 200, Status: "ok"},
		// 模型名命中优先于 profile 名（同一切片按 override 单价计）。
		{TaskID: taskID, Worker: "worker", ProfileName: prof, Model: override,
			InputTokens: 100, OutputTokens: 0, Status: "ok"},
		// model 与 profile 都无单价 ⇒ 显式记 missing，按 0 计。
		{TaskID: taskID, Worker: "planner", ProfileName: unpricedProf, Model: unpricedModel,
			InputTokens: 500, OutputTokens: 50, Status: "ok"},
	} {
		if err := d.InsertLLMUsage(&u); err != nil {
			t.Fatal(err)
		}
	}

	tid, _ := strconv.ParseInt(taskID, 10, 64)
	snap, err := d.RunMetricsSnapshot(tid)
	if err != nil {
		t.Fatal(err)
	}
	// 期望：profile 兜底切片 ComputeCost(1000,100,600,200) + model 命中 ComputeCost(100,0,0,0)
	profPrice, _ := d.ProfilePrices()
	byName := map[string]ProfilePrice{}
	for _, p := range profPrice {
		byName[p.ProfileName] = p
	}
	want := ComputeCost(1000, 100, 600, 200, byName[prof]) +
		ComputeCost(100, 0, 0, 0, byName[override])
	if math.Abs(snap.CostTotal-want) > 1e-9 {
		t.Fatalf("成本合计 = %v，期望 %v（model 优先 + profile 兜底 + cache_write）", snap.CostTotal, want)
	}
	if want <= 0 {
		t.Fatal("期望成本非零（防两边都是 0 的假通过）")
	}
	// 缺价模型显式上报，兜底命中的模型不得混入。
	if len(snap.PricesMissing) != 1 || snap.PricesMissing[0] != unpricedModel {
		t.Fatalf("prices_missing = %v，期望仅 [%s]", snap.PricesMissing, unpricedModel)
	}

	rows, missing, err := d.attributionRows(taskID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != unpricedModel {
		t.Fatalf("归因缺价 = %v，期望仅 [%s]", missing, unpricedModel)
	}
	var sumCost float64
	for _, a := range rows {
		sumCost += a.CostCNY
	}
	if math.Abs(sumCost-want) > 1e-9 {
		t.Fatalf("归因成本合计 = %v，期望 %v", sumCost, want)
	}
}

// TestMetricsAttributionCacheWriteMatchesSnapshot 钉住「AttributionByTask 三维成本
// 合计 == RunMetricsSnapshot.CostTotal」（新口径含 cache_write、profile≠model、
// 多模型 failover lane 按 model 切片精确求和）。
func TestMetricsAttributionCacheWriteMatchesSnapshot(t *testing.T) {
	d := openMetricsAttributionDB(t)
	defer d.Close()

	prof := "ma-ledger-prof-" + uuid.NewString()
	override := "ma-ledger-model-" + uuid.NewString()
	for _, p := range []ProfilePrice{
		{ProfileName: prof, Currency: "CNY", PerMInput: 10, PerMOutput: 20, PerMCacheRead: 1, PerMCacheWrite: 5},
		{ProfileName: override, Currency: "CNY", PerMInput: 2, PerMOutput: 3, PerMCacheRead: 0.5, PerMCacheWrite: 1},
	} {
		if err := d.SaveProfilePrice(p); err != nil {
			t.Fatal(err)
		}
		cleanupPriceKey(t, d, p.ProfileName)
	}
	taskID := metricsAttributionTaskID()
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, taskID)
		_, _ = d.Exec(`DELETE FROM token_budgets WHERE task_id=$1`, taskID)
	})

	usage := []LLMUsage{
		{TaskID: taskID, Worker: "worker", ProfileName: prof, Model: "m-a",
			InputTokens: 1000, OutputTokens: 100, CacheRead: 600, CacheWrite: 200, Status: "ok"},
		{TaskID: taskID, Worker: "worker", ProfileName: prof, Model: override,
			InputTokens: 500, OutputTokens: 50, CacheRead: 100, CacheWrite: 50, Status: "ok"},
		{TaskID: taskID, Worker: "planner", ProfileName: prof, Model: "m-a",
			InputTokens: 300, OutputTokens: 30, CacheRead: 0, CacheWrite: 100, Status: "ok"},
		{TaskID: taskID, Worker: "judge", ProfileName: prof, Model: "m-judge",
			InputTokens: 200, OutputTokens: 20, CacheRead: 50, CacheWrite: 10, Status: "ok"},
	}
	for _, u := range usage {
		if err := d.InsertLLMUsage(&u); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := d.AttributionByTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := strconv.ParseInt(taskID, 10, 64)
	snap, err := d.RunMetricsSnapshot(tid)
	if err != nil {
		t.Fatal(err)
	}
	var sumInput, sumOutput, sumRead, sumWrite int64
	var sumCost float64
	for _, a := range rows {
		sumInput += a.InputTokens
		sumOutput += a.OutputTokens
		sumRead += a.CacheRead
		sumWrite += a.CacheWrite
		sumCost += a.CostCNY
	}
	var snapInput, snapOutput, snapRead, snapWrite int64
	for _, lane := range snap.ByRole {
		snapInput += lane.InputTokens
		snapOutput += lane.OutputTokens
		snapRead += lane.CacheRead
		snapWrite += lane.CacheWrite
	}
	if sumInput != snapInput || sumOutput != snapOutput || sumRead != snapRead || sumWrite != snapWrite {
		t.Fatalf("归因 token 合计 != 快照（归因 %d/%d/%d/%d，快照 %d/%d/%d/%d）",
			sumInput, sumOutput, sumRead, sumWrite, snapInput, snapOutput, snapRead, snapWrite)
	}
	if sumWrite == 0 {
		t.Fatal("夹具必须含 cache_write（防空口径假通过）")
	}
	if len(snap.PricesMissing) != 0 {
		t.Fatalf("单价应齐全: %v", snap.PricesMissing)
	}
	if sumCost <= 0 || snap.CostTotal <= 0 {
		t.Fatalf("成本应非零: 归因=%v 快照=%v", sumCost, snap.CostTotal)
	}
	if math.Abs(sumCost-snap.CostTotal) > 1e-9 {
		t.Fatalf("归因三维成本合计 %v != RunMetricsSnapshot.CostTotal %v", sumCost, snap.CostTotal)
	}
	// 断言 cache_write 确实进了成本（按每个切片独立复算期望值，而非自证）。
	prices, err := d.ProfilePrices()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]ProfilePrice{}
	for _, p := range prices {
		byName[p.ProfileName] = p
	}
	want := 0.0
	for _, u := range usage {
		p := byName[u.Model]
		if _, ok := byName[u.Model]; !ok {
			p = byName[u.ProfileName]
		}
		want += ComputeCost(int64(u.InputTokens), int64(u.OutputTokens), int64(u.CacheRead), int64(u.CacheWrite), p)
	}
	if math.Abs(snap.CostTotal-want) > 1e-9 {
		t.Fatalf("成本合计 %v != 逐切片 ComputeCost 复算 %v（cache_write 可能漏计）", snap.CostTotal, want)
	}
}

// TestPrefixUsageInsertAndCostBreakdown 钉住纯观测账本的插入与只读聚合：
// cache_write / total_input_cost 及分 lane/模型分布，缺价显式上报。
func TestPrefixUsageInsertAndCostBreakdown(t *testing.T) {
	d := openMetricsAttributionDB(t)
	defer d.Close()

	prof := "pu-prof-" + uuid.NewString()
	if err := d.SaveProfilePrice(ProfilePrice{
		ProfileName: prof, Currency: "CNY", PerMInput: 10, PerMOutput: 20, PerMCacheRead: 1, PerMCacheWrite: 5,
	}); err != nil {
		t.Fatal(err)
	}
	cleanupPriceKey(t, d, prof)

	rows := []PrefixUsage{
		{TaskID: "pu-task-1", SessionID: "exp1-worker-i3", AgentKey: "worker", Model: "m-pu-a", Profile: prof,
			CacheRead: 600, CacheWrite: 200, InputTokens: 1000, OutputTokens: 100,
			InvalidationReason: PrefixInvalidationUnobserved},
		{TaskID: "pu-task-1", SessionID: "exp1-worker-i3", AgentKey: "worker", Model: "m-pu-unpriced", Profile: "pu-no-price",
			CacheRead: 0, CacheWrite: 100, InputTokens: 100, OutputTokens: 10},
		{TaskID: "pu-task-2", SessionID: "exp2-planner", AgentKey: "planner", Model: "m-pu-a", Profile: prof,
			CacheRead: 0, CacheWrite: 0, InputTokens: 500, OutputTokens: 50},
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_prefix_usage WHERE task_id LIKE 'pu-task-%'`) })
	for _, r := range rows {
		if err := d.InsertPrefixUsage(&r); err != nil {
			t.Fatal(err)
		}
	}
	// 窗口外的一行（days=1 不应计入）。
	if _, err := d.Exec(`INSERT INTO llm_prefix_usage(task_id, agent_key, model, profile, input_tokens, cache_write, ts)
VALUES ('pu-task-old','worker','m-pu-a',$1,9999,9999, now() - interval '10 day')`, prof); err != nil {
		t.Fatal(err)
	}

	res, err := d.PrefixCostBreakdown(1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 3 || res.InputTokens != 1600 || res.CacheWrite != 300 || res.CacheRead != 600 {
		t.Fatalf("窗口汇总不符: %+v", res)
	}
	// 有价切片：worker 1000 input / 600 read / 200 write → nonCached 200*10/1e6 + 600*1/1e6 + 200*5/1e6 = 0.0036，
	// 其中 write cost = 200*5/1e6 = 0.001；planner 500 input → 0.005；无价切片成本 0。
	wantWrite, wantTotal := 0.001, 0.0086
	if math.Abs(res.CacheWriteCost-wantWrite) > 1e-9 || math.Abs(res.TotalInputCost-wantTotal) > 1e-9 {
		t.Fatalf("成本汇总 = write %v / total %v，期望 %v / %v", res.CacheWriteCost, res.TotalInputCost, wantWrite, wantTotal)
	}
	if math.Abs(res.CacheWriteRatio-wantWrite/wantTotal) > 1e-9 {
		t.Fatalf("cache_write/total_input_cost = %v，期望 %v", res.CacheWriteRatio, wantWrite/wantTotal)
	}
	if len(res.ByLane) != 2 || len(res.ByModel) != 2 {
		t.Fatalf("分 lane/模型分布应各 2 桶: lane=%+v model=%+v", res.ByLane, res.ByModel)
	}
	if len(res.PricesMissing) != 1 || res.PricesMissing[0] != "m-pu-unpriced" {
		t.Fatalf("缺价应显式上报: %v", res.PricesMissing)
	}
	var reason string
	var bp, fp string
	if err := d.QueryRow(`SELECT COALESCE(invalidation_reason,''), breakpoint_hash, prefix_fingerprint
FROM llm_prefix_usage WHERE task_id='pu-task-1' AND model='m-pu-a'`).Scan(&reason, &bp, &fp); err != nil {
		t.Fatal(err)
	}
	if reason != PrefixInvalidationUnobserved || bp != "" || fp != "" {
		t.Fatalf("未采集字段应落稳定口径: reason=%q bp=%q fp=%q", reason, bp, fp)
	}
}
