package server

// G-08 优化顾问测试（卡面验收三条）：
//  1. 构造三组用量（低缓存命中率/单角色占比超 60%/判官成本超 20%），顾问分别
//     产出对应规则建议，metric_value 与手工聚合一致；
//  2. 建议落库可列、状态流转 open→done/ignored 只由 operator（管理接口）触发；
//  3. 顾问运行全程零 LLM 调用（llm_usage 运行前后无新增行）。

import (
	"math"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
)

var advisorSeq atomic.Int64

func advisorTaskID() string {
	return strconv.FormatInt(95_000_000_0000+advisorSeq.Add(1), 10)
}

// advisorFixture 用量行落库 + 清理登记。
func advisorFixture(t *testing.T, pg *pgdb.DB, rows []pgdb.LLMUsage) {
	t.Helper()
	for i := range rows {
		if err := pg.InsertLLMUsage(&rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]bool{}
	for i := range rows {
		ids[rows[i].TaskID] = true
	}
	t.Cleanup(func() {
		for id := range ids {
			pg.Exec(`DELETE FROM llm_usage WHERE task_id=$1`, id)
		}
	})
}

func TestAdvisorRulesFireOnFixtures(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsureLLMUsageTable(); err != nil {
		t.Fatal(err)
	}
	if err := pg.EnsureTokenAdvisorSchema(); err != nil {
		t.Fatal(err)
	}

	// 任务 A：低缓存命中率（cache_read 100 / input 1000 = 0.1 < 0.5）且调用量大
	//（30 次，稳进 Top-5）。
	taskA := advisorTaskID()
	rowsA := []pgdb.LLMUsage{}
	for i := 0; i < 30; i++ {
		rowsA = append(rowsA, pgdb.LLMUsage{TaskID: taskA, Worker: "worker", Model: "m",
			ProfileName: "p", InputTokens: 1000, OutputTokens: 10, CacheRead: 100, Status: "ok"})
	}
	// 任务 B：单角色占比 80%（worker 4×200=800 / planner 100 → 800/900≈0.889）。
	taskB := advisorTaskID()
	rowsB := []pgdb.LLMUsage{{TaskID: taskB, Worker: "planner", Model: "m",
		ProfileName: "p", InputTokens: 60, OutputTokens: 40, Status: "ok"}}
	for i := 0; i < 4; i++ {
		rowsB = append(rowsB, pgdb.LLMUsage{TaskID: taskB, Worker: "worker", Model: "m",
			ProfileName: "p", InputTokens: 120, OutputTokens: 80, Status: "ok"})
	}
	advisorFixture(t, pg, rowsA)
	advisorFixture(t, pg, rowsB)

	// 判官成本占比：判官模型单价 10 CNY/M（100k in + 50k out → 1.0+0.5=1.5），
	// 普通模型单价 2 CNY/M（100k in + 50k out → 0.2+0.1=0.3）。
	// judge 占比 = 1.5/1.8 ≈ 0.833 > 0.2。
	judgeM := "adv-judge-" + strconv.FormatInt(advisorSeq.Add(1), 10)
	plainM := "adv-plain-" + strconv.FormatInt(advisorSeq.Add(1), 10)
	t.Cleanup(func() { pg.Exec(`DELETE FROM llm_profile_prices WHERE profile_name IN ($1,$2)`, judgeM, plainM) })
	if err := pg.SaveProfilePrice(pgdb.ProfilePrice{ProfileName: judgeM, PerMInput: 10, PerMOutput: 10}); err != nil {
		t.Fatal(err)
	}
	if err := pg.SaveProfilePrice(pgdb.ProfilePrice{ProfileName: plainM, PerMInput: 2, PerMOutput: 2}); err != nil {
		t.Fatal(err)
	}
	taskC := advisorTaskID()
	advisorFixture(t, pg, []pgdb.LLMUsage{
		{TaskID: taskC, Worker: "judge", Model: judgeM, ProfileName: "pj", InputTokens: 100_000, OutputTokens: 50_000, Status: "ok"},
		{TaskID: taskC, Worker: "worker", Model: plainM, ProfileName: "pp", InputTokens: 100_000, OutputTokens: 50_000, Status: "ok"},
	})

	findings, err := EvaluateAdvisor(s.ctx, pg, 7)
	if err != nil {
		t.Fatalf("评估: %v", err)
	}
	byRule := func(rule, task string) *pgdb.AdvisorFinding {
		for i := range findings {
			if findings[i].RuleID == rule && (task == "" || findings[i].TaskID == task) {
				return &findings[i]
			}
		}
		return nil
	}
	// 规则 1：任务 A 命中，metric 与手工聚合一致（0.1）。
	f := byRule(advisorRuleLowCacheHit, taskA)
	if f == nil {
		t.Fatalf("低命中率规则未命中任务 A: %+v", findings)
	}
	if math.Abs(f.MetricValue-0.1) > 1e-9 || f.Threshold != advisorCacheHitRateMin {
		t.Fatalf("规则 1 metric 应 0.1: %+v", f)
	}
	// 规则 2：任务 B worker 命中，metric = 800/900。
	f = byRule(advisorRuleRoleDominance, taskB)
	if f == nil || f.Worker != "worker" {
		t.Fatalf("单角色占比规则未命中任务 B: %+v", findings)
	}
	if math.Abs(f.MetricValue-800.0/900.0) > 1e-9 {
		t.Fatalf("规则 2 metric 应 800/900≈0.889: %+v", f)
	}
	// 规则 5：判官占比命中。期望值不硬编码——窗口里的 llm_usage 含其它测试的
	// 数据，用「手工 SQL 聚合」（与顾问同公式、独立实现）算期望占比再对账
	//（卡面验收：metric_value 与手工 SQL 聚合一致）。
	f = byRule(advisorRuleJudgeCost, "")
	if f == nil || f.Worker != "judge" {
		t.Fatalf("判官占比规则未命中: %+v", findings)
	}
	expected := manualJudgeCostShare(t, pg, judgeM, plainM)
	if math.Abs(f.MetricValue-expected) > 1e-9 {
		t.Fatalf("规则 5 metric %v != 手工聚合 %v", f.MetricValue, expected)
	}
	if f.MetricValue <= advisorJudgeCostMax {
		t.Fatalf("夹具判官占比应 >0.2（判官单价 5 倍于普通）: %v", f.MetricValue)
	}
}

// manualJudgeCostShare 是验收用的独立手工聚合：从 llm_usage 按
// (worker, profile_name, model) 三维切片直接 SUM 各 token 列、从
// llm_profile_prices 按「model 命中优先 → profile_name 兜底」查价，
// 用 ComputeCost（nonCached = input - cache_read - cache_write）逐片计价后
// 汇总判官占比。与 db.UsageLanesByWindow 的 Go 侧聚合独立实现、同数学口径
// （D 组 5A 已把旧的「lane 内首个有价模型 × 全 lane tokens」近似改为精确聚合）。
func manualJudgeCostShare(t *testing.T, pg *pgdb.DB, judgeM, plainM string) float64 {
	t.Helper()
	prices := map[string]pgdb.ProfilePrice{}
	rows, err := pg.Query(`SELECT profile_name, per_m_input, per_m_output, per_m_cache_read, per_m_cache_write
FROM llm_profile_prices`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p pgdb.ProfilePrice
		if err := rows.Scan(&p.ProfileName, &p.PerMInput, &p.PerMOutput, &p.PerMCacheRead, &p.PerMCacheWrite); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		prices[p.ProfileName] = p
	}
	rows.Close()
	var judge, total float64
	slices, err := pg.Query(`SELECT COALESCE(NULLIF(worker,''),'(unknown)'),
COALESCE(profile_name,''), COALESCE(model,''),
SUM(input_tokens), SUM(output_tokens), SUM(cache_read), SUM(cache_write)
FROM llm_usage GROUP BY 1,2,3`)
	if err != nil {
		t.Fatal(err)
	}
	defer slices.Close()
	for slices.Next() {
		var worker, profileName, model string
		var inTok, outTok, cr, cw int64
		if err := slices.Scan(&worker, &profileName, &model, &inTok, &outTok, &cr, &cw); err != nil {
			t.Fatal(err)
		}
		p, ok := prices[model]
		if !ok {
			p, ok = prices[profileName]
		}
		if !ok {
			continue
		}
		cost := pgdb.ComputeCost(inTok, outTok, cr, cw, p)
		total += cost
		if worker == "judge" {
			judge += cost
		}
	}
	if total <= 0 {
		t.Fatal("手工聚合总成本应 >0（夹具判官/普通模型均已配价）")
	}
	return judge / total
}

func TestAdvisorPersistStatusFlowAndZeroLLM(t *testing.T) {
	_, pg := taskHallTestServer(t)
	if err := pg.EnsureTokenAdvisorSchema(); err != nil {
		t.Fatal(err)
	}
	// 零 LLM：评估前后 llm_usage 行数不变（顾问只读聚合，不产生用量）。
	var before int64
	if err := pg.QueryRow(`SELECT count(*) FROM llm_usage`).Scan(&before); err != nil {
		t.Skipf("llm_usage 不可用: %v", err)
	}
	if _, err := EvaluateAdvisor(t.Context(), pg, 7); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := pg.QueryRow(`SELECT count(*) FROM llm_usage`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("顾问运行不得产生 LLM 用量: before=%d after=%d", before, after)
	}

	// 落库 → 列表 → operator 流转。
	probe := []pgdb.AdvisorFinding{{RuleID: advisorRuleKnowledgeZero, ProfileName: "zz-scope-" + strconv.FormatInt(advisorSeq.Add(1), 10),
		MetricValue: 7, Threshold: 5, Suggestion: "测试建议", Status: pgdb.AdvisorStatusOpen}}
	start := time.Now().UTC().Format("2006-01-02")
	n, err := pg.SaveAdvisorFindings(start, start, probe)
	if err != nil || n != 1 {
		t.Fatalf("落库: %d %v", n, err)
	}
	reports, err := pg.AdvisorReports(pgdb.AdvisorStatusOpen, 0)
	if err != nil {
		t.Fatal(err)
	}
	var probeID int64
	for _, r := range reports {
		if r.RuleID == advisorRuleKnowledgeZero && r.ProfileName == probe[0].ProfileName {
			probeID = r.ID
		}
	}
	if probeID == 0 {
		t.Fatal("清单应含探针建议")
	}
	// 非法目标状态拒绝；合法流转生效。
	if err := pg.UpdateAdvisorReportStatus(probeID, "auto-resolved"); err == nil {
		t.Fatal("非法状态应拒绝")
	}
	if err := pg.UpdateAdvisorReportStatus(probeID, pgdb.AdvisorStatusIgnored); err != nil {
		t.Fatalf("流转 ignored: %v", err)
	}
	gone, err := pg.AdvisorReports(pgdb.AdvisorStatusOpen, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range gone {
		if r.ID == probeID {
			t.Fatal("ignored 后不应再出现在 open 清单")
		}
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM token_advisor_reports WHERE id=$1`, probeID) })
}

func TestAdvisorWeeklySweep(t *testing.T) {
	s, pg := taskHallTestServer(t)
	if err := pg.EnsureTokenAdvisorSchema(); err != nil {
		t.Fatal(err)
	}
	// 水位清零 → 第一轮跑（评估+落库+写水位）。
	_ = pg.SetSchedState(schedKeyAdvisorRun, "0")
	sc := newScheduler(s)
	base := time.Now()
	sc.now = func() time.Time { return base }
	sc.sweepTokenAdvisor()
	var n1 int64
	if err := pg.QueryRow(`SELECT count(*) FROM token_advisor_reports WHERE period_start=$1`,
		base.UTC().AddDate(0, 0, -7).Format("2006-01-02")).Scan(&n1); err != nil {
		t.Fatal(err)
	}
	// 节流：同一 now 第二轮零动作（不重复落库）。
	sc.sweepTokenAdvisor()
	var n2 int64
	if err := pg.QueryRow(`SELECT count(*) FROM token_advisor_reports WHERE period_start=$1`,
		base.UTC().AddDate(0, 0, -7).Format("2006-01-02")).Scan(&n2); err != nil {
		t.Fatal(err)
	}
	if n2 != n1 {
		t.Fatalf("同周第二轮不得重复落库: %d → %d", n1, n2)
	}
	// 水位到点 → 可再跑（新一周，同 period 口径下条数只增不减——新评估批次落库）。
	sc.now = func() time.Time { return base.Add(advisorRunInterval + time.Minute) }
	sc.sweepTokenAdvisor()
	var n3 int64
	if err := pg.QueryRow(`SELECT count(*) FROM token_advisor_reports WHERE period_start=$1`,
		base.UTC().AddDate(0, 0, -7).Format("2006-01-02")).Scan(&n3); err != nil {
		t.Fatal(err)
	}
	if n3 < n1 {
		t.Fatalf("水位到点后应能再产出: %d → %d", n1, n3)
	}
	t.Cleanup(func() {
		pg.Exec(`DELETE FROM token_advisor_reports WHERE period_start=$1`,
			base.UTC().AddDate(0, 0, -7).Format("2006-01-02"))
	})
}
