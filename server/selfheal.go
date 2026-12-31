package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

// 自愈运行时：恢复策略 + 检查点续跑（D-09-W3，0.15.141）。
//
// 两个半边：
//  1. selfHealOnSettlement（结算侧）：可重试类失败按策略表处置——可重试的
//     requeue 回 frontier（重新认领），超 plan_nodes.max_retries 停止并审计；
//  2. injectSelfHealResume（认领侧）：re-claim 后把检查点里的「已完成步骤」
//     注入本轮 worker 输入（intent payload 内存态追加 selfheal_resume 字段——
//     worker 把整个 payload 原文渲染进 prompt，agent 结构零改动）。
//
// 纪律（卡面）：
//   - 消费 D-04-W1 的 WorkerFailure（Kind→Next），不造第二套分类；
//   - 重试预算唯一来源 = plan_nodes.max_retries / retries_used（SetNodeStatus
//     countsAsRetry 通道，D-02 已具备；咽喉点 syncPlanNodeOnTransition 恒传
//     false，计数由本文件显式权威写承担——RATE_LIMITED 不计，卡面明示）；
//   - 恢复不绕过 ActionGate/SoD：requeue 后的意图走 claimNext 全链（D-03
//     Gate/SoD/出网/Tier），注入只是提示上下文，不是执行指令；
//   - 恢复幂等：注入块是（检查点快照 × plan payload）的纯函数——同一检查点
//     重复恢复产出一致（卡面④）；注入不落库（每次 runIntent 现算）；
//   - 与租约回收时序正交：回收改 state（running→open，无结算），恢复发生在
//     结算/再认领后——无共享路径。
//   - 检查点粒度（停止条件核对结论）：SnapshotJSON 含节点 id+状态，描述经
//     LoadPlan 的 payload 解析——「已完成步骤」可表达，不触发停止。

// selfHealAction 是恢复策略表的处置动作（消费 agent.WorkerFailure.Next 的语义，
// 按卡面表逐类落实现）。
type selfHealAction string

const (
	healRetryCheckpoint  selfHealAction = "retry_checkpoint"  // TIMEOUT：requeue + 检查点注入，计 retries
	healRetryOtherModel  selfHealAction = "retry_other_model" // RATE_LIMITED（不计 retries）/ MODEL_ERROR 软失败（降档重试）
	healFail             selfHealAction = "fail"              // TOOL_ERROR / SCOPE_DENIED / 硬模型失败：维持终态
	healVerifyQueueAnnot selfHealAction = "verify_queue"      // EVIDENCE_WEAK：标注（E-05 落地前进验证面）
	healEscalate         selfHealAction = "escalate"          // UNKNOWN：升级人工日志
)

// selfHealPolicy 把失败分类映射成（动作, 是否计重试预算）。逐类依据（卡面①）：
//   - RATE_LIMITED → 换模型重试，不计 retries（换模型不是失败重试——与 D-02
//     countsAsRetry=false 通道同口径）；
//   - TIMEOUT → 检查点续跑，计 retries（预算墙的重试是真实重试）；
//   - MODEL_ERROR 软失败 → 降档换模型重试，计 retries；硬失败 → fail；
//   - TOOL_ERROR / SCOPE_DENIED → 直接失败（确定性失败，重试无意义/撞授权边界）；
//   - EVIDENCE_WEAK → 验证队列标注（E-05 未落地前=fail+标注）；
//   - UNKNOWN → 升级人工（D-12 未落地前=人工日志）。
func selfHealPolicy(f agent.WorkerFailure) (selfHealAction, bool) {
	switch f.Kind {
	case agent.ErrRateLimited:
		return healRetryOtherModel, false
	case agent.ErrTimeout:
		return healRetryCheckpoint, true
	case agent.ErrModelError:
		if f.Retryable {
			return healRetryOtherModel, true
		}
		return healFail, false
	case agent.ErrToolError, agent.ErrScopeDenied:
		return healFail, false
	case agent.ErrEvidenceWeak:
		return healVerifyQueueAnnot, false
	default: // agent.ErrUnknown 及未来新增类别：升级人工（保守）
		return healEscalate, false
	}
}

// selfHealOnSettlement 是 runIntent 结算分流处的恢复入口（终态写成功后调）。
// 只对 blocked/exhausted 两个可恢复终态动作；stopped/open/paused/done 不动。
// best-effort：任何失败只记日志，不影响结算本身。
func (e *Engine) selfHealOnSettlement(t *Task, intent *db.Node, state string, reason harness.TerminalReason, runErr error) {
	if e == nil || t == nil || t.Store == nil || intent == nil {
		return
	}
	if state != "blocked" && state != "exhausted" {
		return // done=成功；stopped=已停止；其余状态不参与恢复
	}
	fail := agent.ClassifyWorkerFailure(reason, runErr, false)
	action, countsAsRetry := selfHealPolicy(fail)
	switch action {
	case healFail:
		return // 已终态，不恢复
	case healEscalate:
		// 升级人工（D-12 异常中心未落地 ⇒ 仍是人工日志；但「绝不静默」要求可审计，
		// 原先只有 log.Printf、没有审计事件 ⇒ 升级事件在审计链上查不到）。这里补上
		// 审计落库，动作与既有 evidence_weak / retry_exhausted 同款，不改任何判定。
		log.Printf("[selfheal] task %s 意图 #%d 失败升级人工（%s，终态 %s）——需人工判定是否重派", t.ID, intent.ID, fail.Kind, state)
		e.auditSelfHeal(t, intent.ID, "escalate", fmt.Sprintf("%s（终态 %s）", fail.Kind, state))
		return
	case healVerifyQueueAnnot:
		// EVIDENCE_WEAK：证据不足 → 终态维持 + 本意图产出的 finding 送验证队列。
		// 注释原先写「E-05 验证面未落地前，标注+终态维持」——E-05 早已落地
		// （db/finding_validation_queue.go + EnqueueFindingValidationIfVerifiable），
		// 而 agent/worker_errors.go 对 ErrEvidenceWeak 的语义就是「进验证队列」，
		// 于是这条分支一直停在「只标注」：审计记了、队列里没有，验证 worker 永远
		// 看不到这些证据不足的 finding。这里把闭环接上。
		log.Printf("[selfheal] task %s 意图 #%d 证据不足（EVIDENCE_WEAK），终态 %s 维持、待验证面接手", t.ID, intent.ID, state)
		e.auditSelfHeal(t, intent.ID, "evidence_weak", string(fail.Kind))
		e.selfHealEnqueueWeakFindings(t, intent.ID)
		return
	case healRetryCheckpoint, healRetryOtherModel:
		// 可重试：显式计账 → 预算判定 → requeue。
	default:
		return
	}

	ps := t.Store.DB().Plan(t.Store.ID())
	if countsAsRetry {
		// 显式权威写 failed + 计数（咽喉点已写过同状态但恒不计——卡面：
		// RATE_LIMITED 不计、其余可重试类计）。双写 version+2 无害。
		if err := ps.SetNodeStatus(intent.ID, db.PlanNodeFailed, -1, true); err != nil {
			log.Printf("[selfheal] task %s 意图 #%d 重试计账失败（继续按当前计数判定）: %v", t.ID, intent.ID, err)
		}
	}
	used, maxN, err := planRetryBudget(ps, intent.ID)
	if err != nil {
		log.Printf("[selfheal] task %s 意图 #%d 重试预算读取失败（跳过恢复）: %v", t.ID, intent.ID, err)
		return
	}
	// 卡面③：重试超 plan_nodes.max_retries → 意图 stopped 不再认领 + 审计。
	// max_retries = 允许的重试次数：第 N 次失败把 retries_used 推到 N，本次失败
	// 后仍允许 requeue 当 N ≤ max_retries（那次 requeue 就是第 N 次重试本身）。
	if used > maxN {
		if err := transitionIntentState(t.Store, intent.ID, state, "stopped"); err != nil {
			log.Printf("[selfheal] task %s 意图 #%d 停止失败（可能已被并发处置）: %v", t.ID, intent.ID, err)
			return
		}
		log.Printf("[selfheal] task %s 意图 #%d 重试预算耗尽（%d/%d），stopped 不再认领", t.ID, intent.ID, used, maxN)
		e.auditSelfHeal(t, intent.ID, "retry_exhausted", fmt.Sprintf("%s（%d/%d）", fail.Kind, used, maxN))
		return
	}
	// D 组 2C：DB 原生幂等步骤账（旁挂台账，不改主执行引擎与安全判定）。
	// workflow_id = taskID + intentID；step_key = requeue 原因 + 轮次 + 结算纪元
	//（exploration_nodes.content_version，每次状态 CAS 严格 +1）；
	// payload_hash = 意图内容的 SHA-256（确定性）。
	// 幂等口径是「同一次结算重复回调」而非「该意图一生只 requeue 一次」：
	// RATE_LIMITED 不计 retries_used，若只用 reason+round，二次真实 429 会命中
	// 上一轮的 completed 行被打死为 blocked；加入单调递增的结算纪元后，
	// 同一结算重复触发仍命中同 key 去重，新一轮真实失败必得新 key 可继续 requeue。
	// 台账只用独立短事务认领，绝不把 CAS 裹进台账事务制造半态。
	epoch, epochErr := t.Store.IntentContentVersion(intent.ID)
	wfID, stepKey, payloadHash := selfHealRunStepIdentity(t, intent, string(fail.Kind), used, epoch)
	claimed := false
	if epochErr != nil {
		log.Printf("[selfheal] task %s 意图 #%d 读取结算纪元失败（跳过幂等台账，保持原 requeue 行为）: %v", t.ID, intent.ID, epochErr)
	} else if ok, existing, claimErr := e.selfHealClaimRequeueStep(t, wfID, stepKey, payloadHash); claimErr != nil {
		if errors.Is(claimErr, db.ErrRunStepPayloadConflict) {
			log.Printf("[selfheal] task %s 意图 #%d requeue 幂等冲突（同 key 不同 payload，跳过）: %v", t.ID, intent.ID, claimErr)
			return
		}
		log.Printf("[selfheal] task %s 意图 #%d 幂等台账不可用（保持原 requeue 行为）: %v", t.ID, intent.ID, claimErr)
	} else if !ok {
		log.Printf("[selfheal] task %s 意图 #%d requeue 幂等跳过（step=%s，已有结果 %s）", t.ID, intent.ID, stepKey, string(existing))
		return
	} else {
		claimed = true
	}

	// requeue：终态 → open（半开/重试通道）。下一轮认领经 claimNext 全链
	//（D-03 Gate/SoD/出网）+ 熔断闸（D-09-W1）+ 检查点注入（认领侧）。
	if err := transitionIntentState(t.Store, intent.ID, state, "open"); err != nil {
		if claimed {
			// 补偿释放旁挂台账认领，避免「未入队却占位」；释放失败必须可观测，
			// 残留 status='claimed' 会让下一轮 ClaimRunStepTx 返回 claimed=false。
			if relErr := e.selfHealReleaseRequeueStep(t, wfID, stepKey); relErr != nil {
				log.Printf("[selfheal] task %s 意图 #%d requeue 失败后补偿释放台账亦失败（可能残留 claimed 阻塞后续 requeue）: %v", t.ID, intent.ID, relErr)
			}
		}
		log.Printf("[selfheal] task %s 意图 #%d requeue 失败（可能已被租约回收/并发接管）: %v", t.ID, intent.ID, err)
		return
	}
	if claimed {
		result, _ := json.Marshal(map[string]any{
			"task_id": t.ID, "intent_id": intent.ID, "state": "open",
			"reason": string(fail.Kind), "round": used,
		})
		e.selfHealCompleteRequeueStep(t, wfID, stepKey, result)
	}
	log.Printf("[selfheal] task %s 意图 #%d %s 失败（%s）→ requeue 重试（预算 %d/%d）", t.ID, intent.ID, state, fail.Kind, used, maxN)
	// frontier 变化：广播唤醒姊妹 worker（D-06 通道）。
	t.NotifyWorkers()
}

// selfHealRunStepIdentity 确定性计算自愈 requeue 的幂等身份三元组。
// epoch = exploration_nodes.content_version（结算纪元，每次状态 CAS 严格 +1），
// 保证同一次结算的重复回调命中同 key，而新一轮真实失败必得新 key；
// payload_hash 只取意图内容（intent.Payload）的 SHA-256，不掺时间戳/随机数，
// 保证同内容重放命中同 hash；内容漂移则触发 ErrRunStepPayloadConflict。
func selfHealRunStepIdentity(t *Task, intent *db.Node, reason string, round int, epoch int64) (workflowID, stepKey, payloadHash string) {
	workflowID = fmt.Sprintf("selfheal:%s:%d", t.ID, intent.ID)
	stepKey = fmt.Sprintf("requeue:%s:%d:%d", reason, round, epoch)
	sum := sha256.Sum256(intent.Payload)
	return workflowID, stepKey, hex.EncodeToString(sum[:])
}

func (e *Engine) selfHealRunStepsDB(t *Task) *db.DB {
	if t != nil && t.Store != nil {
		if pg := t.Store.DB(); pg != nil {
			return pg
		}
	}
	if e != nil && e.m != nil {
		return e.m.pg
	}
	return nil
}

// selfHealClaimRequeueStep 用独立短事务认领旁挂台账，不改变 requeue 的事务边界。
func (e *Engine) selfHealClaimRequeueStep(t *Task, wfID, stepKey, payloadHash string) (bool, json.RawMessage, error) {
	pg := e.selfHealRunStepsDB(t)
	if pg == nil {
		return false, nil, errors.New("run steps 数据库未装配")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	claimed, existing, err := db.ClaimRunStepTx(ctx, tx, wfID, stepKey, payloadHash)
	if err != nil {
		_ = tx.Rollback()
		return false, nil, err
	}
	if err := tx.Commit(); err != nil {
		return false, nil, err
	}
	return claimed, existing, nil
}

func (e *Engine) selfHealCompleteRequeueStep(t *Task, wfID, stepKey string, result json.RawMessage) {
	pg := e.selfHealRunStepsDB(t)
	if pg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("[selfheal] task %s 幂等台账完成事务开启失败: %v", t.ID, err)
		return
	}
	if err := db.CompleteRunStepTx(ctx, tx, wfID, stepKey, result); err != nil {
		_ = tx.Rollback()
		log.Printf("[selfheal] task %s 幂等台账落结果失败: %v", t.ID, err)
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[selfheal] task %s 幂等台账提交失败: %v", t.ID, err)
	}
}

// selfHealReleaseRequeueStep 在 requeue 失败后补偿释放旁挂台账的 claimed 认领。
// 每处失败都记 [selfheal] 明确日志并返回 error 给调用点（绝不静默吞错）：
// 残留 status='claimed' 的 run_steps 会让下一轮 ClaimRunStepTx 返回 claimed=false
// 并跳过 requeue；不放宽任何 requeue 判定，仅提升失败可观测性。
func (e *Engine) selfHealReleaseRequeueStep(t *Task, wfID, stepKey string) error {
	pg := e.selfHealRunStepsDB(t)
	if pg == nil {
		err := errors.New("run steps 数据库未装配")
		log.Printf("[selfheal] task %s 幂等台账释放失败（step=%s）: %v", t.ID, stepKey, err)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := pg.BeginTx(ctx, nil)
	if err != nil {
		log.Printf("[selfheal] task %s 幂等台账释放事务开启失败（step=%s）: %v", t.ID, stepKey, err)
		return fmt.Errorf("幂等台账释放事务开启失败: %w", err)
	}
	released, err := db.ReleaseRunStepTx(ctx, tx, wfID, stepKey)
	if err != nil {
		_ = tx.Rollback()
		log.Printf("[selfheal] task %s 幂等台账释放失败（step=%s）: %v", t.ID, stepKey, err)
		return fmt.Errorf("幂等台账释放失败: %w", err)
	}
	if !released {
		log.Printf("[selfheal] task %s 幂等台账释放未命中 claimed 行（step=%s，可能已被并发处置）", t.ID, stepKey)
	}
	if err := tx.Commit(); err != nil {
		log.Printf("[selfheal] task %s 幂等台账释放提交失败（step=%s）: %v", t.ID, stepKey, err)
		return fmt.Errorf("幂等台账释放提交失败: %w", err)
	}
	return nil
}

// planRetryBudget 读意图的（retries_used, max_retries）。镜像行缺失（旧意图/
// 非 planner 派生）返回 (0, 0)——无预算记录 = 不恢复（保守：不无限重试）。
func planRetryBudget(ps *db.PlanStore, intentID int64) (used, maxN int, err error) {
	nodes, _, _, err := ps.LoadPlan()
	if err != nil {
		return 0, 0, err
	}
	for _, n := range nodes {
		if n.NodeID == intentID {
			maxN = n.MaxRetries
			if maxN <= 0 {
				maxN = 2 // schema 默认；显式配置 0 视为默认（0 会永不重试——保守口径）
			}
			return n.RetriesUsed, maxN, nil
		}
	}
	return 0, 0, nil
}

// selfHealEnqueueWeakFindings 把某意图产出的 finding 送进验证队列（E-05）。
//
// 关联口径：findings.node_id → exploration_nodes(id)，即产出该 finding 的意图。
// 入队走 EnqueueFindingValidationIfVerifiable——finding 不存在 / 不在待验证状态 /
// 验证 worker 关闭时它都是 no-op，因此这里**不**自行判定该不该验，只把「证据不足」
// 这个信号交给验证面的既有门控，绝不绕过它直接写队列行。
//
// best-effort：任何失败只记日志，不影响结算本身（与本文件既有纪律一致）。
func (e *Engine) selfHealEnqueueWeakFindings(t *Task, intentID int64) {
	pg := e.selfHealRunStepsDB(t)
	if pg == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := pg.QueryContext(ctx, "SELECT id FROM findings WHERE node_id=$1 ORDER BY id", intentID)
	if err != nil {
		log.Printf("[selfheal] task %s 意图 #%d 读取关联 finding 失败（跳过入验证队列）: %v", t.ID, intentID, err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			log.Printf("[selfheal] task %s 意图 #%d 扫描关联 finding 失败（跳过入验证队列）: %v", t.ID, intentID, err)
			return
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		log.Printf("[selfheal] task %s 意图 #%d 遍历关联 finding 失败（跳过入验证队列）: %v", t.ID, intentID, err)
		return
	}
	rows.Close()
	if len(ids) == 0 {
		return
	}
	// 逐条入队失败不能只 log：计数并在收尾行里报出来（stall_lint L3 要求错误分支
	// 计数/审计/暂停之一）。仍是 best-effort——不因单条失败中断其余条目。
	enqueued, failed := 0, 0
	for _, id := range ids {
		if err := pg.EnqueueFindingValidationIfVerifiable(ctx, id); err != nil {
			log.Printf("[selfheal] task %s finding #%d 入验证队列失败（忽略）: %v", t.ID, id, err)
			failed++
			continue
		}
		enqueued++
	}
	log.Printf("[selfheal] task %s 意图 #%d 证据不足 → 关联 finding %d 条已交验证面门控（受理 %d 条，失败 %d 条）", t.ID, intentID, len(ids), enqueued, failed)
}

// auditSelfHeal 落一条自愈审计（打开/停止/标注——绝不静默同款纪律）。
func (e *Engine) auditSelfHeal(t *Task, intentID int64, action, detail string) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{"task_id": t.ID, "intent_id": intentID, "detail": detail})
	if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "system", ToolName: "selfheal", Action: action, Reason: detail, Payload: payload,
	}); err != nil {
		log.Printf("[selfheal] task %s 意图 #%d 审计写入失败（action=%s）: %v", t.ID, intentID, action, err)
	}
}

// ---------- 认领侧：检查点续跑注入 ----------

const (
	// selfHealResumeLineMax / selfHealResumeBlockMax 是注入内容的长度边界
	//（安全要求：恢复注入内容过长度截断——防注入超长把 worker prompt 撑爆）。
	selfHealResumeLineMax  = 120
	selfHealResumeBlockMax = 800
)

// injectSelfHealResume 在 runIntent 入口（claim 后、agent run 前）就地把检查点
// 的「已完成步骤」注入 intent payload（内存态追加 selfheal_resume 字段，不落
// 库——worker 把整个 payload 原文渲染进 prompt）。无检查点/无已完成步骤/解析
// 失败均 no-op（prompt 形状不变）。幂等：注入块是（检查点快照 × plan payload）
// 的纯函数，同一检查点重复恢复产出一致（卡面④）。
func (e *Engine) injectSelfHealResume(t *Task, intent *db.Node) {
	if e == nil || t == nil || t.Store == nil || intent == nil || len(intent.Payload) == 0 {
		return
	}
	pg := t.Store.DB()
	if pg == nil {
		return
	}
	ps := pg.Plan(t.Store.ID())
	cp, err := ps.LatestCheckpoint()
	if err != nil || cp == nil {
		return
	}
	var snap struct {
		Nodes []struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(cp.Snapshot, &snap); err != nil {
		return
	}
	completed := map[int64]bool{}
	for _, n := range snap.Nodes {
		if n.Status == db.PlanNodeCompleted {
			completed[n.ID] = true
		}
	}
	delete(completed, intent.ID) // 意图自身（重试主体）不在「已完成」列
	if len(completed) == 0 {
		return
	}
	nodes, _, _, err := ps.LoadPlan()
	if err != nil {
		return
	}
	var lines []string
	for _, n := range nodes {
		if !completed[n.NodeID] {
			continue
		}
		lines = append(lines, fmt.Sprintf("- #%d %s", n.NodeID, truncateRunes(planNodeSummary(n), selfHealResumeLineMax)))
	}
	if len(lines) == 0 {
		return
	}
	block := fmt.Sprintf("已完成步骤勿重做，直接从下一步推进（检查点 round=%d）：\n%s", cp.RoundNo, strings.Join(lines, "\n"))
	block = truncateRunes(block, selfHealResumeBlockMax)

	var p map[string]any
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return
	}
	if _, exists := p["selfheal_resume"]; exists {
		return // 已注入过（同一次 run 的重复调用）——幂等
	}
	p["selfheal_resume"] = block
	b, err := json.Marshal(p)
	if err != nil {
		return
	}
	intent.Payload = json.RawMessage(b)
}

// planNodeSummary 取 plan 节点的可读描述（payload.summary 优先，退 text）。
func planNodeSummary(n *db.PlanNode) string {
	var p struct {
		Summary string `json:"summary"`
		Text    string `json:"text"`
	}
	if len(n.Payload) > 0 && json.Unmarshal(n.Payload, &p) == nil {
		if s := strings.TrimSpace(p.Summary); s != "" {
			return s
		}
		if s := strings.TrimSpace(p.Text); s != "" {
			return s
		}
	}
	return "(无描述)"
}
