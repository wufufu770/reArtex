package server

// RSI 失败聚类触发器（D-15-W1，0.15.164）。
//
// 卡面适配（R-4 冲突②）：Amber curator 是观察模式（0.15.40），触发信号源走
// 备选路径——plan_nodes.status='failed' 聚类（worker_knowledge 作辅证摘要，
// 后续接入）。触发**只产提案记录**（rsi_merges 行 status=proposed +
// rsi.evo_proposed 审计），绝不自动改任何文件（卡面安全要求）；提案是否成立
// 由人工 + D-15-W2 门禁决定。
//
// 阈值（卡面，纯函数可测）：7 日窗内 ≥15 条失败轨迹、≥1 个同类失败簇跨
// ≥3 条、≥2 个不同目标（exploration）三者同时满足才触发。
// 数据缺口（D-15-W0 设计第 5 节）：payload.failure_class 写径尚未落笔，
// 类别 COALESCE 归 'unknown' 单簇——语义暂退化为失败量触发，前向兼容。
//
// 水位节流：30 分钟窗口，写水位**先行**（扫描失败也等下一窗口，宁可慢
// 不可每 tick 打爆 DB——与 curator「跑完再写」相反的有意取舍，此处查询轻、
// 失败多为持续性 DB 问题）。

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// RSI 触发阈值（卡面实现要求①：聚类纯函数可测）。
const (
	RSIMinTraces         = 15 // 泛化失败轨迹总数下限
	RSIMinClusterSize    = 3  // 同类失败簇下限
	RSIMinDistinctTarget = 2  // 不同目标（exploration）数下限
)

// 扫描参数：7 日窗 + 有界 LIMIT（不可信数据面纪律：查询必须有界）。
const (
	rsiTraceWindowSQL  = "7 days"
	rsiTraceLimit      = 500
	rsiSweepInterval   = 30 * time.Minute
	rsiUnknownClass    = "unknown"
	rsiSweepActor      = "scheduler"
	rsiSweepSourceName = "rsi_trigger"
)

// RSIFailureTrace 是一条泛化失败轨迹：目标（exploration）+ 失败类别。
type RSIFailureTrace struct {
	Target string
	Class  string
}

// RSIClusterStats 是聚类统计快照（进审计 payload，可回放）。
type RSIClusterStats struct {
	TotalTraces     int    `json:"total_traces"`
	MaxClusterSize  int    `json:"max_cluster_size"`
	DistinctTargets int    `json:"distinct_targets"`
	TriggerClass    string `json:"trigger_class"`
}

// DetectRSIFailureCluster 判定失败聚类是否达到触发阈值（纯函数）：
// total≥15 && maxCluster≥3 && distinctTargets≥2 同时成立才触发。
// TriggerClass 取最大簇的类（并列取字典序最小，判定确定性）。
func DetectRSIFailureCluster(traces []RSIFailureTrace) (bool, RSIClusterStats) {
	stats := RSIClusterStats{TriggerClass: rsiUnknownClass}
	classes := map[string]int{}
	targets := map[string]bool{}
	for _, tr := range traces {
		stats.TotalTraces++
		classes[tr.Class]++
		targets[tr.Target] = true
	}
	stats.DistinctTargets = len(targets)
	maxClass := ""
	for c, n := range classes {
		if n > stats.MaxClusterSize || (n == stats.MaxClusterSize && (maxClass == "" || c < maxClass)) {
			maxClass = c
			stats.MaxClusterSize = n
		}
	}
	stats.TriggerClass = maxClass
	triggered := stats.TotalTraces >= RSIMinTraces &&
		stats.MaxClusterSize >= RSIMinClusterSize &&
		stats.DistinctTargets >= RSIMinDistinctTarget
	return triggered, stats
}

// 水位（包级：scheduler.go 只允许接线一行，状态放本文件；同包测试可复位）。
var (
	rsiSweepMu   sync.Mutex
	rsiSweepLast time.Time
)

// resetRSISweepWatermark 供测试复位水位（生产路径不调用）。
func resetRSISweepWatermark() {
	rsiSweepMu.Lock()
	rsiSweepLast = time.Time{}
	rsiSweepMu.Unlock()
}

// rsiSweepDue 判定并推进水位（30 分钟窗口，写水位先行）。纯时钟逻辑可离线测：
// 窗口内返回 false（不扫描）；窗口外/首扫返回 true 并写入新水位。
func rsiSweepDue(now time.Time) bool {
	rsiSweepMu.Lock()
	defer rsiSweepMu.Unlock()
	if !rsiSweepLast.IsZero() && now.Sub(rsiSweepLast) < rsiSweepInterval {
		return false
	}
	rsiSweepLast = now
	return true
}

// sweepRSITriggers 是 scheduler.step() 的唯一接线点（水位节流内做全量扫描）。
func (sc *Scheduler) sweepRSITriggers() {
	if sc == nil || sc.pg == nil {
		return
	}
	if !rsiSweepDue(sc.now()) {
		return
	}

	if err := sc.pg.EnsureRSIMergesSchema(); err != nil {
		log.Printf("[rsi] schema 应用失败（下一窗口重试）: %v", err)
		return
	}
	traces, err := sc.recentFailureTraces()
	if err != nil {
		log.Printf("[rsi] 失败轨迹扫描失败（下一窗口重试）: %v", err)
		return
	}
	triggered, stats := DetectRSIFailureCluster(traces)
	if !triggered {
		return
	}
	evoID, id, err := sc.proposeRSIEvolution(sc.now(), stats)
	if err != nil {
		log.Printf("[rsi] 提案登记失败（下一窗口重试）: %v", err)
		return
	}
	if id == 0 {
		// 插入冲突 = 已有 open 提案待决（uq_rsi_single_open_proposed 兜底）：
		// 同簇重复触发天然幂等，绝不重复立案。
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"evo_id": evoID, "proposal_id": id, "stats": stats,
		"note": "提案不自动改文件；合并需人工 + D-15-W2 门禁",
	})
	if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
		Action:  "rsi.evo_proposed",
		Actor:   rsiSweepActor,
		Source:  rsiSweepSourceName,
		Payload: payload,
	}); err != nil {
		// 审计失败不回滚提案（提案行本身是台账），但要留痕告警。
		log.Printf("[rsi] 审计写入失败（提案 %s 已登记）: %v", evoID, err)
	}
	log.Printf("[rsi] 失败聚类达标，登记提案 %s（stats=%+v）", evoID, stats)
}

// recentFailureTraces 拉 7 日窗失败轨迹（有界 LIMIT；类别前向兼容 unknown）。
func (sc *Scheduler) recentFailureTraces() ([]RSIFailureTrace, error) {
	rows, err := sc.pg.Query(
		`SELECT p.exploration_id::text,
		        COALESCE(NULLIF(p.payload->>'failure_class',''), '`+rsiUnknownClass+`') AS class
		 FROM plan_nodes p
		 WHERE p.status='failed' AND p.updated_at > now() - interval '`+rsiTraceWindowSQL+`'
		 ORDER BY p.id
		 LIMIT $1`, rsiTraceLimit)
	if err != nil {
		return nil, fmt.Errorf("查询失败轨迹: %w", err)
	}
	defer rows.Close()
	var traces []RSIFailureTrace
	for rows.Next() {
		var tr RSIFailureTrace
		if err := rows.Scan(&tr.Target, &tr.Class); err != nil {
			return nil, fmt.Errorf("扫描失败轨迹: %w", err)
		}
		traces = append(traces, tr)
	}
	return traces, rows.Err()
}

// proposeRSIEvolution 生成 EVO-YYYYMMDD-NNN 并登记提案行（不覆盖已存在）。
func (sc *Scheduler) proposeRSIEvolution(now time.Time, stats RSIClusterStats) (string, int64, error) {
	date := now.Format("20060102")
	n, err := sc.pg.RSIProposalCountForDate(date)
	if err != nil {
		return "", 0, err
	}
	evoID := fmt.Sprintf("EVO-%s-%03d", date, n+1)
	id, err := sc.pg.ProposeRSIMerge(evoID)
	if err != nil {
		return "", 0, err
	}
	return evoID, id, nil
}
