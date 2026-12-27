package server

// 意图仲裁工具面（0.14.1 批次二）：arbiter agent 的唯一写工具。
//
// 纪律：arbiter_resolve 只做「提议的宿主落笔」——真正的状态写在本文件的宿主
// 函数（db.ResolveConflict / FreezeConflict），agent 没有任何直接改库路径；
// 每次落笔写审计哈希链（source=intent-arbitration）。绑定只给 arbiter
//（roledispatch 钉死），别的 agent 拿不到。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/agent"
)

// arbiterTools 返回仲裁工具全集。
func (s *Server) arbiterTools() []actool.CoreTool {
	return []actool.CoreTool{s.toolArbiterResolve()}
}

// seedArbiterTools 播种仲裁工具（首插生效，DO NOTHING 保留用户编辑；refresh
// 旗标惯例 + 收尾 InvalidateAssembly 翻代 G1 缓存）。
func (s *Server) seedArbiterTools() {
	const refreshFlag = "arbiter_tools_seed_v1"
	bindings, _ := json.Marshal([]string{"arbiter"})
	for _, t := range s.arbiterTools() {
		schema, _ := json.Marshal(t.InputSchema())
		_ = s.m.PG().SeedTool(t.Name(), t.Description(), schema, bindings)
	}
	if v, _, _ := s.m.pg.GetSetting(refreshFlag); v != "true" {
		_ = s.m.pg.SetSetting(refreshFlag, "true")
	}
	agent.InvalidateAssembly()
}

// toolArbiterResolve 是仲裁结论的宿主落笔入口：verdict 枚举 + 理由必填；
// defer_both 连续达阈值即冻结冲突（等人兜底）。
func (s *Server) toolArbiterResolve() actool.CoreTool {
	return wrTool("arbiter_resolve",
		"意图冲突的仲裁落笔入口（宿主侧执行，写审计链）。verdict 三选一：proceed_a（先做 a 方）/ proceed_b / defer_both（证据同级宁 defer 勿瞎裁——连续 defer 会触发熔断冻结，等人兜底）。理由必填且写进审计链。",
		objSchema(map[string]any{
			"conflict_id": map[string]any{"type": "integer", "description": "冲突 id（派发消息里给出）"},
			"verdict":     strParam("proceed_a | proceed_b | defer_both"),
			"reason":      strParam("判定理由（必填，写进审计链； proceed 时写明依赖的证据）"),
		}, "conflict_id", "verdict", "reason"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				ConflictID int64  `json:"conflict_id"`
				Verdict    string `json:"verdict"`
				Reason     string `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			if a.ConflictID <= 0 {
				return actool.Errorf("conflict_id 必填"), nil
			}
			if err := s.resolveIntentConflict(a.ConflictID, a.Verdict, a.Reason); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("冲突 #%d 仲裁落笔完成（verdict=%s，已写审计链）。", a.ConflictID, a.Verdict)), nil
		})
}

// conflictArbitrationOverview 是调度唤醒的输入：全部 open 冲突（带任务信息）。
type conflictArbitrationOverview struct {
	ConflictID    int64
	ExplorationID int64
	TaskID        int64
	RuleID        string
	ANodeID       int64
	BNodeID       int64
}

// listOpenConflictsForArbitration 读全部 open 冲突（调度器每 tick 的候选流）。
func (s *Server) listOpenConflictsForArbitration() ([]conflictArbitrationOverview, error) {
	pg := s.m.pg
	rows, err := pg.Query(`
SELECT c.id, c.exploration_id, COALESCE(t.id,0), c.detect_rule, c.a_node_id, c.b_node_id
FROM intent_conflicts c
LEFT JOIN tasks t ON t.exploration_id = c.exploration_id AND t.deleted_at IS NULL
WHERE c.state = 'open'
ORDER BY c.id`)
	if err != nil {
		log.Printf("[arbitration] 读 open 冲突失败: %v", err)
		return nil, err
	}
	defer rows.Close()
	var out []conflictArbitrationOverview
	for rows.Next() {
		var o conflictArbitrationOverview
		if err := rows.Scan(&o.ConflictID, &o.ExplorationID, &o.TaskID, &o.RuleID, &o.ANodeID, &o.BNodeID); err != nil {
			log.Printf("[arbitration] 解析 open 冲突行失败: %v", err)
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		log.Printf("[arbitration] 迭代 open 冲突失败: %v", err)
		return nil, err
	}
	return out, nil
}

// conflictRescanKey 是周期重扫的全局水位键（60s 一轮——planner/edge/bizmodeler
// 三条派生入路统一由重扫覆盖，写入点挂点只做即时性加速）。
const conflictRescanKey = "conflict_rescan"

// fireConflictArbitration 每 tick 由 step() 调：
// ① 周期重扫（60s 水位）：全部持有 open 意图的探索重跑冲突检测——新增意图
//
//	进对，三条派生入路统一覆盖；
//
// ② open 冲突按水位（60s/冲突）唤醒 arbiter 做一轮调研判定（serial+by_task
//
//	队列兜并发）。任务缺失的冲突行跳过（留人工收，不自动判）。
func (sc *Scheduler) fireConflictArbitration() {
	now := sc.now().Unix()
	needRescan := true
	if lastRaw, err := sc.pg.GetSchedState(conflictRescanKey); err == nil && lastRaw != "" {
		if last, err := strconv.ParseInt(lastRaw, 10, 64); err == nil && now-last < int64(edgeWakeMinInterval().Seconds()) {
			needRescan = false // 水位期内不重扫，唤醒检查照跑（见下）
		}
	}
	if needRescan {
		// C9-P2：先读成功 → 再写水位（同 scheduler.go sweepTokenBudgets 等）——
		// 两处列表任一失败即记日志直接返回，不推进 60s 重扫水位，下轮立即重试。
		exps, err := sc.pg.ListExplorationsWithOpenIntents()
		if err != nil {
			log.Printf("[arbitration] 持有 open 意图的探索列表读取失败（水位不推进，下轮重试）: %v", err)
			return
		}
		taskIDs, err := sc.pg.ListTasksWithLinkedAssets()
		if err != nil {
			log.Printf("[arbitration] 链接资产的任务列表读取失败（水位不推进，下轮重试）: %v", err)
			return
		}
		_ = sc.pg.SetSchedState(conflictRescanKey, strconv.FormatInt(now, 10))
		for _, e := range exps {
			sc.s.scanAndRecordConflicts(e.TaskID, e.ExplorationID)
		}
		// 缺口对账覆盖全部链接了资产的活动任务（无 open 意图的任务恰是缺口主体）。
		for _, tid := range taskIDs {
			if _, err := sc.pg.ComputeCoverageGaps(tid); err != nil {
				log.Printf("[arbitration] 缺口对账失败 task=%d: %v", tid, err)
			}
		}
	}
	overviews, err := sc.s.listOpenConflictsForArbitration()
	if err != nil {
		// 候选流不完整时放弃本 tick 唤醒，避免基于部分冲突漏判/误推进水位。
		log.Printf("[arbitration] open 冲突候选流读取失败: %v", err)
		return
	}
	if len(overviews) == 0 {
		return
	}
	for _, o := range overviews {
		if o.TaskID <= 0 {
			continue // 任务已删：冲突行留人工收
		}
		key := conflictWakeKey(o.ConflictID)
		if lastRaw, err := sc.pg.GetSchedState(key); err == nil && lastRaw != "" {
			if last, err := strconv.ParseInt(lastRaw, 10, 64); err == nil && now-last < int64(edgeWakeMinInterval().Seconds()) {
				continue
			}
		}
		_ = sc.pg.SetSchedState(key, strconv.FormatInt(now, 10))
		schedCounters.wakeFired.Add(1)
		sc.s.StartTriggeredRun("arbiter", "意图仲裁",
			fmt.Sprintf("【意图仲裁】冲突 #%d（任务 #%d，规则=%s，意图对 a=%d / b=%d）。请先调研双方证据（任务图/发现/业务图/资产），再 arbiter_resolve 落笔：证据更强或前置更少的一方 proceed；证据同级且差距小就 defer_both（宁 defer 勿瞎裁）。理由必填。",
				o.ConflictID, o.TaskID, o.RuleID, o.ANodeID, o.BNodeID),
			o.TaskID, true, "", "")
	}
}

// conflictWakeKey 是冲突唤醒的 scheduler_state 水位键。
func conflictWakeKey(conflictID int64) string {
	return fmt.Sprintf("conflict_wake:%d", conflictID)
}
