package server

// 偏锋轮转唤醒（EDGE E7）——fireEdgeWake。
//
// 为什么存在：edge_exec 是内置 agent，HTTP 面不能给它配 agent_triggers
//（server/triggers.go:58 对内置 400）；它又是每轮 ≤15min 的总控轮，轮间接力
// 不能靠 interval 触发器。fireEdgeWake 每 tick 扫未收尾的 edge_runs：
//   - 判据成立机械收尾（doctrine_complete）每 tick 判——主路径不被水位延迟；
//   - 判据停滞熔断（criterion_stalled）按水位间隔（60s）对账：格点判据状态的
//     规范化哈希连续 N 个对账周期不变 ⇒ ConcludeEdgeRun(criterion_stalled)
//     + 审计，不再唤醒。对账节奏必须与水位对齐——按 5s tick 推进会把正常
//     执行中的长轮（LLM dispatch 间隔分钟级）误判成停滞；
//   - 其余情况按水位间隔（60s）唤醒 edge_exec 跑下一轮总控
//    （StartTriggeredRun → per-agent FIFO serial+by_task 队列，同任务突发合并）。
//
// 水位与熔断状态持久在 scheduler_state（键见 edge_tools.go）——重启恢复语义与
// fired_goals 同款：集合/计数只进不退，重启不清。
//
// 与 fireGoals 的一个刻意差异：这里不查 agents.enabled 开关——edge_exec 的运行
// 由「有没有未收尾的运行行」承载（edge_run 建任务即开行，人工取消走
// stop_reason=cancelled 收行），没有配置开关可以误关一条进行中的探索。

import (
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/edge"
)

// edgeWakeVerdict 是对单个 open edge run 的本轮判定结果（fireEdgeWake 的核心
// 决策抽成纯函数——0.14.0 批次一 A1：停滞熔断曾以死代码形态存活三个版本，
// 根因就是这段逻辑不可测）。
type edgeWakeVerdict int

const (
	// edgeWakeSkip：水位期内跳过（对账与唤醒共用水位 gate）。
	edgeWakeSkip edgeWakeVerdict = iota
	// edgeWakeBreak：判据停滞熔断（stallRounds 达阈值）。
	edgeWakeBreak
	// edgeWakeDoctrine：全部格点终态 ⇒ 机械收尾（主路径，不受水位延迟）。
	edgeWakeDoctrine
	// edgeWakeFire：唤醒 edge_exec 跑下一轮总控。
	edgeWakeFire
)

// decideEdgeWake 是 fireEdgeWake 的决策核心（纯函数，无 IO）：
//
//	hasCells/doctrineReady —— 判据成立检测（每 tick 机械判定，先于水位）；
//	inWatermark            —— 上次唤醒距今不足间隔；
//	controllerBusy         —— edge_exec 有在跑/排队的总控轮（0.15.53）：串行
//	                          队列下排在别的任务长轮后面时哈希当然不动——那是
//	                          排队不是停滞，本 tick 不算对账周期也不叠唤醒；
//	workInFlight           —— 格点假设还在 worker 手里验证（0.15.53）：判据在
//	                          等结果——照常唤醒（可继续对其他格点下发），但
//	                          熔断不成立；
//	stallRounds            —— 停滞计数（上一对账轮推进后的值）；
//	stallAdvances          —— 本对账轮判据哈希与上轮【相同】（推进语义：
//	                          false = 变化归零 / 首见基线，熔断都不成立）。
//
// 优先级：doctrine > 控制轮在飞/水位 skip > 熔断 > fire。熔断要求连续无推进——
// stallAdvances=false 时哪怕计数已到阈值也不熔断（那轮判据动过了）。
func decideEdgeWake(hasCells, doctrineReady, inWatermark, controllerBusy, workInFlight, stallAdvances bool, stallRounds int) edgeWakeVerdict {
	if hasCells && doctrineReady {
		if !workInFlight {
			return edgeWakeDoctrine
		}
		// 全终态但假设验证还在飞（0.15.54）：等回写落定再机械收——封顶风暴
		// 会把格点批量打成终态，此时收运行等于把还没验证完的假设判了死刑
		//（实测 task 6 的 20 格封顶 falsity 收出 doctrine_complete）。
		return edgeWakeSkip
	}
	if controllerBusy || inWatermark {
		return edgeWakeSkip
	}
	if stallAdvances && !workInFlight && stallRounds+1 >= edge.StallThreshold {
		return edgeWakeBreak
	}
	return edgeWakeFire
}

// fireEdgeWake 每 tick 调一次。
func (sc *Scheduler) fireEdgeWake() {
	// 0) reconciliation：把滞留 dispatched 且无在飞意图的格点收敛掉
	//    （首个 scheduler tick 即等价启动 sweep；跨任务全量扫描带节流）。
	sc.reconcileStaleEdgeCells(0)
	runs, err := sc.pg.ListOpenEdgeRuns()
	if err != nil || len(runs) == 0 {
		return
	}
	now := sc.now().Unix()
	for _, run := range runs {
		t, _ := sc.s.m.Task(strconv.FormatInt(run.TaskID, 10))
		if t == nil {
			schedCounters.taskMissingSkip.Add(1)
			continue // 任务已归档/删除：运行行留待人工收（不自动判 stop）
		}
		// 本任务在算判据哈希之前再收敛一次，保证本轮判据看到已收敛格点。
		sc.reconcileStaleEdgeCells(run.TaskID)
		cells, _ := sc.pg.ListEdgeCells(run.TaskID)
		// ① 判据成立检测（决策①：主路径，每 tick 判定不被水位延迟）。
		doctrine := false
		if len(cells) > 0 {
			allTerminal := true
			for _, c := range cells {
				if c.State != db.EdgeCellConfirmed && c.State != db.EdgeCellDisproven && c.State != db.EdgeCellFolded {
					allTerminal = false
					break
				}
			}
			doctrine = allTerminal
		}
		// ② 水位去重：同一任务两次对账/唤醒至少隔 60s（停滞对账的「轮」节奏由
		//    这里承载——每水位推进一次 ≈ 一轮对账，0.13.2 修复的节奏语义）。
		inWatermark := false
		if lastRaw, err := sc.pg.GetSchedState(edgeWakeKey(run.TaskID)); err == nil && lastRaw != "" {
			if last, err := strconv.ParseInt(lastRaw, 10, 64); err == nil && now-last < int64(edgeWakeMinInterval().Seconds()) {
				inWatermark = true
			}
		}
		// 停滞对账输入：本对账轮哈希与上轮是否相同（放行轮才推进计数）。
		st := sc.s.loadEdgeBreaker(run.TaskID)
		// arch/2.4：主 Loop 两层 LoopGuard 的 halt 已持久在 scheduler_state；
		// 重启后仍不再唤醒控制轮，按七类 stop_reason 收尾并保留 loopguard 附加分类。
		if st.LoopGuardHalted {
			reason := db.StopReasonOperatorGuard
			if st.LoopGuardLayer == 2 {
				reason = db.StopReasonStalled
			}
			schedCounters.circuitBreaks.Add(1)
			_ = sc.pg.ConcludeEdgeRun(run.ID, reason, sc.s.edgeEvidenceStopDetail(run.TaskID, map[string]any{
				"reason": st.LoopGuardReason,
				"loopguard": map[string]any{
					"halt": true, "layer": st.LoopGuardLayer, "blocked": st.LoopGuardBlocked,
				},
			}))
			sc.s.appendEdgeAudit("edge-circuit-breaker", "fireEdgeWake",
				fmt.Sprintf("task=%d 持久化 LoopGuard halt，按 %s 收尾", run.TaskID, reason),
				map[string]any{"task_id": run.TaskID, "stop_reason": reason, "loopguard": true})
			continue
		}
		hash := edge.CriterionHash(edgeCellHashes(cells))
		stallAdvances := st.StallLastHash != "" && hash == st.StallLastHash
		// ②.5 控制轮在飞/在排队（0.15.53）：edge_exec 串行单飞——排在别的任务
		// 的长轮后面时哈希不动是排队不是停滞。本 tick 不算对账周期（计数不动）
		// 也不叠唤醒（压不住串行队列，只会多并一条 mergeable 消息）。
		controllerBusy := sc.s.edgeControllerBusy()
		// ②.6 在飞守卫（0.15.53）：格点假设还在 worker 手里验证 ⇒ 判据在等
		// 结果——照常唤醒（控制轮可继续对其他格点下发），但熔断不成立。
		workInFlight := false
		if t.Store != nil {
			workInFlight, _ = t.Store.HasActiveEdgeIntent()
		}
		verdict := decideEdgeWake(len(cells) > 0, doctrine, inWatermark, controllerBusy, workInFlight, stallAdvances, st.StallRounds)
		switch verdict {
		case edgeWakeDoctrine:
			schedCounters.doctrineDone.Add(1)
			_ = sc.pg.ConcludeEdgeRun(run.ID, db.StopReasonDoctrine,
				sc.s.edgeEvidenceStopDetail(run.TaskID, map[string]any{
					"reason": "全部格点到达终态（调度器机械判定）",
				}))
			_, _ = sc.s.engine.ConcludeTask(strconv.FormatInt(run.TaskID, 10), "偏锋判据成立：全部格点到达终态，任务收尾（doctrine_complete）。")
			sc.s.appendEdgeAudit("edge-run", "fireEdgeWake",
				fmt.Sprintf("task=%d doctrine_complete（调度器判定）", run.TaskID),
				map[string]any{"task_id": run.TaskID, "stop_reason": db.StopReasonDoctrine})
			continue
		case edgeWakeSkip:
			if controllerBusy {
				schedCounters.controllerSkips.Add(1)
			} else {
				schedCounters.watermarkSkips.Add(1)
			}
			continue
		case edgeWakeBreak:
			schedCounters.circuitBreaks.Add(1)
			_ = sc.pg.ConcludeEdgeRun(run.ID, db.StopReasonStalled, map[string]any{
				"reason": fmt.Sprintf("判据状态连续 %d 个对账周期无推进（规范化哈希不变，周期=%s）", st.StallRounds+1, edgeWakeMinInterval()),
				"hash":   hash,
			})
			sc.s.saveEdgeBreaker(run.TaskID, &edgeBreakerState{})
			sc.s.appendEdgeAudit("edge-circuit-breaker", "fireEdgeWake",
				fmt.Sprintf("task=%d 熔断 criterion_stalled（%d 轮无推进）", run.TaskID, st.StallRounds+1),
				map[string]any{"task_id": run.TaskID, "stop_reason": db.StopReasonStalled, "rounds": st.StallRounds + 1})
			continue
		}
		// ③ 放行前：任务暂停时不唤醒 LLM 控制轮（LOOP-EDGE-1）。水位不推进
		// ⇒ 恢复后下一 tick 立即续跑；对账、判据成立、熔断等非 LLM 分支已在
		// 上方 switch 内处理，不受影响。
		if t.Paused {
			schedCounters.pausedSkips.Add(1)
			continue
		}
		// ③.5 arch/2.4：唤醒高成本控制轮前过主 Loop 同一 ReserveTaskBudget
		// 账本的原子预扣探测（探测后立即释放，不重复计费）。预算耗尽或读库失败
		// 一律 fail-closed 收尾，不继续烧 token。
		budgetOK, budgetErr := sc.pg.ProbeEdgeTaskBudget(run.TaskID, db.EdgeWakeBudgetProbeTokens, db.QuotaPurposeExecution)
		if budgetErr != nil || !budgetOK {
			schedCounters.circuitBreaks.Add(1)
			_ = sc.pg.ConcludeEdgeRun(run.ID, db.StopReasonOperatorGuard,
				sc.s.edgeEvidenceStopDetail(run.TaskID, map[string]any{
					"reason":          "可用预算不足（与主 Loop 同一 ReserveTaskBudget 账本）",
					"budget_probe_ok": budgetOK,
				}))
			sc.s.appendEdgeAudit("edge-circuit-breaker", "fireEdgeWake",
				fmt.Sprintf("task=%d 预算不足停止唤醒（operator_guard）", run.TaskID),
				map[string]any{"task_id": run.TaskID, "stop_reason": db.StopReasonOperatorGuard, "budget_probe_ok": budgetOK})
			continue
		}
		// ③ 放行：记水位 → 推进停滞对账（推进即落库，0.13.2 修复语义）。
		_ = sc.pg.SetSchedState(edgeWakeKey(run.TaskID), strconv.FormatInt(now, 10))
		st.StallRounds = stallAdvance(st.StallLastHash, hash, st.StallRounds)
		if workInFlight {
			// 在飞窗口不积账：验证落定必有回写（终态钩子写 criterion_state）
			// ⇒ 哈希终会动，此刻计数只会制造「验证还没回来就被熔断」的误杀。
			st.StallRounds = 0
		}
		st.StallLastHash = hash
		sc.s.saveEdgeBreaker(run.TaskID, st)
		// ④ 唤醒 edge_exec 跑一轮总控（mergeable=true：同任务突发合并进一个会话）。
		schedCounters.wakeFired.Add(1)
		_, methodologyID, _ := sc.pg.TaskEdgeFields(run.TaskID)
		sc.s.StartTriggeredRun("edge_exec", "偏锋总控轮",
			fmt.Sprintf("【偏锋总控轮】任务 #%d（方法论=%s）。请走总控循环：edge_coverage 查进度 → 选格点 → edge_dispatch 下发假设 → 对账判据；格点坐标系未建立（cells_total=0）时先用 edge_init_cells 建格再下发；判据成立时 edge_conclude 收尾。", run.TaskID, methodologyID),
			run.TaskID, true, t.Description, t.Goal)
	}
}

// edgeCellHashes 把格点聚成 CriterionHash 的输入形状（复用两处，避免重复）。
//
// 0.15.53 起吃三件：判据状态 + 格点状态 + 尝试数——下发（attempts+1、
// state→dispatched）与终态回写都算推进。此前只吃 criterion_state：dispatch
// 不动哈希、建完格就冻结，criterion_stalled 必然误杀（实测 3 条运行全灭）。
func edgeCellHashes(cells []*db.EdgeCell) map[string]any {
	agg := map[string]any{}
	for _, c := range cells {
		agg[c.CellID] = fmt.Sprintf("%s|%d|%s", c.State, c.Attempts, string(c.CriterionState))
	}
	return agg
}

// stallAdvance 是熔断③的计数推进：哈希不变则 +1（基线首轮返回 0——首次见到
// 的状态是刚产生的，算推进），变化清零。与 internal/edge 的 StallTracker 同一
// 语义；这里单独一份是因为状态持久化在 scheduler_state（跨重启），不走内存结构。
func stallAdvance(lastHash, hash string, rounds int) int {
	if lastHash == "" || hash == "" {
		return 0
	}
	if hash == lastHash {
		return rounds + 1
	}
	return 0
}

// settleEdgeCellOnIntentDone 意图终态回写偏锋格点（0.15.53：判据推进的落点）。
//
// 回写口径（与 settleGapOnIntentDone 同源的预测兑现判定）：
//   - done + 预测兑现（产出 finding 命中 predicted_vulnclass）⇒ confirmed（终态）；
//   - done + 未兑现 ⇒ disproven（终态，负空间结论也是结论）；
//   - exhausted/stopped/blocked/deleted ⇒ 回 open 待复投（尝试封顶由 dispatch 记账把关）。
//
// 0.18.83 起写成幂等条件 UPDATE（db.SettleEdgeCellByIntent）：
//   - 幂等键 = (intent_id, exploration_nodes.attempts, 终态)，写在 criterion_state
//     的 settled_intent_id / settled_attempt / settled_outcome；
//   - 相同 key 再次抵达直接 no-op（CAS 冲突补跑/批量补跑/迟到重放不重复写判据）；
//   - 不再无条件覆盖终态格点（旧 FoldEdgeCell 可把 confirmed 覆成 disproven），
//     也不再看 state='dispatched' 就误重开（旧 ReopenEdgeCell 不看意图 id/attempt）。
//
// best-effort：失败只记日志，不影响意图终态本身。
func (e *Engine) settleEdgeCellOnIntentDone(t *Task, intentID int64, state string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[edge] task %s 意图 #%d 格点回写 panic（忽略）: %v", taskIDForLog(t), intentID, r)
		}
	}()
	if e == nil || e.m == nil || e.m.pg == nil || t == nil || t.Store == nil {
		return
	}
	taskID, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || taskID <= 0 {
		return
	}
	meta, err := t.Store.IntentSettlementMeta(intentID)
	if err != nil || meta == nil {
		return
	}
	cellID := strings.TrimSpace(meta.EdgeCell)
	if cellID == "" {
		return // 非偏锋假设意图
	}
	note := map[string]any{"intent_id": intentID, "outcome": state, "ts": time.Now().Unix()}
	settlement := db.EdgeCellSettlement{
		TaskID:         taskID,
		CellID:         cellID,
		IntentID:       intentID,
		IntentAttempts: meta.Attempts,
		Outcome:        state,
		Criterion:      note,
	}
	if state == "done" {
		// 预测兑现判定与 settleGapOnIntentDone 同源。预测取 intent_predictions；
		// 0.15.53 前下发的偏锋假设没登记过预测——回退读意图载荷的
		// predicted_vulnclass（AddIntentInScope 的载荷里一直有）。
		terminal := db.EdgeCellDisproven
		note["verdict"] = "disproven"
		want := ""
		if pred, perr := e.m.pg.GetIntentPrediction(intentID); perr == nil && pred != nil {
			want = strings.ToLower(strings.TrimSpace(pred.PredictedVulnclass))
		}
		if want == "" {
			if node, nerr := t.Store.GetNode(intentID); nerr == nil && node != nil {
				var payload map[string]any
				_ = json.Unmarshal(node.Payload, &payload)
				if rawPred, _ := payload["predicted_vulnclass"].(string); strings.TrimSpace(rawPred) != "" {
					want = strings.ToLower(strings.TrimSpace(rawPred))
				}
			}
		}
		if want != "" {
			if findings, ferr := e.m.pg.YieldedFindingVulnclasses(t.ExpID, intentID); ferr == nil {
				for _, f := range findings {
					if strings.ToLower(strings.TrimSpace(f.Vulnclass)) == want {
						terminal = db.EdgeCellConfirmed
						note["verdict"] = "confirmed"
						break
					}
				}
			}
		}
		settlement.Verdict = terminal
	}
	changed, err := e.m.pg.SettleEdgeCellByIntent(settlement)
	if err != nil {
		log.Printf("[edge] task %s 格点 %s 判据回写失败（忽略）: %v", t.ID, cellID, err)
		return
	}
	// 新格点终态（实质状态变更）⇒ 按去重键清零宿主侧 LoopGuard；幂等命中不重复清零。
	if changed && (state == "done" || state == "blocked" || state == "exhausted" || state == "stopped") {
		resetEdgeLoopGuardOnProgress(taskID, fmt.Sprintf("edge-cell-final:%d:%s:%s", taskID, cellID, settlement.Verdict))
	}
}

// reconciliation 扫描参数：全量 sweep 跨 task 查 state='dispatched' 没有专用
// 索引，靠 limit + 节流兜住成本；单任务收敛走 (task_id,state) 索引，逐 open
// run 在算判据哈希之前跑。
const (
	edgeReconcileSweepKey             = "edge_reconcile_sweep"
	edgeReconcileSweepIntervalSeconds = 30
	edgeReconcileSweepLimit           = 100
	edgeReconcileTaskLimit            = 50
)

// reconcileStaleEdgeCells 收敛滞留 dispatched 的格点（重启/崩溃/非 worker
// 终态写点/批量收尾后无人回写格点的兜底）：
//   - 该格点最新意图存在且已是终态 ⇒ 复用幂等的 settleEdgeCellOnIntentDone；
//   - 最新意图不存在（或从未建过）⇒ 条件重开（不递减 attempts、不伪造结论）。
//
// taskID<=0 = 跨任务全量 sweep（带 limit 与 30s 节流；首个 tick 即跑）；
// taskID>0 = 该任务即时收敛（fireEdgeWake 在算 cells/hash 前调用）。
func (sc *Scheduler) reconcileStaleEdgeCells(taskID int64) {
	if sc == nil || sc.pg == nil || sc.s == nil || sc.s.engine == nil {
		return
	}
	var cells []*db.StaleEdgeCell
	if taskID <= 0 {
		now := sc.now().Unix()
		if lastRaw, err := sc.pg.GetSchedState(edgeReconcileSweepKey); err == nil && lastRaw != "" {
			if last, err := strconv.ParseInt(lastRaw, 10, 64); err == nil && now-last < edgeReconcileSweepIntervalSeconds {
				return
			}
		}
		// C9-P2：先读成功 → 再写水位（同 scheduler.go sweepTokenBudgets 等）——
		// 全量扫描失败不推进 30s 节流游标，下轮立即重试。
		var err error
		cells, err = sc.pg.ListStaleDispatchedEdgeCells(edgeReconcileSweepLimit)
		if err != nil {
			log.Printf("[edge] 滞留 dispatched 格点全量扫描失败（水位不推进，下轮重试）: %v", err)
			return
		}
		_ = sc.pg.SetSchedState(edgeReconcileSweepKey, strconv.FormatInt(now, 10))
	} else {
		var err error
		cells, err = sc.pg.ListStaleDispatchedEdgeCellsForTask(taskID, edgeReconcileTaskLimit)
		if err != nil {
			return
		}
	}
	for _, c := range cells {
		if c == nil {
			continue
		}
		if c.LatestIntentID > 0 {
			if !isTerminalIntentState(c.LatestIntentState) {
				continue
			}
			t, ok := sc.s.m.Task(strconv.FormatInt(c.TaskID, 10))
			if !ok || t == nil {
				continue
			}
			sc.s.engine.settleEdgeCellOnIntentDone(t, c.LatestIntentID, c.LatestIntentState)
			continue
		}
		// 没有任何带 edge_cell 的意图：条件重开（此时若并发出现新在飞意图，
		// ReopenStaleEdgeCell 的 NOT EXISTS 条件会放弃改行）。
		if _, err := sc.pg.ReopenStaleEdgeCell(c.TaskID, c.CellID); err != nil {
			log.Printf("[edge] task %d 格点 %s reconciliation 重开失败（忽略）: %v", c.TaskID, c.CellID, err)
		}
	}
}

// edgeControllerBusy 报偏锋控制轮（edge_exec）是否有在跑/排队的触发运行
// （0.15.53：停滞熔断的排队守卫）。触发队列是进程内状态；查不到按不忙处理
// （照旧唤醒——最坏是多一条合并消息，不会误杀运行）。
func (s *Server) edgeControllerBusy() bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.triggerActive["edge_exec"] > 0 {
		return true
	}
	return len(s.triggerQ["edge_exec"]) > 0
}
