package server

// 二期度量（方案 v10 §6 M2/M3/M4 + loop 可计算指标）。
//
// M2 唤醒计次：观测先行、只记不拦——硬闸阈值等真实分布数据（v10 §5 X5）。
// M3 LLM 统计：缓存命中率 + 分位延迟（llm_records 现成列派生，不做直方图表）。
// M4 intent 观测计数：attempts/outcomes 列（db/exploration.go 递增/追加）。
// loop 指标：v0.9.14 只上可计算子集（假设覆盖率/策略复用率/无效循环率）；
// 缺口闭合时间与矛盾转化率依赖批次 F2/F4 的 gap 实体，届时补（§16 口径）。

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"

	"github.com/Autumn-27/artex/db"
)

// METRICS-ERR-VIS-1：度量 SQL 失败不得吞成全 0（那会把「库坏了」伪装成
// 「没有调用 / 缓存命中率 0 / 全无意图」），必须打日志并在响应里可见。
func logMetricError(what string, err error) error {
	if err != nil {
		log.Printf("[metrics] %s 失败（不降级为 0）: %v", what, err)
	}
	return err
}

// wakeCounter 是单任务的唤醒计次（进程内；重启归零——观测面，非裁决面）。
type wakeCounter struct {
	mu     sync.Mutex
	counts map[string]int64 // src（edge=图变合并 / heartbeat=心跳）→ 次数
	total  int64
}

func (w *wakeCounter) add(src string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.counts[src]++
	w.total++
}

func (w *wakeCounter) snapshot() map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]any{"total": w.total}
	for k, v := range w.counts {
		out[k] = v
	}
	return out
}

// recordPlannerWake 在 runRound 入口打点（M2）。
func (e *Engine) recordPlannerWake(taskID, src string) {
	v, _ := e.wakeStat.LoadOrStore(taskID, &wakeCounter{counts: map[string]int64{}})
	v.(*wakeCounter).add(src)
}

// llmStats GET /api/llm/records/stats —— 缓存命中率与分位延迟（M3）。
// 口径：input_tokens 已含缓存（cache_read/write 是其子集），命中率 =
// sum(cache_read)/sum(input_tokens)；分位用 percentile_cont。
// G-01（0.15.186）：来源从 llm_records 切到 llm_usage 常开账本——llm_records 是
// 门控调试录制，门关着时聚合量残缺（度量必须全量）；两表列同形，响应形状不变
// （前端零改动），另补 G-01 派生的读共享度。路径保留旧名仅为兼容。
func (s *Server) llmStats(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var total, inputSum, outputSum, cacheRead, cacheWrite, errN int64
	if err := logMetricError("llmStats 总量", pg.QueryRow(`
SELECT count(*),
       COALESCE(sum(input_tokens),0), COALESCE(sum(output_tokens),0),
       COALESCE(sum(cache_read),0), COALESCE(sum(cache_write),0),
       count(*) FILTER (WHERE status='error')
FROM llm_usage`).Scan(&total, &inputSum, &outputSum, &cacheRead, &cacheWrite, &errN)); err != nil {
		writeErr(w, 500, "LLM 用量聚合失败: "+err.Error())
		return
	}
	var p50, p95 int64
	if err := logMetricError("llmStats 分位延迟", pg.QueryRow(`
SELECT COALESCE(round(percentile_cont(0.5) WITHIN GROUP (ORDER BY latency_ms))::bigint,0),
       COALESCE(round(percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms))::bigint,0)
FROM llm_usage WHERE latency_ms > 0`).Scan(&p50, &p95)); err != nil {
		writeErr(w, 500, "LLM 延迟分位聚合失败: "+err.Error())
		return
	}
	byWorker := []map[string]any{}
	rows, err := pg.Query(`
SELECT COALESCE(worker,''), count(*),
       COALESCE(round(percentile_cont(0.5) WITHIN GROUP (ORDER BY latency_ms))::bigint,0),
       COALESCE(round(percentile_cont(0.95) WITHIN GROUP (ORDER BY latency_ms))::bigint,0),
       COALESCE(sum(input_tokens),0), COALESCE(sum(cache_read),0)
FROM llm_usage WHERE latency_ms > 0 GROUP BY 1 ORDER BY 2 DESC LIMIT 12`)
	if err != nil {
		writeErr(w, 500, "LLM 分 worker 聚合失败: "+logMetricError("llmStats by_worker", err).Error())
		return
	}
	defer rows.Close()
	for rows.Next() {
		var worker string
		var n, a, b, inTok, rdTok int64
		if err := rows.Scan(&worker, &n, &a, &b, &inTok, &rdTok); err != nil {
			writeErr(w, 500, "LLM 分 worker 扫描失败: "+logMetricError("llmStats by_worker scan", err).Error())
			return
		}
		// 0.15.12：分 worker 命中率——「哪里在漏」从猜测变成可见（口径同
		// 全局：input 已含缓存，命中率 = cache_read / input）。
		hit := 0.0
		if inTok > 0 {
			hit = float64(rdTok) / float64(inTok)
		}
		byWorker = append(byWorker, map[string]any{
			"worker": worker, "calls": n, "p50_ms": a, "p95_ms": b,
			"input_tokens": inTok, "cache_read": rdTok, "cache_hit_rate": hit,
		})
	}
	if err := rows.Err(); err != nil {
		writeErr(w, 500, "LLM 分 worker 遍历失败: "+logMetricError("llmStats by_worker rows", err).Error())
		return
	}
	hitRate := 0.0
	sharedRatio := 0.0
	if inputSum > 0 {
		hitRate = float64(cacheRead) / float64(inputSum)
	}
	var share *db.CacheShareStat
	sh, err := pg.CacheShareGlobal()
	if err != nil {
		// METRICS-ERR-VIS-1：不得把缓存共享统计失败吞成 0 冒充真实值。
		writeErr(w, 500, "缓存共享统计失败: "+logMetricError("llmStats CacheShareGlobal", err).Error())
		return
	}
	share = sh
	sharedRatio = sh.SharedRatio
	writeJSON(w, 200, map[string]any{
		"total_calls": total, "errors": errN,
		"input_tokens": inputSum, "output_tokens": outputSum,
		"cache_read": cacheRead, "cache_write": cacheWrite,
		"cache_hit_rate": hitRate,
		"shared_read_calls": func() int64 {
			if share != nil {
				return share.SharedReads
			}
			return 0
		}(),
		"shared_read_ratio": sharedRatio,
		"latency_p50_ms":    p50, "latency_p95_ms": p95,
		"by_worker": byWorker,
		"source":    "llm_usage（常开账本，成功失败都记）",
		"note":      "total=input+output；cache_read/write⊆input，只做比率不参与求和（方案 v10 §6 W9 口径）；llm_records 仅调试录制，不用于度量（G-01）",
	})
}

// loopMetrics GET /api/metrics/loop?task_id= —— 奇点循环的可计算指标子集（§16）。
// 假设覆盖率：带预测字段的意图占比；策略复用率：strategies 的 usage/hit/miss；
// 无效循环率：exhausted+blocked 终态占比。矛盾转化率/缺口闭合时间待 F2/F4。
func (s *Server) loopMetrics(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	taskIDStr := q.Get("task_id")
	taskFilter := ""
	args := []any{}
	if taskIDStr != "" {
		if id, err := strconv.ParseInt(taskIDStr, 10, 64); err == nil && id > 0 {
			taskFilter = " AND t.id=$1"
			args = append(args, id)
		}
	}
	var total, withPrediction, exhausted, blocked, done int
	if err := logMetricError("loopMetrics 意图统计", pg.QueryRow(`
SELECT count(*),
       count(*) FILTER (WHERE n.payload ? 'predicted_vulnclass' OR n.payload ? 'predicted_actions'),
       count(*) FILTER (WHERE n.state='exhausted'),
       count(*) FILTER (WHERE n.state='blocked'),
       count(*) FILTER (WHERE n.state='done')
FROM exploration_nodes n JOIN tasks t ON t.exploration_id=n.exploration_id
WHERE n.kind='intent' AND t.deleted_at IS NULL`+taskFilter, args...).
		Scan(&total, &withPrediction, &exhausted, &blocked, &done)); err != nil {
		writeErr(w, 500, "循环意图统计失败: "+err.Error())
		return
	}
	// 策略复用（全局口径——策略库跨任务共享）：usage_count 与 hit/miss 由归因链写。
	var sTotal int64
	var sUsage, sHit, sMiss int64
	if err := logMetricError("loopMetrics 策略统计", pg.QueryRow(`SELECT count(*), COALESCE(sum(usage_count),0), COALESCE(sum(hit_count),0), COALESCE(sum(miss_count),0)
FROM strategies WHERE state='active'`).Scan(&sTotal, &sUsage, &sHit, &sMiss)); err != nil {
		writeErr(w, 500, "策略复用统计失败: "+err.Error())
		return
	}
	out := map[string]any{
		"wish_coverage":        ratio(withPrediction, total),
		"wish_total":           total,
		"wish_with_prediction": withPrediction,
		"wasted_loop_rate":     ratio(exhausted+blocked, total),
		"intent_exhausted":     exhausted,
		"intent_blocked":       blocked,
		"intent_done":          done,
		"strategy_reuse": map[string]any{
			"active_strategies": sTotal, "usage": sUsage, "hit": sHit, "miss": sMiss,
			"rate": ratio64(sHit, sUsage),
		},
		// F2 矛盾检测器（0.14.1 arbiter）与 F4 gap 实体（0.14.3）已落地，
		// 待办清单清空——矛盾转化率/缺口闭合时间的可计算口径随其数据面演进。
		"pending_items": []string{},
	}
	writeJSON(w, 200, out)
}

func ratio(part, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total)
}

func ratio64(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total)
}

// taskIntentCounts 是 M4 的任务级聚合（governance 视图顺带返回；pg 由调用方传）。
func taskIntentCounts(pg *db.DB, taskID int64) map[string]any {
	if pg == nil {
		return map[string]any{}
	}
	var attempts int64
	var outcomes json.RawMessage
	if err := logMetricError("taskIntentCounts", pg.QueryRow(`
SELECT COALESCE(sum(COALESCE(attempts,0)),0), COALESCE(jsonb_agg(outcomes) FILTER (WHERE outcomes IS NOT NULL),'[]'::jsonb)
FROM exploration_nodes WHERE exploration_id=(SELECT exploration_id FROM tasks WHERE id=$1) AND kind='intent'`, taskID).Scan(&attempts, &outcomes)); err != nil {
		return map[string]any{"attempts_total": 0, "outcomes": json.RawMessage(`[]`), "error": err.Error()}
	}
	return map[string]any{"attempts_total": attempts, "outcomes": outcomes}
}
