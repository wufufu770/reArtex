package server

// G-08 优化顾问——**确定性规则**（建议本身不可再花 token：不用 LLM 生成建议，
// 全程零 LLM 调用）。输入全是既有聚合（llm_usage 窗口聚合 + G-04 知识缓存
// 统计），G-08 自己不产生任何用量数据。
//
// 铁律（卡面）：只建议、不自动执行——不自动改配置、不自动换模型（自动改 =
// agent 改自己的成本策略，越权；改配置是 operator 的决定）。状态流转只有
// operator 在管理接口点（open → done/ignored），不自动消失。
//
// 规则词表（代码常量 + 阈值；调阈值 = 改这里 + 评审）：
//   low-cache-hit-rate    缓存命中率 <50% 且调用量 Top-5 的任务 → 查 G-02 稳定段污染
//   role-token-dominance  单角色 token 占比 >60% → 核查 G-07 降档 / G-09 瘦身
//   cache-write-heavy     cache_write 占 input 比异常高（>50%）→ 检查 Assembly Cache 失效频率
//   knowledge-zero-hit    知识缓存某 scope 写入 ≥5 条从未命中 → 查 G-04 键与查询重复度
//   judge-cost-dominance  判官成本占比 >20% → 判官档位过高或复测过多（G-07 档位）

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 规则 id（表 rule_id 列词表）。
const (
	advisorRuleLowCacheHit   = "low-cache-hit-rate"
	advisorRuleRoleDominance = "role-token-dominance"
	advisorRuleCacheWrite    = "cache-write-heavy"
	advisorRuleKnowledgeZero = "knowledge-zero-hit"
	advisorRuleJudgeCost     = "judge-cost-dominance"
)

// 规则阈值（代码常量；卡面口径：50% 命中率 / 60% 单角色占比 / 20% 判官成本）。
const (
	advisorCacheHitRateMin     = 0.5
	advisorRoleDominanceMax    = 0.6
	advisorCacheWriteMax       = 0.5
	advisorJudgeCostMax        = 0.2
	advisorKnowledgeMinEntries = 5
	advisorTopTasks            = 5 // 「调用量 Top-5」的 Top-N
)

// maxAdvisorDays 限制单次评估的窗口上界，避免手工传超大 days 扫爆分区表。
const maxAdvisorDays = 90

// EvaluateAdvisor 按规则逐条评估一个时间窗（days>0；建议全部来自 SQL 聚合与
// 既有统计，零 LLM）。返回未落库的建议列表（持久化走 SaveAdvisorFindings）。
func EvaluateAdvisor(ctx context.Context, d *db.DB, days int) ([]db.AdvisorFinding, error) {
	if days <= 0 {
		days = 7
	}
	if days > maxAdvisorDays {
		days = maxAdvisorDays
	}
	interval := fmt.Sprintf("(%d || ' days')::interval", days)
	var out []db.AdvisorFinding

	// 规则 1：缓存命中率 <50% 且调用量 Top-5 的任务（hit_rate = SUM(cache_read)/
	// SUM(input_tokens)，G-01 口径；input 已含缓存，比率 ≤1 恒成立）。
	rows, err := d.Query(fmt.Sprintf(`
SELECT COALESCE(task_id,''), COUNT(*),
       COALESCE(SUM(cache_read)::float / NULLIF(SUM(input_tokens),0), 0)
FROM llm_usage
WHERE ts >= now() - %s AND COALESCE(task_id,'') <> '' AND input_tokens > 0
GROUP BY 1
ORDER BY COUNT(*) DESC LIMIT %d`, interval, advisorTopTasks))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var taskID string
		var calls int64
		var hitRate float64
		if err := rows.Scan(&taskID, &calls, &hitRate); err != nil {
			rows.Close()
			return nil, err
		}
		if hitRate < advisorCacheHitRateMin {
			out = append(out, db.AdvisorFinding{
				RuleID: advisorRuleLowCacheHit, TaskID: taskID,
				MetricValue: hitRate, Threshold: advisorCacheHitRateMin,
				Suggestion: fmt.Sprintf("任务 %s 缓存命中率 %.0f%%（<%.0f%%，%d 次调用）：检查 G-02 稳定段是否被动态内容污染",
					taskID, hitRate*100, advisorCacheHitRateMin*100, calls),
			})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 规则 2：单角色 token 占比 >60%（input+output 合计口径，任务内分角色）。
	rows, err = d.Query(fmt.Sprintf(`
WITH tot AS (
  SELECT COALESCE(task_id,'') AS tid, SUM(input_tokens + output_tokens) AS t
  FROM llm_usage WHERE ts >= now() - %s AND COALESCE(task_id,'') <> ''
  GROUP BY 1 HAVING SUM(input_tokens + output_tokens) > 0)
SELECT u.task_id, COALESCE(NULLIF(u.worker,''),'(unknown)'),
       SUM(u.input_tokens + u.output_tokens)::float / MAX(tot.t)
FROM llm_usage u JOIN tot ON tot.tid = COALESCE(u.task_id,'')
WHERE u.ts >= now() - %s
GROUP BY u.task_id, COALESCE(NULLIF(u.worker,''),'(unknown)')
HAVING SUM(u.input_tokens + u.output_tokens)::float / MAX(tot.t) > $1`, interval, interval),
		advisorRoleDominanceMax)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var taskID, worker string
		var share float64
		if err := rows.Scan(&taskID, &worker, &share); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, db.AdvisorFinding{
			RuleID: advisorRuleRoleDominance, TaskID: taskID, Worker: worker,
			MetricValue: share, Threshold: advisorRoleDominanceMax,
			Suggestion: fmt.Sprintf("任务 %s 角色 %s token 占比 %.0f%%（>%.0f%%）：核查该角色是否该降档（G-07）或瘦身上下文（G-09）",
				taskID, worker, share*100, advisorRoleDominanceMax*100),
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 规则 3：cache_write 占 input 比异常高 → 稳定前缀频繁重建（Assembly Cache
	// 失效频率核查；input 已含 cache_write，比率 ≤1）。
	rows, err = d.Query(fmt.Sprintf(`
SELECT COALESCE(task_id,''), COALESCE(SUM(cache_write)::float / NULLIF(SUM(input_tokens),0), 0)
FROM llm_usage
WHERE ts >= now() - %s AND COALESCE(task_id,'') <> '' AND input_tokens > 0
GROUP BY 1 HAVING COALESCE(SUM(cache_write)::float / NULLIF(SUM(input_tokens),0), 0) > $1`, interval),
		advisorCacheWriteMax)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var taskID string
		var ratio float64
		if err := rows.Scan(&taskID, &ratio); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, db.AdvisorFinding{
			RuleID: advisorRuleCacheWrite, TaskID: taskID,
			MetricValue: ratio, Threshold: advisorCacheWriteMax,
			Suggestion: fmt.Sprintf("任务 %s cache_write 占 input %.0f%%（>%.0f%%）：稳定前缀频繁重建，检查 Assembly Cache 失效频率",
				taskID, ratio*100, advisorCacheWriteMax*100),
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 规则 4：知识缓存某 scope 写入 ≥5 条从未命中 → 键与查询重复度不匹配
	//（G-04 统计面；hit_count 全 0 说明重复查询没走上同一键）。
	// C8-P2-1：统计查询错误必须上抛（与规则 1/2/3/5 一致），否则 sweepTokenAdvisor
	// 会带着缺失的规则 4 建议推进 7 天水位、静默漏掉整周建议。
	stats, err := d.ListKnowledgeCacheStats()
	if err != nil {
		return nil, err
	}
	for _, s := range stats {
		scope, _ := s["scope"].(string)
		entries, _ := s["entries"].(int64)
		hits, _ := s["hits"].(int64)
		if scope == "" || entries < advisorKnowledgeMinEntries || hits > 0 {
			continue
		}
		out = append(out, db.AdvisorFinding{
			RuleID: advisorRuleKnowledgeZero, ProfileName: scope,
			MetricValue: float64(entries), Threshold: advisorKnowledgeMinEntries,
			Suggestion: fmt.Sprintf("知识缓存 scope=%s 已存 %d 条但命中 0 次：重复查询未走上同一键，检查 G-04 键归一化与查询重复度",
				scope, entries),
		})
	}

	// 规则 5：判官成本占比 >20%（priceOf 计价，db.UsageLanesByWindow 同口径）。
	lanes, _, err := d.UsageLanesByWindow(days)
	if err != nil {
		return nil, err
	}
	var judgeCost, totalCost float64
	for _, lane := range lanes {
		totalCost += lane.Cost
		if lane.Worker == "judge" {
			judgeCost += lane.Cost
		}
	}
	if totalCost > 0 && judgeCost > 0 {
		if share := judgeCost / totalCost; share > advisorJudgeCostMax {
			out = append(out, db.AdvisorFinding{
				RuleID: advisorRuleJudgeCost, Worker: "judge",
				MetricValue: share, Threshold: advisorJudgeCostMax,
				Suggestion: fmt.Sprintf("判官成本占比 %.0f%%（>%.0f%%，判官 %.2f / 全部 %.2f CNY）：判官档位过高或复测过多（G-07 便宜档）",
					share*100, advisorJudgeCostMax*100, judgeCost, totalCost),
			})
		}
	}

	periodEnd := time.Now().UTC().Format("2006-01-02")
	periodStart := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	for i := range out {
		out[i].PeriodStart, out[i].PeriodEnd = periodStart, periodEnd
	}
	return out, nil
}

// ── 每周作业（复用调度器水位，不新增常驻进程）─────────────────────────

const (
	schedKeyAdvisorRun = "token_advisor_run_last" // unix sec：节流水位
	advisorRunInterval = 7 * 24 * time.Hour       // 卡面：每周一次
)

// sweepTokenAdvisor 每周跑一次：评估 7 天窗 → 落库 → 日志摘要。
func (sc *Scheduler) sweepTokenAdvisor() {
	if sc.pg == nil {
		return
	}
	// C10-P2-3：显式错误通道——水位读错时跳过本轮、不推进 7 天水位。
	lastRaw, err := sc.readState(schedKeyAdvisorRun)
	if err != nil {
		log.Printf("[advisor] 节流水位读取失败（跳过本轮，水位不推进）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(advisorRunInterval/time.Second) {
		return
	}
	findings, err := EvaluateAdvisor(context.Background(), sc.pg, 7)
	if err != nil {
		log.Printf("[advisor] 规则评估失败（水位不推进，下轮重试）: %v", err)
		return
	}
	if len(findings) > 0 {
		start := findings[0].PeriodStart
		end := findings[0].PeriodEnd
		n, err := sc.pg.SaveAdvisorFindings(start, end, findings)
		if err != nil {
			log.Printf("[advisor] 建议落库失败（水位不推进，下轮重试）: %v", err)
			return
		}
		log.Printf("[advisor] 本周建议 %d 条（period %s ~ %s）", n, start, end)
	}
	// C7-P2-1：评估与落库均成功后才写 7 天水位（同 RunCuratorIfDue），
	// 任一步失败不推进水位 ⇒ 下轮立即重试，不会静默漏掉整周建议。
	if err := sc.pg.SetSchedState(schedKeyAdvisorRun, strconv.FormatInt(now, 10)); err != nil {
		log.Printf("[advisor] 写水位失败（下轮重试）: %v", err)
	}
}

// ── 管理接口 ─────────────────────────────────────────────────────────

// pgAdvisorReports GET /api/advisor/reports?status=open&limit=100 —— 建议清单
// （J-06 Token Intelligence 页消费）。
func (s *Server) pgAdvisorReports(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	reports, err := pg.AdvisorReports(strings.TrimSpace(r.URL.Query().Get("status")), limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"reports": reports})
}

// pgAdvisorReportStatus POST /api/advisor/reports/{id}/status {"status":"done|ignored"}
// —— 唯一的状态流转口（operator 手点；不存在自动流转）。
func (s *Server) pgAdvisorReportStatus(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "invalid id")
		return
	}
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		writeErr(w, 400, "请求体非法: "+err.Error())
		return
	}
	if err := pg.UpdateAdvisorReportStatus(id, strings.TrimSpace(body.Status)); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// pgAdvisorRun POST /api/advisor/run?days=7 —— 手动触发一次评估+落库
// （operator/排障；每周自动作业之外的入口）。
func (s *Server) pgAdvisorRun(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	// 窗口上界在 EvaluateAdvisor 内 clamp 到 maxAdvisorDays（90），
	// ?days=100000000 不会放大成全分区扫描。
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 {
		days = 7
	}
	findings, err := EvaluateAdvisor(r.Context(), pg, days)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	var saved int64
	if len(findings) > 0 {
		saved, err = pg.SaveAdvisorFindings(findings[0].PeriodStart, findings[0].PeriodEnd, findings)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"evaluated": len(findings), "saved": saved})
}
