package server

// D-15-W1 RSI 触发器单测（0.15.164）。
// 覆盖卡面：阈值边界（14/15 traces、簇 2/3、目标 1/2）+ 触发记录（提案行 +
// 审计）+ 水位节流。纯函数离线可测；扫描面走测试库夹具。
// 注意：rsi_merges / audit_events 是共享库全局表，断言一律用「基线计数法」
//（前后差值），不假设当日序号，跨运行残留安全。

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func rsiTraceN(target, class string, n int) []RSIFailureTrace {
	out := make([]RSIFailureTrace, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, RSIFailureTrace{Target: target, Class: class})
	}
	return out
}

func TestRSIClusterThresholdBoundaries(t *testing.T) {
	// 目标维度：1 目标不满（即使 20 条同簇）。
	traces := rsiTraceN("exp1", "timeout", 20)
	if ok, _ := DetectRSIFailureCluster(traces); ok {
		t.Fatal("单一目标不得触发（≥2 目标）")
	}
	// 目标边界：19 条 exp1 + 1 条 exp2 = 20 条 / 目标 2 → 触发。
	traces = append(rsiTraceN("exp1", "timeout", 19), RSIFailureTrace{Target: "exp2", Class: "timeout"})
	ok, stats := DetectRSIFailureCluster(traces)
	if !ok {
		t.Fatalf("20 条/2 目标/簇 20 应触发: %+v", stats)
	}
	// 总量边界：14 条（2 目标、簇 14）不触发；第 15 条补齐即触发。
	fourteen := append(rsiTraceN("exp1", "timeout", 13), RSIFailureTrace{Target: "exp2", Class: "timeout"})
	if ok, stats := DetectRSIFailureCluster(fourteen); ok {
		t.Fatalf("14 条不得触发: %+v", stats)
	}
	fifteen := append(fourteen, RSIFailureTrace{Target: "exp3", Class: "other"})
	if ok, stats := DetectRSIFailureCluster(fifteen); !ok || stats.MaxClusterSize != 14 || stats.TriggerClass != "timeout" {
		t.Fatalf("15 条应触发且最大簇 timeout=14: ok=%v stats=%+v", ok, stats)
	}
	// 簇边界：2 目标下全异类（每类 1）→ 最大簇 1 < 3 不触发。
	mixed := make([]RSIFailureTrace, 0, 15)
	for i := 0; i < 15; i++ {
		mixed = append(mixed, RSIFailureTrace{Target: "exp1", Class: fmt.Sprintf("c%02d", i)})
	}
	mixed[0].Target = "exp2"
	if ok, stats := DetectRSIFailureCluster(mixed); ok || stats.MaxClusterSize != 1 {
		t.Fatalf("全异类（最大簇 1）不得触发: ok=%v stats=%+v", ok, stats)
	}
	// 簇 2/3 边界：16 条 / 2 目标 / 最大簇恰 2 → 不触发。
	pair := make([]RSIFailureTrace, 0, 16)
	for i := 0; i < 14; i++ {
		pair = append(pair, RSIFailureTrace{Target: "exp1", Class: fmt.Sprintf("c%02d", i)})
	}
	pair[0].Target = "exp2"
	pair = append(pair,
		RSIFailureTrace{Target: "exp2", Class: "zz"},
		RSIFailureTrace{Target: "exp1", Class: "zz"})
	if ok, stats := DetectRSIFailureCluster(pair); ok || stats.MaxClusterSize != 2 {
		t.Fatalf("最大簇 2 不得触发: ok=%v stats=%+v", ok, stats)
	}
	// 簇 3 达标即触发（17 条 / 3 目标 / 簇 zz=3）。
	trio := append(pair, RSIFailureTrace{Target: "exp3", Class: "zz"})
	if ok, stats := DetectRSIFailureCluster(trio); !ok || stats.MaxClusterSize != 3 || stats.TriggerClass != "zz" {
		t.Fatalf("簇 3 达标应触发: ok=%v stats=%+v", ok, stats)
	}
	// 空输入安全。
	if ok, stats := DetectRSIFailureCluster(nil); ok || stats.TotalTraces != 0 {
		t.Fatalf("空输入不得触发: %+v", stats)
	}
}

// rsiInsertFailedNode 插一条带 payload 的 failed plan_nodes（复用 cc 夹具的
// exploration；payload 支持注入 failure_class 前向字段）。
func rsiInsertFailedNode(t *testing.T, f *exceptionCenterFixture, class string) {
	t.Helper()
	var nodeID int64
	if err := f.pg.QueryRow(
		`INSERT INTO exploration_nodes (exploration_id, kind, payload, state)
		 VALUES ($1, $2, jsonb_build_object('title', $3::text), 'open') RETURNING id`,
		f.task.ExpID, db.KindIntent, "rsi 触发器夹具节点",
	).Scan(&nodeID); err != nil {
		t.Fatalf("插入 exploration_nodes: %v", err)
	}
	payload := `{}`
	if class != "" {
		b, _ := json.Marshal(map[string]string{"failure_class": class})
		payload = string(b)
	}
	if _, err := f.pg.Exec(
		`INSERT INTO plan_nodes (exploration_id, node_id, kind, status, payload)
		 VALUES ($1, $2, 'step', 'failed', $3::jsonb)`,
		f.task.ExpID, nodeID, payload,
	); err != nil {
		t.Fatalf("插入 failed plan_nodes: %v", err)
	}
}

// rsiProposalBaseline 取当前提案总数（基线；首次调用顺带幂等建表——触发器
// 的 schema 是懒加载，测试断言先于首轮 sweep 时需要显式应用）。
func rsiProposalBaseline(t *testing.T, f *exceptionCenterFixture) int {
	t.Helper()
	if err := f.pg.EnsureRSIMergesSchema(); err != nil {
		t.Fatalf("应用 rsi_merges schema: %v", err)
	}
	var n int
	if err := f.pg.QueryRow(`SELECT count(*) FROM rsi_merges`).Scan(&n); err != nil {
		t.Fatalf("查提案基线: %v", err)
	}
	return n
}

func TestRSISweepProposesAndAudits(t *testing.T) {
	resetRSISweepWatermark()
	t.Cleanup(resetRSISweepWatermark)
	f1 := newExceptionCenterFixture(t, "RSI 触发-目标1", "验证失败聚类提案")
	f2 := newExceptionCenterFixture(t, "RSI 触发-目标2", "验证失败聚类提案")
	before := rsiProposalBaseline(t, f1)

	// 两个目标各插若干 failed：f1 14 条 timeout + f2 1 条 → 15 条/2 目标/簇 14。
	for i := 0; i < 14; i++ {
		rsiInsertFailedNode(t, f1, "timeout")
	}
	rsiInsertFailedNode(t, f2, "timeout")

	sc := &Scheduler{s: f1.server, pg: f1.server.m.pg, now: time.Now}
	sc.sweepRSITriggers()

	// 提案行恰增 1 条，status=proposed。
	var evoID, status string
	if err := f1.pg.QueryRow(
		`SELECT evo_id, status FROM rsi_merges ORDER BY id DESC LIMIT 1`,
	).Scan(&evoID, &status); err != nil {
		t.Fatalf("提案行应存在: %v", err)
	}
	if status != "proposed" {
		t.Fatalf("提案应为 proposed 态: %s", status)
	}
	if after := rsiProposalBaseline(t, f1); after != before+1 {
		t.Fatalf("提案应恰增 1 条: before=%d after=%d", before, after)
	}
	// 审计：该 evo_id 的 rsi.evo_proposed 恰一条（evo_id 全局唯一，跨运行安全）。
	var audits int
	if err := f1.pg.QueryRow(
		`SELECT count(*) FROM audit_events WHERE action='rsi.evo_proposed'
		 AND payload::jsonb->>'evo_id' = $1`, evoID,
	).Scan(&audits); err != nil {
		t.Fatalf("查审计: %v", err)
	}
	if audits != 1 {
		t.Fatalf("rsi.evo_proposed 审计应恰 1 条: %d", audits)
	}
	// 重复触发（水位强制推进后同数据再扫）：全局 open 提案未清 → 不重复立案。
	resetRSISweepWatermark()
	sc.sweepRSITriggers()
	if after := rsiProposalBaseline(t, f1); after != before+1 {
		t.Fatalf("重复触发不得新增提案: before=%d after=%d", before, after)
	}
}

// rsiMergeAnyOpenProposal 把现存 open 提案标记为 merged（测试夹具：清空
// 「至多一条 open」不变量的占位，让后续轮次可以再立案；顺带踩过 CAS 路径）。
func rsiMergeAnyOpenProposal(t *testing.T, f *exceptionCenterFixture) {
	t.Helper()
	var evoID string
	err := f.pg.QueryRow(
		`SELECT evo_id FROM rsi_merges WHERE status='proposed' ORDER BY id LIMIT 1`,
	).Scan(&evoID)
	if err != nil {
		return // 无 open 提案
	}
	ok, err := f.pg.MarkRSIMergeMerged(evoID, "fixturesha", "fixture", json.RawMessage(`{}`))
	if err != nil || !ok {
		t.Fatalf("夹具合并 open 提案 %s: ok=%v err=%v", evoID, ok, err)
	}
}

func TestRSISweepWatermarkThrottle(t *testing.T) {
	resetRSISweepWatermark()
	t.Cleanup(resetRSISweepWatermark)
	f := newExceptionCenterFixture(t, "RSI 水位", "验证水位节流")
	f2 := newExceptionCenterFixture(t, "RSI 水位-目标2", "验证水位节流")
	rsiMergeAnyOpenProposal(t, f) // 清掉其他测试遗留的 open 提案占位（全局至多一条 open）
	before := rsiProposalBaseline(t, f)
	// 第一轮：14 条单目标（低于总量线）——不提案。
	for i := 0; i < 14; i++ {
		rsiInsertFailedNode(t, f, "timeout")
	}
	sc := &Scheduler{s: f.server, pg: f.server.m.pg, now: time.Now}
	sc.sweepRSITriggers()

	// 水位内第二轮：补上第 15 条（跨第 2 目标，达到阈值）——若水位失效就会
	// 立刻提案，从而把「节流失效」暴露成提案行出现。
	rsiInsertFailedNode(t, f2, "timeout")
	sc.sweepRSITriggers()
	if after := rsiProposalBaseline(t, f); after != before {
		t.Fatalf("水位内第二轮不得扫描提案（节流失效）: before=%d after=%d", before, after)
	}

	// 水位推进（注入 now 前移 31min）：第三轮达到阈值即提案。
	sc2 := &Scheduler{s: f.server, pg: f.server.m.pg,
		now: func() time.Time { return time.Now().Add(31 * time.Minute) }}
	sc2.sweepRSITriggers()
	if after := rsiProposalBaseline(t, f); after != before+1 {
		t.Fatalf("水位过后达到阈值应提案恰 1 条: before=%d after=%d", before, after)
	}
}
