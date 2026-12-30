package server

// 偏锋探索工具面（EDGE 合并施工 M4/M6）。
//
// 与 biz_tools.go 同一通道（server 侧参数化工具 + hostTools 装配 + tools 表绑定
// + roleToolAllow 双闸）。绑定矩阵（默认，首插生效；advisor 策略每启动强制对齐）：
//   edge_methodologies/edge_coverage → edge, edge_exec, auto, mainagent
//   edge_consult                     → edge, auto, mainagent
//   edge_run                         → edge, auto        （mainagent 默认不绑：
//                                      任务内角色不建新任务——职责边界见方案二
//                                      §1.5；需要时在工具页显式勾选）
//   edge_activate                    → mainagent
//   edge_init_cells                  → edge_exec, auto, mainagent
//                                      （0.15.52 建格缺口修复：edge_exec 的总控
//                                      循环此前没有任何建格入口——edge_activate
//                                      只绑 mainagent，edge_dispatch 要求格点已
//                                      存在，坐标系永远建不起来，3 条运行全部
//                                      criterion_stalled 收场）
//   edge_dispatch/conclude/switch    → edge_exec
//
// 「识别者能力边界」的落点：auto（平台操作助手）能建新任务（edge_run）；
// mainagent（人机接口，任务内）只能切当前任务的打法（edge_activate）。
// 主 agent 绑了 edge_run 也不绕审批：建任务走 CreateTaskWithOptions 的同一条
// 宿主路径，guard ask 通道照常拦高危面。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/edge"
)

// ---------- 熔断状态（进程内计数 + scheduler_state 持久化口径）----------
//
// DegenerateTracker / StallTracker 是内存计数器；跨重启的连续性由 scheduler_state
// 的 JSON 键承载（fireEdgeWake 每轮读写）。重启清零的语义是「重启即人工已介入」，
// 与 role_policy lane 游标的 restart-reset 是同一取舍（文档如实声明）。
//
// arch/2.4：偏锋宿主另挂主 Loop 同款两层 agent.LoopGuard（精确签名 + 归一目标），
// 其 halt 结果一并持久化进 edge_breaker:<taskID>；edge 三熔断与七类 stop_reason
// 保留，LoopGuard 只作附加分类写 stop_detail，不删持久化状态。

// degenerateTrackerEntry 给连续退化计数器附最近更新时间（MEM-MAP-BOUND-1）。
type degenerateTrackerEntry struct {
	tracker *edge.DegenerateTracker
	at      time.Time
}

// edgeLoopGuardEntry 给每任务的宿主侧 LoopGuard 附最近活动时间（同款 TTL/容量上界）。
type edgeLoopGuardEntry struct {
	guard *agent.LoopGuard
	at    time.Time
}

var (
	edgeBreakerMu sync.Mutex
	// degenerateTrackers[taskID] 连续假设退化计数（T1：连续 ≥3 条退化 ⇒ 熔断），
	// 带 TTL/容量上界，避免长驻进程随任务数无界增长。
	degenerateTrackers = map[int64]degenerateTrackerEntry{}
	// edgeLoopGuards[taskID] 宿主侧两层 LoopGuard（与 chat lane 的 per-run 守卫
	// 同构实现；跨轮连续重复在下发工具边界由本表记账，halt 落 scheduler_state）。
	edgeLoopGuards = map[int64]edgeLoopGuardEntry{}
	// cellDispatchTrackers 不需要：attempts 持久在 edge_cells.attempts。
)

func sweepDegenerateTrackersLocked(now time.Time) {
	sweepStateMapLocked(degenerateTrackers, now, memMapStateTTL, memMapMaxTrackedKey,
		func(e degenerateTrackerEntry) time.Time { return e.at })
	sweepStateMapLocked(edgeLoopGuards, now, memMapStateTTL, memMapMaxTrackedKey,
		func(e edgeLoopGuardEntry) time.Time { return e.at })
}

// forgetEdgeTask 在任务终态立即清掉该任务的退化计数器与宿主 LoopGuard。
func forgetEdgeTask(taskID int64) {
	edgeBreakerMu.Lock()
	delete(degenerateTrackers, taskID)
	delete(edgeLoopGuards, taskID)
	edgeBreakerMu.Unlock()
}

func edgeLoopGuardFor(taskID int64) *agent.LoopGuard {
	edgeBreakerMu.Lock()
	defer edgeBreakerMu.Unlock()
	sweepDegenerateTrackersLocked(time.Now())
	e, ok := edgeLoopGuards[taskID]
	if !ok || e.guard == nil {
		e = edgeLoopGuardEntry{guard: agent.NewLoopGuard(), at: time.Now()}
		edgeLoopGuards[taskID] = e
	} else {
		e.at = time.Now()
		edgeLoopGuards[taskID] = e
	}
	return e.guard
}

// resetEdgeLoopGuardOnProgress 仅在写入新去重格点终态/新假设意图时清零宿主守卫
// （严格按 key 去重；纯备注不清零，与 agent.LoopGuard.ResetOnProgress 同口径）。
func resetEdgeLoopGuardOnProgress(taskID int64, key string) {
	edgeBreakerMu.Lock()
	defer edgeBreakerMu.Unlock()
	if e, ok := edgeLoopGuards[taskID]; ok && e.guard != nil {
		e.guard.ResetOnProgress(key)
		e.at = time.Now()
		edgeLoopGuards[taskID] = e
	}
}

// edgeBreakerState 是 scheduler_state 里持久化的熔断状态（键 edge_breaker:<taskID>）。
type edgeBreakerState struct {
	DegenerateConsecutive int    `json:"degenerate_consecutive"`
	StallLastHash         string `json:"stall_last_hash"`
	StallRounds           int    `json:"stall_rounds"`
	// arch/2.4：主 Loop 两层 LoopGuard 的持久化附加分类。
	LoopGuardHalted  bool   `json:"loopguard_halted,omitempty"`
	LoopGuardReason  string `json:"loopguard_reason,omitempty"`
	LoopGuardLayer   int    `json:"loopguard_layer,omitempty"`
	LoopGuardBlocked int    `json:"loopguard_blocked,omitempty"`
}

func edgeBreakerKey(taskID int64) string { return fmt.Sprintf("edge_breaker:%d", taskID) }
func edgeWakeKey(taskID int64) string    { return fmt.Sprintf("edge_wake:%d", taskID) }
func edgeWakeMinInterval() time.Duration { return 60 * time.Second }

func (s *Server) loadEdgeBreaker(taskID int64) *edgeBreakerState {
	st := &edgeBreakerState{}
	if s.m == nil || s.m.pg == nil {
		return st
	}
	// P2-48：熔断状态与 edge_wake 水位统一落 scheduler_state（而非 settings）。
	raw, err := s.m.pg.GetSchedState(edgeBreakerKey(taskID))
	if err != nil {
		log.Printf("[edge] task %d 读熔断状态失败: %v", taskID, err)
		return st
	}
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), st)
	}
	return st
}

func (s *Server) saveEdgeBreaker(taskID int64, st *edgeBreakerState) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	b, _ := json.Marshal(st)
	if err := s.m.pg.SetSchedState(edgeBreakerKey(taskID), string(b)); err != nil {
		log.Printf("[edge] task %d 写熔断状态失败: %v", taskID, err)
	}
}

// observeEdgeHostTool 把偏锋宿主重复动作过主 Loop 同款两层 LoopGuard。
// 命中硬拦/目标切换时保留七类 stop_reason（层 2 归 criterion_stalled、层 1
// 升级归 operator_guard），把 loopguard 判定作为附加分类写 stop_detail 与
// scheduler_state；不清掉 edge 三熔断与原有审计链。
func (s *Server) observeEdgeHostTool(taskID int64, tool string, in []byte) agent.LoopVerdict {
	g := edgeLoopGuardFor(taskID)
	v := g.Observe(tool, in)
	if !v.Block {
		return v
	}
	reason := db.StopReasonOperatorGuard
	if v.Layer == 2 {
		reason = db.StopReasonStalled
	}
	if s.m != nil && s.m.pg != nil {
		if run, err := s.m.pg.OpenEdgeRun(taskID); err == nil && run != nil {
			_ = s.m.pg.ConcludeEdgeRun(run.ID, reason, map[string]any{
				"reason":    v.Message,
				"loopguard": map[string]any{"halt": true, "layer": v.Layer, "switch_intent": v.SwitchIntent},
			})
		}
		st := s.loadEdgeBreaker(taskID)
		st.LoopGuardHalted = true
		st.LoopGuardReason = v.Message
		st.LoopGuardLayer = v.Layer
		st.LoopGuardBlocked = g.BlockedCount()
		s.saveEdgeBreaker(taskID, st)
		s.appendEdgeAudit("edge-circuit-breaker", tool,
			fmt.Sprintf("task=%d loopguard 熔断 layer=%d", taskID, v.Layer),
			map[string]any{"task_id": taskID, "breaker": "loopguard", "layer": v.Layer, "stop_reason": reason})
	}
	return v
}

// clearEdgeLoopGuardHalt 在开启一条新偏锋运行时清掉上一条运行的 LoopGuard halt
// 标记与进程内计数（新运行是新策略，不继承上一轮的熔断结论）。
func (s *Server) clearEdgeLoopGuardHalt(taskID int64) {
	edgeBreakerMu.Lock()
	delete(edgeLoopGuards, taskID)
	edgeBreakerMu.Unlock()
	if s.m != nil && s.m.pg != nil {
		if st := s.loadEdgeBreaker(taskID); st.LoopGuardHalted {
			st.LoopGuardHalted = false
			st.LoopGuardReason = ""
			st.LoopGuardLayer = 0
			st.LoopGuardBlocked = 0
			s.saveEdgeBreaker(taskID, st)
		}
	}
}

// edgeEvidenceStopDetail 把偏锋产出的证据格式口径（与主 Loop 同一
// evidence.Store.Record/Bind）附进 stop_detail，供判据触发率与证据可比性对账。
func (s *Server) edgeEvidenceStopDetail(taskID int64, base map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	if s.m == nil || s.m.pg == nil {
		out["evidence_format"] = "unavailable"
		return out
	}
	ev, err := s.m.pg.EdgeEvidenceSummary(taskID)
	if err != nil {
		log.Printf("[edge] task %d 证据格式汇总失败: %v", taskID, err)
		out["evidence_format"] = "unavailable"
		return out
	}
	out["evidence_format"] = ev.Format
	out["evidence_total"] = ev.Total
	out["evidence_bound"] = ev.Bound
	out["evidence_non_conforming"] = ev.NonConforming
	return out
}

// checkEdgeAutoEntry 在自动切入路径上前置三条件强门槛 + 单任务 ≤1 次持久化额度。
// 任何读库错误 fail-closed 拒绝；taskID 必须由服务端从运行上下文推导，不得采信工具入参。
// 手动路径仅限带 operator 身份的 HTTP 面（POST /api/edge/run）；纯 agent 工具面
// （edge_run / edge_activate）一律经本函数判定，工具入参里的 auto 不再被接受（B-3）。
func (s *Server) checkEdgeAutoEntry(taskID int64) (db.EdgeAutoGateConditions, error) {
	cond := db.EdgeAutoGateConditions{}
	if taskID <= 0 {
		return cond, fmt.Errorf("自动切入必须锚定一个已存在的任务")
	}
	// 卡1 + 卡2/P1-20：edge_run 管 agent 工具面（agent/budget.go:280 按工具名判），
	// pianfeng 管服务端自动切入通道总开关；两者为「任一 false 即拒」的 AND 语义，
	// 前置在既有强门槛/额度领取之前。人工手动切入 POST /api/edge/run 不经本函数。
	if !db.FeatureEnabled("edge_run") || !db.FeatureEnabled("pianfeng") {
		return cond, fmt.Errorf("偏锋自动切入功能开关已关闭（feature_disabled:edge_run 或 feature_disabled:pianfeng）；人工手动切入不受本闸门限制")
	}
	cond, err := s.m.pg.EvaluateEdgeAutoGate(taskID)
	if err != nil {
		return cond, err
	}
	if !cond.Allowed() {
		return cond, fmt.Errorf("自动切入强门槛未满足（常规高优意图清空=%v、连续无进展=%d/%d、可用预算充足=%v）",
			cond.RegularHighPriorityCleared, cond.NoProgressStreak, db.EdgeAutoNoProgressRounds, cond.BudgetSufficient)
	}
	// ARCH-3.2：三档门槛叠在 2.4 自动切入强门槛之上（默认 strict_manual 仅允许人工切入）；
	// 读全局冻结失败一律 fail-closed，且放行前不领取单任务 ≤1 次额度。
	frozen, err := s.m.pg.GlobalExpansionFrozen()
	if err != nil {
		return cond, fmt.Errorf("读全局二级扩展冻结失败: %w", err)
	}
	tier := db.CachedExpansionTier()
	allowed, reason := db.EvaluateExpansionGate(db.ExpansionGateInput{
		Tier:              tier,
		GlobalFrozen:      frozen,
		BudgetSufficient:  cond.BudgetSufficient && !frozen,
		NoProgressReached: cond.NoProgressStreak >= db.EdgeAutoNoProgressRounds,
		SharedCacheMiss:   true, // 偏锋自动切入不消费 CVE/peak 共享缓存
		HighValue:         true, // 2.4 三条件（高优清空 + 连续无进展 + 预算充足）已构成自动切入高价值门槛
	})
	if !allowed {
		return cond, fmt.Errorf("三档门槛 %s 拒绝偏锋自动切入（%s）；手动切入不受本闸门限制", tier, reason)
	}
	used, err := s.m.pg.EdgeAutoEntryUsed(taskID)
	if err != nil {
		return cond, fmt.Errorf("读自动切入额度失败: %w", err)
	}
	if used {
		return cond, fmt.Errorf("任务 #%d 已用过 1 次自动切入额度；再次切入请手动触发", taskID)
	}
	claimed, err := s.m.pg.ClaimEdgeAutoEntry(taskID)
	if err != nil {
		return cond, fmt.Errorf("领取自动切入额度失败: %w", err)
	}
	if !claimed {
		return cond, fmt.Errorf("任务 #%d 已用过 1 次自动切入额度；再次切入请手动触发", taskID)
	}
	return cond, nil
}

// edgeToolAnchor 从服务端 RunInfo 推导 edge_exec 工具的目标任务身份，
// 拒绝模型自报的跨任务 task_id（fail-closed）。
func (s *Server) edgeToolAnchor(ctx context.Context, requested int64) (int64, error) {
	anchor, err := s.edgeRunAnchorFromContext(ctx)
	if err != nil {
		return 0, err
	}
	if anchor <= 0 {
		return 0, fmt.Errorf("edge 执行工具缺少运行上下文任务身份（fail-closed）")
	}
	if requested > 0 && requested != anchor {
		return 0, fmt.Errorf("task_id=%d 与运行上下文归属任务 #%d 不一致，拒绝跨任务下发/收尾", requested, anchor)
	}
	return anchor, nil
}

// edgeRunAnchorFromContext 从服务端工具调用上下文推导门槛/额度归属任务，
// 绝不使用工具入参里的 auto / source_task_ids / parentID（P0-4）：
//   - RunInfo.TaskID > 0：取本次运行所属任务；
//   - 否则 RunInfo.IntentID > 0：按 exploration_nodes JOIN tasks 反查意图归属任务；
//   - 其余（空 ctx / 纯会话 / 无任务身份）返回 0 ⇒ checkEdgeAutoEntry fail-closed 拒绝。
//
// RunInfo 由宿主在各 run 入口挂上 ctx，模型输入碰不到（见 server/actiongate_taskof.go）。
func (s *Server) edgeRunAnchorFromContext(ctx context.Context) (int64, error) {
	if ctx == nil || s.m == nil || s.m.pg == nil {
		return 0, fmt.Errorf("无法从运行上下文推导自动切入门槛归属任务")
	}
	ri := agent.RunInfoFrom(ctx)
	if ri.TaskID > 0 {
		return ri.TaskID, nil
	}
	if ri.IntentID > 0 {
		var taskID int64
		if err := s.m.pg.QueryRow(`SELECT t.id
			FROM exploration_nodes n
			JOIN tasks t ON t.exploration_id = n.exploration_id
			WHERE n.id = $1 AND n.kind = 'intent' AND t.deleted_at IS NULL`,
			ri.IntentID).Scan(&taskID); err != nil {
			return 0, fmt.Errorf("按意图 #%d 反查自动切入归属任务失败: %w", ri.IntentID, err)
		}
		if taskID <= 0 {
			return 0, fmt.Errorf("按意图 #%d 未找到归属任务", ri.IntentID)
		}
		return taskID, nil
	}
	return 0, nil
}

// refundEdgeAutoEntry 在领取单任务 ≤1 次额度后建任务失败时返还额度（P2-55 最小收口）。
// 仅在本次调用刚领到额度（ClaimEdgeAutoEntry 返回 true）且随后 StartEdgeExploration
// 返回错误时调用，不会误删他人已领的额度。
func (s *Server) refundEdgeAutoEntry(taskID int64) {
	if taskID <= 0 || s.m == nil || s.m.pg == nil {
		return
	}
	if _, err := s.m.pg.Exec(`DELETE FROM scheduler_state WHERE key=$1 AND value='1'`,
		"edge_auto_entry:"+strconv.FormatInt(taskID, 10)); err != nil {
		log.Printf("[edge] task %d 返还自动切入额度失败: %v", taskID, err)
	}
}

// ---------- 工具全集与种子 ----------

// edgeTools 返回偏锋工具全集（进 hostTools 装配面）。
func (s *Server) edgeTools() []actool.CoreTool {
	return []actool.CoreTool{
		s.toolEdgeMethodologies(),
		s.toolEdgeCoverage(),
		s.toolEdgeConsult(),
		s.toolEdgeRun(),
		s.toolEdgeActivate(),
		s.toolEdgeInitCells(),
		s.toolEdgeDispatch(),
		s.toolEdgeConclude(),
		s.toolEdgeSwitch(),
	}
}

// seedEdgeTools 播种偏锋工具 + 默认绑定（首插生效）+ edge_exec 运行策略
// （serial+by_task+1：同一任务的偏锋轮串行、跨任务互不合并——与 bizmodeler 同款）。
func (s *Server) seedEdgeTools() {
	const refreshFlag = "edge_tools_seed_v1"
	bind := map[string][]string{
		"edge_methodologies": {"edge", "edge_exec", "auto", "mainagent"},
		"edge_coverage":      {"edge", "edge_exec", "auto", "mainagent"},
		"edge_consult":       {"edge", "auto", "mainagent"},
		"edge_run":           {"edge", "auto"},
		"edge_activate":      {"mainagent"},
		"edge_init_cells":    {"edge_exec", "auto", "mainagent"},
		"edge_dispatch":      {"edge_exec"},
		"edge_conclude":      {"edge_exec"},
		"edge_switch":        {"edge_exec"},
	}
	for _, t := range s.edgeTools() {
		schema, _ := json.Marshal(t.InputSchema())
		agents, _ := json.Marshal(bind[t.Name()])
		_ = s.m.PG().SeedTool(t.Name(), t.Description(), schema, agents)
	}
	if v, _, _ := s.m.pg.GetSetting(refreshFlag); v != "true" {
		_ = s.m.pg.SetSetting(refreshFlag, "true")
	}
	// edge_exec 的触发运行策略（agents 表列，builtin 行可直接写——triggers.go 的
	// 限制只管 HTTP 建触发器，不管运行策略）：serial + by_task + 1。
	if err := s.m.pg.SetAgentTriggerBehavior("edge_exec", "serial", "by_task", 1); err != nil {
		log.Printf("[edge] edge_exec 运行策略设置失败: %v", err)
	}
	agent.InvalidateAssembly()
}

// ---------- 只读组 ----------

// toolEdgeMethodologies 列出方法论注册表。
func (s *Server) toolEdgeMethodologies() actool.CoreTool {
	return roTool("edge_methodologies",
		"列出偏锋探索的方法论注册表：每条的判据类型（覆盖/收敛/穷举/耗尽/衰减）、上限参数、证据等级、启用状态与优先级。三级隐喻条目没有判据——启发式给方向，判据给终止条件，两者来源分开。",
		objSchema(map[string]any{}),
		func(context.Context, json.RawMessage) (actool.Result, error) {
			all := edge.ListAll()
			out := make([]map[string]any, 0, len(all))
			for _, m := range all {
				row := map[string]any{
					"id": m.ID, "name": m.Name, "tier": m.Tier,
					"evidence_grade": string(m.EvidenceGrade), "summary": m.Summary,
					"enabled": m.Enabled, "priority": m.Priority,
					"heuristic_tags": m.HeuristicTags,
				}
				if m.Criterion != nil {
					row["criterion"] = m.Criterion
				}
				out = append(out, row)
			}
			return jsonResult(map[string]any{"methodologies": out})
		})
}

// toolEdgeCoverage 查任务的格点覆盖与判据进度。
func (s *Server) toolEdgeCoverage() actool.CoreTool {
	return roTool("edge_coverage",
		"查指定任务的偏锋格点覆盖与判据进度：格点状态（open/dispatched/confirmed/disproven/folded）、尝试数、判据状态 JSON、未收尾运行的判据轨迹。终态格点数 / 总格点数就是判据完成度的机械口径。",
		objSchema(map[string]any{"task_id": map[string]any{"type": "integer", "description": "任务 id（必填）"}}, "task_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID int64 `json:"task_id"`
			}
			_ = json.Unmarshal(in, &a)
			cells, err := s.m.pg.ListEdgeCells(a.TaskID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			run, err := s.m.pg.OpenEdgeRun(a.TaskID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			edgeMode, methID, _ := s.m.pg.TaskEdgeFields(a.TaskID)
			terminal, dispatched := 0, 0
			for _, c := range cells {
				if c.State == db.EdgeCellConfirmed || c.State == db.EdgeCellDisproven || c.State == db.EdgeCellFolded {
					terminal++
				}
				if c.State == db.EdgeCellDispatched {
					dispatched++
				}
			}
			total := len(cells)
			progress := 0.0
			if total > 0 {
				progress = float64(terminal) / float64(total)
			}
			return jsonResult(map[string]any{
				"task_id": a.TaskID, "edge_mode": edgeMode, "methodology_id": methID,
				"cells_total": total, "cells_terminal": terminal, "cells_dispatched": dispatched,
				"criterion_progress": progress, "cells": cells,
				"open_run": run,
			})
		})
}

// ---------- 咨询与发起 ----------

// toolEdgeConsult 轻量咨询（留痕，不建任务不落图）。
func (s *Server) toolEdgeConsult() actool.CoreTool {
	return wrTool("edge_consult",
		"轻量偏锋咨询：返回启用方法论清单（判据+上限参数）与指定任务的覆盖缺口（未开格点），你在回复里据此给出方法论建议与候选假设。不建任务、不写探索图——候选假设被用户认可后再用 edge_run（独立任务）或 edge_activate（当前任务）升级。每次调用留痕。",
		objSchema(map[string]any{
			"task_id": map[string]any{"type": "integer", "description": "目标任务 id（可选；传了附带覆盖缺口分析）"},
			"focus":   strParam("关注面一句话（可选，如「登录与权限」）——写进留痕"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID int64  `json:"task_id"`
				Focus  string `json:"focus"`
			}
			_ = json.Unmarshal(in, &a)
			out := map[string]any{"methodologies": edge.ListEnabled()}
			if a.TaskID > 0 {
				cells, err := s.m.pg.ListEdgeCells(a.TaskID)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				openCells := []string{}
				for _, c := range cells {
					if c.State == db.EdgeCellOpen {
						openCells = append(openCells, c.CellID)
					}
				}
				out["task_id"] = a.TaskID
				out["open_cells"] = openCells
				out["cells_total"] = len(cells)
			}
			s.appendEdgeAudit("edge-consult", "edge_consult",
				fmt.Sprintf("task=%d focus=%s", a.TaskID, a.Focus),
				map[string]any{"task_id": a.TaskID, "focus": a.Focus})
			return jsonResult(out)
		})
}

// StartEdgeExploration 是发起偏锋探索的宿主函数（0.15.2 抽取：edge_run 工具与
// REST POST /api/edge/run 共用同一条链——CreateTask(edge 类别,不限时) →
// edge_mode → StartEdgeRun → 绑会话播报 → launchTask → 执行体排队）。
func (s *Server) StartEdgeExploration(goal, description, methodologyID string, companyIDs, sourceTaskIDs []int64, confirmCompanyScope ...bool) (int64, int64, error) {
	// 方法论校验：必须已注册且启用（agent/REST 都不得自选未启用的条目）。
	if methodologyID != "" {
		if m, ok := edge.Get(methodologyID); !ok || !m.Enabled {
			return 0, 0, fmt.Errorf("方法论 %q 未注册或未启用（edge_methodologies 查清单）", methodologyID)
		}
	} else if enabled := edge.ListEnabled(); len(enabled) > 0 {
		methodologyID = enabled[0].ID
	}
	category, err := s.m.pg.TaskCategoryByName(db.TaskCategoryEdgeExploration)
	if err != nil || category == nil {
		return 0, 0, fmt.Errorf("「偏锋探索」任务类别不存在（种子缺失）")
	}
	// P1-7：edge_run 工具与 REST POST /api/edge/run 共用同一 fail-closed 口径：
	// 显式 company_ids → 来源任务继承 → 唯一企业快照 + 显式确认 → ErrScopeRequired。
	confirm := len(confirmCompanyScope) > 0 && confirmCompanyScope[0]
	companyIDs, scopeErr := s.resolveTaskCompanyScope(companyIDs, sourceTaskIDs, confirm)
	if scopeErr != nil {
		return 0, 0, scopeErr
	}
	t, err := s.m.CreateTaskWithOptions(description, goal, db.TaskCreateOptions{
		CategoryID:         &category.ID,
		CompanyIDs:         companyIDs,
		SourceTaskIDs:      sourceTaskIDs,
		CompanyScopeSource: "agent", CompanyScopeReason: "偏锋探索按服务端门槛锚点继承 scope",
		// timeout 0 = 不限时（无预算上限：任务层不设墙钟；终止靠判据+熔断+人设兜底）。
		TimeoutSeconds: 0,
	})
	if err != nil {
		return 0, 0, err
	}
	taskID, _ := strconv.ParseInt(t.ID, 10, 64)
	if taskID <= 0 {
		return 0, 0, fmt.Errorf("task id 解析失败")
	}
	if err := s.m.pg.SetTaskEdgeMode(taskID, true, methodologyID); err != nil {
		log.Printf("[edge] task %d 写 edge_mode 失败: %v", taskID, err)
	}
	// 新运行是新策略：清掉上一条运行持久化的 LoopGuard halt 与进程内计数。
	s.clearEdgeLoopGuardHalt(taskID)
	runID, err := s.m.pg.StartEdgeRun(taskID, methodologyID)
	if err != nil {
		log.Printf("[edge] task %d 开运行失败: %v", taskID, err)
	}
	// 会话里发起的 edge_run：绑回发起会话并播报（与 spawn_task 同款 UX）。
	if sessID, convID := s.bindSpawnedTaskToSession(context.Background(), taskID); sessID > 0 {
		s.announceSpawnedTask(sessID, taskID, convID, description, goal)
	}
	// 共享建后流程：seed + 目标分解 + engine.Run（与 spawn_task/HTTP 建任务同一条）。
	s.launchTask(t, description+" "+goal, false)
	// 拉起执行体：per-agent FIFO 队列（serial+by_task），首轮总控。
	s.StartTriggeredRun("edge_exec", "偏锋探索启动",
		fmt.Sprintf("【偏锋探索】任务 #%d 已启动，方法论=%s。请开始总控：先用 edge_init_cells 按方法论建立格点坐标系（edge_dispatch 对不存在的格点也会自动建格），下发第一批偏锋假设（edge_dispatch），并持续对账判据进度。", taskID, methodologyID),
		taskID, true, description, goal)
	s.appendEdgeAudit("edge-run", "edge_run",
		fmt.Sprintf("task=%d methodology=%s run=%d", taskID, methodologyID, runID),
		map[string]any{"task_id": taskID, "methodology_id": methodologyID, "run_id": runID})
	return taskID, runID, nil
}

// toolEdgeRun 发起一次完整偏锋任务（auto/edge 的路径）。
//
// P0-4：本工具是纯 agent 通道，没有 operator 身份，因此**一律按自动切入强门槛判定**，
// 不接受模型自报的 auto=false「手动」豁免，也不把 source_task_ids[0] 当门槛/额度锚点。
// 门槛归属任务从服务端运行上下文（RunInfo.TaskID / IntentID 反查）推导；无法推导即
// fail-closed 拒绝。人工手动发起只走带 operator 身份的 HTTP POST /api/edge/run。
func (s *Server) toolEdgeRun() actool.CoreTool {
	return wrTool("edge_run",
		"发起一次完整偏锋探索：建独立任务（类别=偏锋探索、不限时）并启动「偏锋探索·执行」做总控——它查判据进度、下发偏锋假设、判完成。无上限模式取消的是探索量上限；scope 边界、职责分离、审批、流量录制、审计链一条都不动。methodology_id 从 edge_methodologies 里选（不传用优先级最高的启用条目）。本工具调用一律须满足自动切入强门槛（归属当前运行上下文所属任务，单任务 ≤1 次）；人工手动发起请走 operator 面。",
		objSchema(map[string]any{
			"goal":            strParam("任务目标一句话（必填，如「对 example.com 的登录与权限面做偏锋探索」）"),
			"description":     strParam("任务描述/范围说明（必填）"),
			"methodology_id":  strParam("方法论 id（可选；不传用轮换表首位）"),
			"source_task_ids": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "只读继承的来源任务 id（可选；仅用于只读资产范围继承，绝不作为门槛/额度锚点）"},
		}, "goal", "description"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(in, &raw); err == nil {
				if _, present := raw["company_ids"]; present {
					return actool.Errorf("edge_run 不接受模型自报 company_ids：企业 scope 仅由服务端门槛锚点任务继承"), nil
				}
			}
			var a struct {
				Goal          string  `json:"goal"`
				Description   string  `json:"description"`
				MethodologyID string  `json:"methodology_id"`
				SourceTaskIDs []int64 `json:"source_task_ids"`
			}
			_ = json.Unmarshal(in, &a)
			parentID, err := s.edgeRunAnchorFromContext(ctx)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			// 不读 auto 入参：纯 agent 工具面一律过自动门槛，门槛锚点只来自服务端上下文。
			cond, err := s.checkEdgeAutoEntry(parentID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			s.appendEdgeAudit("edge-run", "edge_auto_run",
				fmt.Sprintf("parent=%d streak=%d remaining=%d", parentID, cond.NoProgressStreak, cond.RemainingMainTokens),
				map[string]any{"parent_task_id": parentID, "auto": true, "anchor_source": "run_context", "conditions": cond})
			// 门槛锚点任务同时是 scope 继承来源（0 Token，绝不猜测目标范围；
			// B-1：不从模型入参读取 company_ids）。
			sources := append(append([]int64(nil), a.SourceTaskIDs...), parentID)
			companyIDs, serr := s.m.pg.InheritTaskCompanyIDs([]int64{parentID})
			if serr != nil {
				s.refundEdgeAutoEntry(parentID)
				return actool.Errorf("读取门槛锚点任务企业 scope 失败: " + serr.Error()), nil
			}
			taskID, runID, err := s.StartEdgeExploration(a.Goal, a.Description, a.MethodologyID, companyIDs, sources)
			if err != nil {
				s.refundEdgeAutoEntry(parentID)
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("偏锋任务 #%d 已创建（方法论=%s，运行 #%d），执行体已排队。", taskID, a.MethodologyID, runID)), nil
		})
}

// toolEdgeActivate 任务内热切偏锋模式（mainagent 的路径）。
// B-3：纯 agent 通道无 operator 身份，一律按自动切入强门槛判定；不接受模型自报
// 的 auto 入参，任务锚点只从服务端 RunInfo 推导，失败返还单任务 ≤1 次额度。
func (s *Server) toolEdgeActivate() actool.CoreTool {
	return wrTool("edge_activate",
		"把当前运行上下文所属任务切到偏锋模式：须满足自动切入强门槛（三条件 + 三档门槛 + 单任务 ≤1 次额度），任务类别热改为「偏锋探索」（worker 下一条意图即带偏锋纪律段，无需重建 agent bundle），并可选指定方法论与建立格点。已有的预算、格点、在飞意图都还在——偏锋只是给 planner 换一套选格点策略与判据。人工免门槛热切请走 operator 面。",
		objSchema(map[string]any{
			"task_id":        map[string]any{"type": "integer", "description": "任务 id（须与当前运行上下文所属任务一致，用于防错配）"},
			"methodology_id": strParam("方法论 id（可选；不传保持/用轮换表首位）"),
			"cells": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "要初始化的格点 id 清单（可选，如 [\"auth:uca-1\",\"auth:uca-2\"]；不传则只切模式不建格）"},
		}, "task_id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(in, &raw); err == nil {
				if _, present := raw["auto"]; present {
					return actool.Errorf("edge_activate 不接受模型自报 auto：纯 agent 工具面一律经自动切入强门槛判定"), nil
				}
			}
			var a struct {
				TaskID        int64    `json:"task_id"`
				MethodologyID string   `json:"methodology_id"`
				Cells         []string `json:"cells"`
			}
			_ = json.Unmarshal(in, &a)
			anchor, err := s.edgeRunAnchorFromContext(ctx)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if anchor <= 0 {
				return actool.Errorf("无法从运行上下文推导偏锋热切归属任务（fail-closed）"), nil
			}
			if a.TaskID > 0 && a.TaskID != anchor {
				return actool.Errorf(fmt.Sprintf("task_id=%d 与运行上下文归属任务 #%d 不一致，拒绝跨任务热切", a.TaskID, anchor)), nil
			}
			taskID := anchor
			t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
			if !ok {
				return actool.Errorf("task 不存在: " + strconv.FormatInt(taskID, 10)), nil
			}
			cond, err := s.checkEdgeAutoEntry(taskID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			s.appendEdgeAudit("edge-run", "edge_auto_activate",
				fmt.Sprintf("task=%d streak=%d remaining=%d", taskID, cond.NoProgressStreak, cond.RemainingMainTokens),
				map[string]any{"task_id": taskID, "auto": true, "anchor_source": "run_context", "conditions": cond})
			refund := func() { s.refundEdgeAutoEntry(taskID) }
			// 方法论解析：显式 > 任务存量 > 轮换表首位。
			methID := a.MethodologyID
			if methID == "" {
				if _, cur, ok := s.m.pg.TaskEdgeFields(taskID); ok && cur != "" {
					methID = cur
				}
			}
			if methID != "" {
				if m, ok := edge.Get(methID); !ok || !m.Enabled {
					refund()
					return actool.Errorf(fmt.Sprintf("方法论 %q 未注册或未启用", methID)), nil
				}
			} else if enabled := edge.ListEnabled(); len(enabled) > 0 {
				methID = enabled[0].ID
			}
			// ① 热改类别（SetTaskCategory 持 taskStateMu 刷内存态，下一轮即生效）。
			category, err := s.m.pg.TaskCategoryByName(db.TaskCategoryEdgeExploration)
			if err != nil || category == nil {
				refund()
				return actool.Errorf("「偏锋探索」任务类别不存在"), nil
			}
			cid := category.ID
			if _, err := s.m.SetTaskCategory(strconv.FormatInt(taskID, 10), &cid); err != nil {
				refund()
				return actool.Errorf(err.Error()), nil
			}
			// ② 写 edge 字段（与类别互为兜底：单列损坏另一列仍表达模式）。
			if err := s.m.pg.SetTaskEdgeMode(taskID, true, methID); err != nil {
				log.Printf("[edge] task %d 写 edge_mode 失败: %v", taskID, err)
			}
			// ③ 初始化格点（幂等）+ 开运行行（任务内模式也记判据轨迹）。
			for _, c := range a.Cells {
				_ = s.m.pg.UpsertEdgeCell(taskID, c, methID, map[string]any{})
			}
			if run, _ := s.m.pg.OpenEdgeRun(taskID); run == nil {
				s.clearEdgeLoopGuardHalt(taskID)
				if _, err := s.m.pg.StartEdgeRun(taskID, methID); err != nil {
					log.Printf("[edge] task %d 开运行失败: %v", taskID, err)
				}
			}
			s.appendEdgeAudit("edge-run", "edge_activate",
				fmt.Sprintf("task=%d methodology=%s cells=%d", taskID, methID, len(a.Cells)),
				map[string]any{"task_id": taskID, "methodology_id": methID, "cells": a.Cells})
			_ = t
			return actool.Text(fmt.Sprintf("任务 #%d 已切偏锋模式（类别=偏锋探索，方法论=%s，格点 %d 个）。worker 下一条意图即带偏锋纪律段。", taskID, methID, len(a.Cells))), nil
		})
}

// toolEdgeInitCells 初始化/扩充格点坐标系（0.15.52：建格缺口修复）。
//
// 为什么存在：StartEdgeExploration 的启动词一直让 edge_exec「建立格点坐标系」，
// 但它的工具箱里没有任何建格入口——edge_activate（带 cells 参数）只绑
// mainagent，edge_dispatch 要求格点已存在。实测 3 条偏锋运行全部卡死在
// cells_total=0（判据哈希恒定 ⇒ criterion_stalled 熔断收场，worker 判据轨迹
// 里留下「尝试通过现有工具初始化或获取初始化入口」的失败记录）。
//
// 语义刻意收窄：**只建格不下发、不动模式不动运行行**——建格本身不产生探索
// 动作（假设下发仍是 edge_dispatch 的事，带溯因门禁）；模式切换是 edge_activate
// 的事；运行行由 edge_run/edge_activate 开。重复调用幂等（已存在格点不覆盖）。
func (s *Server) toolEdgeInitCells() actool.CoreTool {
	return wrTool("edge_init_cells",
		"初始化/扩充偏锋格点坐标系（幂等，已存在的格点不覆盖）：格点是判据记账的单位，坐标系建好后 edge_dispatch 逐格下发假设、判据进度随格点终态推进。只建格不下发——命名随方法论（如 auth:uca-1、neg:3），也可只建本批要下发的格点（edge_dispatch 对不存在的格点也会自动建格）。",
		objSchema(map[string]any{
			"task_id":        map[string]any{"type": "integer", "description": "任务 id（必填）"},
			"cells":          map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "格点 id 清单（必填，如 [\"auth:uca-1\",\"auth:uca-2\"]）"},
			"methodology_id": strParam("方法论 id（可选；不传用任务当前生效的方法论）"),
		}, "task_id", "cells"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID        int64    `json:"task_id"`
				Cells         []string `json:"cells"`
				MethodologyID string   `json:"methodology_id"`
			}
			_ = json.Unmarshal(in, &a)
			anchor, aerr := s.edgeToolAnchor(ctx, a.TaskID)
			if aerr != nil {
				return actool.Errorf(aerr.Error()), nil
			}
			a.TaskID = anchor
			if _, ok := s.m.Task(strconv.FormatInt(a.TaskID, 10)); !ok {
				return actool.Errorf("task 不存在: " + strconv.FormatInt(a.TaskID, 10)), nil
			}
			// 方法论解析：显式 > 任务存量 > 轮换表首位（与 edge_activate 同款）。
			methID := a.MethodologyID
			if methID == "" {
				if _, cur, ok := s.m.pg.TaskEdgeFields(a.TaskID); ok && cur != "" {
					methID = cur
				}
			}
			if methID != "" {
				if m, ok := edge.Get(methID); !ok || !m.Enabled {
					return actool.Errorf(fmt.Sprintf("方法论 %q 未注册或未启用", methID)), nil
				}
			} else if enabled := edge.ListEnabled(); len(enabled) > 0 {
				methID = enabled[0].ID
			}
			if v := s.observeEdgeHostTool(a.TaskID, "edge_init_cells", in); v.Block {
				return actool.Text("【LoopGuard 熔断】" + v.Message), nil
			}
			before, _ := s.m.pg.ListEdgeCells(a.TaskID)
			existed := map[string]bool{}
			for _, e := range before {
				existed[e.CellID] = true
			}
			created := 0
			for _, c := range a.Cells {
				cellID := strings.TrimSpace(c)
				if cellID == "" {
					continue
				}
				if err := s.m.pg.UpsertEdgeCell(a.TaskID, cellID, methID, map[string]any{}); err != nil {
					return actool.Errorf(err.Error()), nil
				}
				if !existed[cellID] {
					created++
					resetEdgeLoopGuardOnProgress(a.TaskID, fmt.Sprintf("edge-cell:%d:%s", a.TaskID, cellID))
				}
			}
			s.appendEdgeAudit("edge-run", "edge_init_cells",
				fmt.Sprintf("task=%d methodology=%s 新建 %d 格", a.TaskID, methID, created),
				map[string]any{"task_id": a.TaskID, "methodology_id": methID, "cells": a.Cells})
			after, _ := s.m.pg.ListEdgeCells(a.TaskID)
			return actool.Text(fmt.Sprintf("格点坐标系已更新：本次新建 %d 个、任务共 %d 个格点（方法论=%s）。下一步用 edge_dispatch 逐格下发假设。", created, len(after), methID)), nil
		})
}

// ---------- 执行体（edge_exec）工具 ----------

// toolEdgeDispatch 下发一条偏锋假设到指定格点（先过溯因门禁）。
func (s *Server) toolEdgeDispatch() actool.CoreTool {
	return wrTool("edge_dispatch",
		"下发一条偏锋假设：先过溯因门禁（确定性判定，零 LLM）——observation_basis 为空、引用已证伪事实、prediction 与 falsifier 不可判定，都算退化；连续 3 条退化会触发假设退化熔断（运行被终止，转人工确认）。通过后假设落成探索图意图（带可证伪预测，created_by=edge），格点尝试数 +1。同格点同时只允许一条假设在飞（复投等验证落定）；2 次尝试落定仍未确证后，第 3 次下发时强制封格（disproven）退出候选集。",
		objSchema(map[string]any{
			"task_id":             map[string]any{"type": "integer", "description": "任务 id（必填）"},
			"cell_id":             strParam("格点 id（必填；不存在时自动建格——建全坐标系仍推荐先用 edge_init_cells）"),
			"summary":             strParam("假设一句话：探索什么+为什么（必填）"),
			"observation_basis":   strParam("观察依据：来自哪些已有事实/输出（必填；空=自提自证，直接判退化）"),
			"predicted_vulnclass": strParam("预测的漏洞类别（必填，可证伪）"),
			"prediction":          strParam("可证伪预测：期待观察到什么（必填）"),
			"falsifier":           strParam("证伪条件：看到什么算这条假设被反驳（必填）"),
			"asset_ids":           map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "目标资产 id"},
			"priority":            map[string]any{"type": "integer", "description": "优先级 0-10，默认 6（偏锋假设默认略高于常规）"},
		}, "task_id", "cell_id", "summary", "observation_basis", "predicted_vulnclass", "prediction", "falsifier"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID             int64   `json:"task_id"`
				CellID             string  `json:"cell_id"`
				Summary            string  `json:"summary"`
				ObservationBasis   string  `json:"observation_basis"`
				PredictedVulnclass string  `json:"predicted_vulnclass"`
				Prediction         string  `json:"prediction"`
				Falsifier          string  `json:"falsifier"`
				AssetIDs           []int64 `json:"asset_ids"`
				Priority           int     `json:"priority"`
			}
			_ = json.Unmarshal(in, &a)
			anchor, aerr := s.edgeToolAnchor(ctx, a.TaskID)
			if aerr != nil {
				return actool.Errorf(aerr.Error()), nil
			}
			a.TaskID = anchor
			t, ok := s.m.Task(strconv.FormatInt(a.TaskID, 10))
			if !ok {
				return actool.Errorf("task 不存在"), nil
			}
			store := t.Store
			if store == nil {
				return actool.Errorf("任务没有探索图"), nil
			}
			// ① 溯因门禁（确定性，零 LLM）。
			refuted, _ := s.m.pg.RefutedFactSummaries(50)
			if edge.JudgeAbduction(a.ObservationBasis, a.Prediction, a.Falsifier, refuted) == edge.AbductionDegenerate {
				edgeBreakerMu.Lock()
				sweepDegenerateTrackersLocked(time.Now())
				entry, ok := degenerateTrackers[a.TaskID]
				if !ok || entry.tracker == nil {
					entry = degenerateTrackerEntry{tracker: &edge.DegenerateTracker{}}
				}
				n := entry.tracker.Record(edge.AbductionDegenerate)
				entry.at = time.Now()
				degenerateTrackers[a.TaskID] = entry
				tripped := entry.tracker.Tripped()
				edgeBreakerMu.Unlock()
				if tripped {
					// 熔断①：终止运行，转人工确认分支。
					if run, _ := s.m.pg.OpenEdgeRun(a.TaskID); run != nil {
						_ = s.m.pg.ConcludeEdgeRun(run.ID, db.StopReasonDegenerate, map[string]any{
							"reason": "连续 3 条假设未通过溯因门禁（basis 空/撞证伪池/不可判定）",
						})
					}
					s.appendEdgeAudit("edge-circuit-breaker", "edge_dispatch",
						fmt.Sprintf("task=%d 熔断 degenerate_hypothesis", a.TaskID),
						map[string]any{"task_id": a.TaskID, "breaker": "degenerate_hypothesis"})
					return actool.Text("【假设退化熔断】连续 3 条假设未通过溯因门禁，本运行已终止（stop_reason=degenerate_hypothesis）。请人工评估方法论适配度后决定是否换方法论重启。"), nil
				}
				return actool.Errorf(fmt.Sprintf("假设未通过溯因门禁（第 %d/%d 条退化）：observation_basis 不能为空、prediction/falsifier 必须可判定、不得撞证伪池。补齐依据后重发。", n, edge.DegenerateThreshold)), nil
			}
			edgeBreakerMu.Lock()
			if entry, ok := degenerateTrackers[a.TaskID]; ok && entry.tracker != nil {
				entry.tracker.Record(edge.AbductionOK)
				entry.at = time.Now()
				degenerateTrackers[a.TaskID] = entry
			}
			edgeBreakerMu.Unlock()
			// ①.5 arch/2.4：宿主侧两层 LoopGuard（与 chat lane / 主 Loop 同构）。
			// 放在溯因门禁之后、去重/在飞门之前：重复提交同签名下发光是流程空转，
			// 即使被去重跳过也应计入守卫，3 次即 halt 并持久化进 scheduler_state。
			if v := s.observeEdgeHostTool(a.TaskID, "edge_dispatch", in); v.Block {
				return actool.Text("【LoopGuard 熔断】" + v.Message), nil
			}
			// ② 去重（与 planner 同源闸门）。回执如实：不改判格点——重复下发只是
			// 跳过（0.15.54 修正：此前回执宣称「本格点改判 disproven」却根本没改，
			// 撒谎回执会误导控制轮当格点已关）。
			if id, dup, err := store.FindOpenIntentBySummary(a.Summary); err == nil && dup {
				return actool.Text(fmt.Sprintf("已有同摘要 open 意图 #%d，跳过重复下发（该方向已在跑，格点保持原状）。", id)), nil
			}
			// ②.5 在飞门（0.15.54）：同格点同时只允许一条假设在飞——复投必须等
			// 上一条验证落定。此前没有这道门：控制器对着还在飞的格点连投，尝试数
			// 被瞬间烧到封顶、格点全被判 disproven（实测 task 6 一轮 20 格全灭）。
			if inflightID, has, ierr := store.HasActiveEdgeCellIntent(a.CellID); ierr == nil && has {
				return actool.Text(fmt.Sprintf("格点 %s 有在飞假设（intent #%d）未落定，跳过下发——等它验证出终态后再复投。", a.CellID, inflightID)), nil
			}
			// ③ 意图载荷与锚点范围预检：锚点判定走独立连接池，必须在 Begin 之前
			// 完成（不能在持有写事务时再取连接，避免连接池自锁）。拒绝发生在
			// 格点记账之前 ⇒ attempts 不被白烧。
			payload := map[string]any{
				"summary":             a.Summary,
				"predicted_vulnclass": strings.TrimSpace(a.PredictedVulnclass),
				"predicted_actions":   []string{a.Prediction},
				"kind":                db.IntentKindVerify,
				"edge_cell":           a.CellID,
				"edge_falsifier":      a.Falsifier,
				"proposed_by":         "edge",
			}
			anchors := a.AssetIDs
			if anchors == nil {
				anchors = []int64{}
			}
			if aerr := store.CheckAnchorsInScope(a.TaskID, anchors); aerr != nil {
				return actool.Errorf(aerr.Error()), nil
			}
			// ④ 同事务编排：格点记账（行锁/状态守卫）→ 在飞复检 → 封顶/意图落图。
			// 任一步失败 Rollback：attempts 与 state 都回退，不再出现「先写后建、
			// 意图创建失败白烧一次 attempts」的半截态。
			attempts := 0
			autoCreated := false
			var intentID int64
			for pass := 0; pass < 2 && intentID <= 0; pass++ {
				tx, berr := s.m.pg.Begin()
				if berr != nil {
					return actool.Errorf(fmt.Sprintf("开启下发事务失败: %v", berr)), nil
				}
				att, cellState, derr := s.m.pg.RecordEdgeDispatchTx(tx, a.TaskID, a.CellID)
				if errors.Is(derr, db.ErrEdgeCellNotFound) {
					_ = tx.Rollback()
					if autoCreated {
						return actool.Errorf(fmt.Sprintf("格点 %q 自动建格后仍不存在", a.CellID)), nil
					}
					// 0.15.52 建格缺口：格点不存在时自动建格（坐标系随下发逐步建立）。
					// 此前这里直接报「先用 edge_activate 的 cells 参数初始化坐标系」——
					// 但 edge_activate 只绑 mainagent，edge_exec 的工具箱里没有任何建格
					// 入口，坐标系永远建不起来（实测 3 条运行全部 criterion_stalled 收场）。
					_, methID, _ := s.m.pg.TaskEdgeFields(a.TaskID)
					if uerr := s.m.pg.UpsertEdgeCell(a.TaskID, a.CellID, methID, map[string]any{}); uerr != nil {
						return actool.Errorf(fmt.Sprintf("格点 %q 不存在且自动建格失败: %v", a.CellID, uerr)), nil
					}
					autoCreated = true
					continue
				}
				if derr != nil {
					_ = tx.Rollback()
					if errors.Is(derr, db.ErrEdgeCellNotDispatchable) {
						return actool.Text(fmt.Sprintf("格点 %q 已终态（%s），不再下发。换下一个格点或换方法论。", a.CellID, cellState)), nil
					}
					return actool.Errorf(derr.Error()), nil
				}
				attempts = att
				// 在飞复检（锁住格点行后再查一次 exploration_nodes）：早门是
				// check-then-act；这里在行锁下重查 + 失败自动回滚，防并发两次都过门。
				if inflightID, has, ierr := store.HasActiveEdgeCellIntentTx(tx, a.CellID); ierr != nil {
					_ = tx.Rollback()
					return actool.Errorf(fmt.Sprintf("格点 %s 在飞复检失败: %v", a.CellID, ierr)), nil
				} else if has {
					_ = tx.Rollback()
					return actool.Text(fmt.Sprintf("格点 %s 有在飞假设（intent #%d）未落定，跳过下发——等它验证出终态后再复投。", a.CellID, inflightID)), nil
				}
				if attempts > db.EdgeCellMaxAttempts {
					if ferr := s.m.pg.FoldEdgeCellTx(tx, a.TaskID, a.CellID, db.EdgeCellDisproven); ferr != nil {
						_ = tx.Rollback()
						return actool.Errorf(fmt.Sprintf("格点 %q 封格失败: %v", a.CellID, ferr)), nil
					}
					if cerr := tx.Commit(); cerr != nil {
						return actool.Errorf(fmt.Sprintf("格点 %q 封格提交失败: %v", a.CellID, cerr)), nil
					}
					return actool.Text(fmt.Sprintf("格点 %q 已封（尝试 %d/%d 次未确证 → disproven）。换下一个格点或换方法论。", a.CellID, attempts, db.EdgeCellMaxAttempts)), nil
				}
				// 意图落图：带可证伪预测 + created_by=edge（锚点范围已预检）。
				id, ierr := store.AddIntentInScopeWithCreatorTx(tx, a.TaskID, payload, a.Priority, anchors, "member", "edge")
				if ierr != nil {
					_ = tx.Rollback()
					return actool.Errorf(ierr.Error()), nil
				}
				if cerr := tx.Commit(); cerr != nil {
					return actool.Errorf(fmt.Sprintf("下发事务提交失败: %v", cerr)), nil
				}
				intentID = id
			}
			if intentID <= 0 {
				return actool.Errorf(fmt.Sprintf("格点 %q 下发未落库", a.CellID)), nil
			}
			// 新假设意图落图 = 实质进展 ⇒ 按去重键清零宿主守卫（纯备注/重复跳过不清零）。
			resetEdgeLoopGuardOnProgress(a.TaskID, fmt.Sprintf("edge-intent:%d", intentID))
			// 0.15.53：预测落 intent_predictions（提交后 best-effort；F1 登记面
			// 此前只接了 add_intent 路径——偏锋假设不登记 ⇒ 兑现判定/矛盾对照拿
			// 不到预测全靠瞎猜）。
			if _, perr := s.m.pg.InsertIntentPrediction(intentID, a.PredictedVulnclass, []string{a.Prediction}, nil); perr != nil {
				log.Printf("[edge] task %d 意图 #%d 预测登记失败（忽略）: %v", a.TaskID, intentID, perr)
			}
			note := ""
			if autoCreated {
				note = "（格点不存在已自动建格）"
			}
			return actool.Text(fmt.Sprintf("假设已下发为 intent #%d（格点 %s，尝试 %d/%d）%s。worker 领走后判据进度随其终态更新。", intentID, a.CellID, attempts, db.EdgeCellMaxAttempts, note)), nil
		})
}

// toolEdgeConclude 判据收尾（四门收尾的第四门）。
func (s *Server) toolEdgeConclude() actool.CoreTool {
	return wrTool("edge_conclude",
		"偏锋收尾判定：四门 = 底座三门（无在飞意图/有产出/流程允许）+ 方法论判据成立（全部格点到达终态）。四门全过才真正收尾（stop_reason=doctrine_complete）；判据未成立时返回未终态格点清单——那是正常路径（等熔断或人工判断），不是错误。兜底熔断（退化/停滞/封顶）触发后的收尾也走本工具，stop_reason 用对应熔断值。",
		objSchema(map[string]any{
			"task_id":     map[string]any{"type": "integer", "description": "任务 id（必填）"},
			"summary":     strParam("收尾总结（必填）"),
			"stop_reason": strParam("强制指定终止原因（可选；兜底熔断路径用，如 degenerate_hypothesis/criterion_stalled）"),
		}, "task_id", "summary"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID     int64  `json:"task_id"`
				Summary    string `json:"summary"`
				StopReason string `json:"stop_reason"`
			}
			_ = json.Unmarshal(in, &a)
			anchor, aerr := s.edgeToolAnchor(ctx, a.TaskID)
			if aerr != nil {
				return actool.Errorf(aerr.Error()), nil
			}
			a.TaskID = anchor
			// stop_reason 只接受服务端熔断常量，不接受模型自由指定的终止原因。
			if a.StopReason != "" {
				switch a.StopReason {
				case db.StopReasonDoctrine, db.StopReasonDegenerate, db.StopReasonStalled,
					db.StopReasonCellExhausted, db.StopReasonOperatorGuard, db.StopReasonCancelled, db.StopReasonFailed:
				default:
					return actool.Errorf(fmt.Sprintf("stop_reason=%q 不在确定性熔断原因白名单内", a.StopReason)), nil
				}
			}
			run, err := s.m.pg.OpenEdgeRun(a.TaskID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if run == nil {
				return actool.Text("任务没有未收尾的偏锋运行（已收过或从未开启）。"), nil
			}
			// 兜底熔断路径：调度器/上游已判定，直接落账并走任务收尾。
			if a.StopReason != "" {
				if err := s.m.pg.ConcludeEdgeRun(run.ID, a.StopReason,
					s.edgeEvidenceStopDetail(a.TaskID, map[string]any{"summary": a.Summary})); err != nil {
					return actool.Errorf(err.Error()), nil
				}
				if ok, msg := s.engine.ConcludeTask(strconv.FormatInt(a.TaskID, 10), a.Summary); !ok {
					return actool.Text(fmt.Sprintf("stop_reason=%s 已落账；任务收尾被底座三门拦下（%s）——用 ask 通道请人工确认。", a.StopReason, msg)), nil
				}
				s.appendEdgeAudit("edge-circuit-breaker", "edge_conclude",
					fmt.Sprintf("task=%d stop=%s", a.TaskID, a.StopReason),
					map[string]any{"task_id": a.TaskID, "stop_reason": a.StopReason})
				return actool.Text(fmt.Sprintf("运行 #%d 已按 %s 收尾。", run.ID, a.StopReason)), nil
			}
			// 主路径：判据机械判定——全部格点到达终态且至少一个格点。
			cells, _ := s.m.pg.ListEdgeCells(a.TaskID)
			undone := []string{}
			for _, c := range cells {
				if c.State != db.EdgeCellConfirmed && c.State != db.EdgeCellDisproven && c.State != db.EdgeCellFolded {
					undone = append(undone, fmt.Sprintf("%s(%s,尝试%d)", c.CellID, c.State, c.Attempts))
				}
			}
			if len(cells) == 0 || len(undone) > 0 {
				return actool.Text(fmt.Sprintf("第四门未过：判据未成立（%d/%d 格点终态；未终态：%s）。继续下发假设或换方法论；确要提前收尾请人工确认（stop_reason 会如实记 operator_guard）。",
					len(cells)-len(undone), len(cells), strings.Join(undone, "、"))), nil
			}
			// 0.15.55 与调度器 doctrine 守卫同口径：全终态但假设验证还在飞 ⇒ 判据
			// 没有落定，不收（封顶 falsity 会把格点批量打成终态，此时收运行等于把
			// 还没验证完的假设判了死刑）。
			if tt, ok := s.m.Task(strconv.FormatInt(a.TaskID, 10)); ok && tt.Store != nil {
				if inflight, ierr := tt.Store.HasActiveEdgeIntent(); ierr == nil && inflight {
					return actool.Text("第四门未过：格点虽已全终态，但仍有假设在验证（在飞意图未落定）——等验证回写落定后判据才算成立。"), nil
				}
			}
			if err := s.m.pg.ConcludeEdgeRun(run.ID, db.StopReasonDoctrine,
				s.edgeEvidenceStopDetail(a.TaskID, map[string]any{"summary": a.Summary})); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if ok, msg := s.engine.ConcludeTask(strconv.FormatInt(a.TaskID, 10), a.Summary); !ok {
				return actool.Text(fmt.Sprintf("判据成立（stop_reason=doctrine_complete 已落账）；任务收尾被底座三门拦下（%s）——可发起人工 ask 确认。", msg)), nil
			}
			s.appendEdgeAudit("edge-run", "edge_conclude",
				fmt.Sprintf("task=%d doctrine_complete", a.TaskID),
				map[string]any{"task_id": a.TaskID, "stop_reason": db.StopReasonDoctrine})
			return actool.Text(fmt.Sprintf("运行 #%d 判据成立，任务已收尾（doctrine_complete）。", run.ID)), nil
		})
}

// toolEdgeSwitch 换方法论 / 封格（熔断动作）。
func (s *Server) toolEdgeSwitch() actool.CoreTool {
	return wrTool("edge_switch",
		"换方法论或封格：methodology_id 换当前任务生效的方法论（判据切换，格点集合不变）；fold_cells 强制封格指定格点（熔断动作，state=folded）。切换动作留痕进运行轨迹。",
		objSchema(map[string]any{
			"task_id":        map[string]any{"type": "integer", "description": "任务 id（必填）"},
			"methodology_id": strParam("新方法论 id（可选）"),
			"fold_cells":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "要强制封格的格点 id 清单（可选）"},
			"reason":         strParam("切换/封格理由"),
		}, "task_id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID        int64    `json:"task_id"`
				MethodologyID string   `json:"methodology_id"`
				FoldCells     []string `json:"fold_cells"`
				Reason        string   `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			anchor, aerr := s.edgeToolAnchor(ctx, a.TaskID)
			if aerr != nil {
				return actool.Errorf(aerr.Error()), nil
			}
			a.TaskID = anchor
			if a.MethodologyID != "" {
				if m, ok := edge.Get(a.MethodologyID); !ok || !m.Enabled {
					return actool.Errorf(fmt.Sprintf("方法论 %q 未注册或未启用", a.MethodologyID)), nil
				}
				if err := s.m.pg.SetTaskEdgeMode(a.TaskID, true, a.MethodologyID); err != nil {
					return actool.Errorf(err.Error()), nil
				}
			}
			folded := 0
			for _, c := range a.FoldCells {
				if err := s.m.pg.FoldEdgeCell(a.TaskID, c, db.EdgeCellFolded); err == nil {
					folded++
				}
			}
			if run, _ := s.m.pg.OpenEdgeRun(a.TaskID); run != nil {
				_ = s.m.pg.AppendEdgeCriterionTrace(run.ID, map[string]any{
					"ts": time.Now().Unix(), "event": "switch",
					"methodology": a.MethodologyID, "folded": a.FoldCells, "reason": a.Reason,
				})
			}
			s.appendEdgeAudit("edge-run", "edge_switch",
				fmt.Sprintf("task=%d methodology=%s folded=%d", a.TaskID, a.MethodologyID, folded),
				map[string]any{"task_id": a.TaskID, "methodology_id": a.MethodologyID, "fold_cells": a.FoldCells})
			return actool.Text(fmt.Sprintf("切换完成（方法论=%s，封格 %d 个）。", a.MethodologyID, folded)), nil
		})
}

// appendEdgeAudit 是偏锋侧动作的审计链双写（与 appendBizAudit 同款纪律）。
func (s *Server) appendEdgeAudit(source, action, reason string, body map[string]any) {
	b, _ := json.Marshal(body)
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "edge",
		ToolName: "edge",
		Action:   action,
		Reason:   reason,
		Payload:  b,
		Source:   source,
	}); err != nil {
		log.Printf("[edge] 审计链写入失败（忽略）: %v", err)
	}
}
