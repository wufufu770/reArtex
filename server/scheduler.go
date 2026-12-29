package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/db"
)

// recoverBackgroundPanic 捕获常驻/异步 goroutine 的 panic 并记录调用栈，
// 防止单个后台任务的意外 panic 拖垮整个 server 进程（S3NZ-GOROUTINE-RECOVER）。
// 作为 defer 的目标直接调用：recover() 必须在被 defer 的函数体内直接执行。
func recoverBackgroundPanic(label string) {
	if v := recover(); v != nil {
		log.Printf("[%s] 后台 goroutine panic（已恢复，不崩进程）: %v\n%s", label, v, debug.Stack())
	}
}

// runGuardedGoroutine 在独立 goroutine 内跑 fn，panic 被捕获留栈；
// reset 同时覆盖正常返回与 panic 路径（互斥位复位 / WaitGroup.Done 照常执行）。
// defer 顺序：先注册 recover，再注册 reset ⇒ panic 时两层 defer 都会执行。
func runGuardedGoroutine(label string, reset func(), fn func()) {
	go func() {
		defer serverRecover("scheduler")()
		defer recoverBackgroundPanic(label)
		if reset != nil {
			defer reset()
		}
		fn()
	}()
}

// Scheduler drives P3 triggers: on each tick it fires due interval triggers and
// scans for new findings / newly-met goals (any task) to fire event triggers.
// Each fire enqueues a NEW conversation on the agent's per-agent trigger queue
// (StartTriggeredRun): fires for the same agent run one at a time in FIFO order,
// distinct agents still run concurrently. State is persisted (per-trigger last_fire
// + finding watermark + fired-goal set) so a restart resumes without double-firing.
// Triggers only attach to CUSTOM agents.
type Scheduler struct {
	s    *Server
	pg   *db.DB
	tick time.Duration
	// lifecycleCtx 由 Run(ctx) 设置（SCHED-CTX-1），供 step 内在途扫描取消使用；
	// nil 时回退 context.Background()，保持测试直接调 step() 的既有形态不变。
	lifecycle context.Context

	// now 是可注入时钟（0.14.0 批次一 A1）：生产用 time.Now；测试用 fake
	// 控制水位/熔断的推进节奏，不再靠真实等待。
	now func() time.Time

	// curatorRunning 保证同一时刻只有一轮 curator 在跑。
	//
	// 为什么需要：curator 的水位在跑**完之后**才写（崩重启要能立刻再跑一轮）
	// ⇒ 5 秒 tick 期间可能重复判定「该跑」。没有这层互斥，两轮 curator 会并发
	// 跑全库淘汰，而裁决写必须串行（auto-permission-tiers §4.2）。
	curatorRunning atomic.Bool

	// cveMatchRunning 保证同一时刻只有一轮 CVE 反向匹配批次在跑（B-04G；
	// curatorRunning 同款互斥语义）。
	cveMatchRunning atomic.Bool

	// orphanSweepRunning 保证同一时刻只有一轮 approved 孤儿补偿在跑（P2-12）。
	orphanSweepRunning atomic.Bool

	// blobStoreRunning 保证同一时刻只有一轮 BlobStore TTL 物理回收在跑（P0-2）。
	blobStoreRunning atomic.Bool

	// seeded 记录 5 个事件水位键的播种结果（C10-P1-1）：init() 启动时只标记
	// 成功写下水位的键；失败键由 step() 前置门按 tick 重试，成功前绝不进入
	// 对应 fire*（避免把未播种的空水位当 0/{} 回放全史）。
	seedMu sync.Mutex
	seeded map[string]bool
}

const (
	schedKeyLastFinding    = "last_finding_id"    // watermark: max finding node id fired for
	schedKeyFiredGoals     = "fired_goals"        // JSON array of goal node ids already fired
	schedKeyLastTimeout    = "last_timeout_id"    // watermark: max task id fired for task timeout
	schedKeyLastToolCall   = "last_toolcall_id"   // watermark: max activity id fired for tool call
	schedKeyLastTaskCreate = "last_taskcreate_id" // watermark: max task id fired for task create
	schedKeyLastRevSweep   = "last_review_sweep"  // unix sec: last stale needs_review sweep

	// CVE 反向匹配批次水位（B-04G）：sweep 是节流闸（上次尝试，含失败），
	// window 是 published_after 时间窗水位（仅成功推进——失败下轮重试同窗，
	// 绝不丢窗）。首跑种子 window=启动时刻：存量 CVE 不回扫（scheduler 水位
	// 同款纪律，全量回扫属运维动作）。
	schedKeyCVEMatchSweep  = "last_cve_match_sweep"  // unix sec
	schedKeyCVEMatchWindow = "last_cve_match_window" // RFC3339 UTC

	// P2-12：认领后崩溃窗口孤儿补偿的水位与有界参数。
	schedKeyApprovedOrphanSweep = "last_approved_orphan_sweep" // unix sec：节流水位
	approvedOrphanSweepInterval = time.Minute                  // 周期上限
	approvedOrphanGraceWindow   = 10 * time.Minute             // 认领后宽限窗口
	approvedOrphanSweepBatch    = 50                           // 单轮每类扫描上限

	// P0-2：统一 BlobStore TTL 回收的节流水位与周期（与 evidenceStore().RunGC 同频 1h）。
	schedKeyBlobStoreGC = "last_blobstore_gc" // unix sec：上次尝试清扫时间
	blobStoreGCInterval = time.Hour
	blobStoreGCTimeout  = 2 * time.Minute // 单轮有界，超时即放弃、下轮重试
)

// cveMatchSweepInterval 批次节流间隔（15 分钟一轮；steady state 下新 CVE/轮
// 远小于单批 100 上限，批量导入场景按 CVSS 优先吃高价值子集）。
const cveMatchSweepInterval = 15 * time.Minute

func newScheduler(s *Server) *Scheduler {
	return &Scheduler{s: s, pg: s.m.pg, tick: 5 * time.Second, now: time.Now}
}

// Run loops until ctx is done, ticking the scheduler. Started once from server New.
func (sc *Scheduler) Run(ctx context.Context) {
	if sc.pg == nil {
		return
	}
	sc.lifecycle = ctx
	sc.init()
	t := time.NewTicker(sc.tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sc.s.reconcileConcurrency() // 并发上限:有空位就把排队任务补位启动
			sc.step()
		}
	}
}

// ctxOrBackground 返回 Run(ctx) 注入的生命周期 ctx；测试直调 step() 时回退 Background。
func (sc *Scheduler) ctxOrBackground() context.Context {
	if sc.lifecycle != nil {
		return sc.lifecycle
	}
	return context.Background()
}

// schedSeedKeys 是 5 个事件触发器的播种水位键（C10-P1-1）。
var schedSeedKeys = []string{
	schedKeyLastFinding,
	schedKeyFiredGoals,
	schedKeyLastTimeout,
	schedKeyLastToolCall,
	schedKeyLastTaskCreate,
}

// init seeds the watermarks on first run so pre-existing findings/goals don't all
// fire at once — only events created AFTER the scheduler first starts count.
// C9-P1/C10-P1-1：水位读取（非 sql.ErrNoRows 的真实 DB 错误）、历史事件查询或
// 水位写入失败时跳过该键并【不标记已播种】，由 step() 前置门按 tick 重试；
// 播种未成功的键绝不进入对应 fire*，绝不把空水位当 0 / {} 回放全史。
func (sc *Scheduler) init() {
	for _, key := range schedSeedKeys {
		if err := sc.seedKey(key); err != nil {
			log.Printf("[scheduler] 播种 %s 失败（step 内下轮重试，不写水位）: %v", key, err)
			continue
		}
		sc.markSeeded(key)
	}
	// B-09F：Monitor poller 节流水位无条件随每次调度器启动重种——首轮 poll
	// 固定落在启动后 15 分钟（生产：避开启动风暴；测试：Server 生命周期远短
	// 于该间隔，结构性保证测试零真实出网。如实申报：重启会重置首轮延迟）。
	_ = sc.pg.SetSchedState(schedKeyMonitorSweep, strconv.FormatInt(sc.now().Unix(), 10))
}

// seedKey 对单个事件水位键做幂等播种：readState 显式判错；已有水位直接成功；
// 空水位则查历史最大 id / 已达标集合并写入水位，读错、查错、写错一律上抛，
// 由调用方决定是否标记已播种。
func (sc *Scheduler) seedKey(key string) error {
	raw, err := sc.readState(key)
	if err != nil {
		return fmt.Errorf("读取 %s: %w", key, err)
	}
	if raw != "" {
		return nil
	}
	switch key {
	case schedKeyLastFinding:
		evs, err := sc.pg.NewFindingsSince(0)
		if err != nil {
			return fmt.Errorf("查询 finding 历史: %w", err)
		}
		var maxID int64
		for _, e := range evs {
			if e.NodeID > maxID {
				maxID = e.NodeID
			}
		}
		if err := sc.pg.SetSchedState(key, strconv.FormatInt(maxID, 10)); err != nil {
			return fmt.Errorf("写入 %s: %w", key, err)
		}
	case schedKeyFiredGoals:
		evs, err := sc.pg.MetGoals()
		if err != nil {
			return fmt.Errorf("查询 met goals 历史: %w", err)
		}
		set := map[int64]bool{}
		for _, e := range evs {
			set[e.NodeID] = true
		}
		if err := sc.saveFiredGoalSetErr(set); err != nil {
			return fmt.Errorf("写入 %s: %w", key, err)
		}
	case schedKeyLastTimeout:
		evs, err := sc.pg.TimedOutTasksSince(0)
		if err != nil {
			return fmt.Errorf("查询超时任务历史: %w", err)
		}
		var maxID int64
		for _, e := range evs {
			if e.NodeID > maxID {
				maxID = e.NodeID
			}
		}
		if err := sc.pg.SetSchedState(key, strconv.FormatInt(maxID, 10)); err != nil {
			return fmt.Errorf("写入 %s: %w", key, err)
		}
	case schedKeyLastToolCall:
		evs, err := sc.pg.NewToolCallsSince(0)
		if err != nil {
			return fmt.Errorf("查询工具调用历史: %w", err)
		}
		var maxID int64
		for _, e := range evs {
			if e.NodeID > maxID {
				maxID = e.NodeID
			}
		}
		if err := sc.pg.SetSchedState(key, strconv.FormatInt(maxID, 10)); err != nil {
			return fmt.Errorf("写入 %s: %w", key, err)
		}
	case schedKeyLastTaskCreate:
		evs, err := sc.pg.NewTasksSince(0)
		if err != nil {
			return fmt.Errorf("查询任务创建历史: %w", err)
		}
		var maxID int64
		for _, e := range evs {
			if e.NodeID > maxID {
				maxID = e.NodeID
			}
		}
		if err := sc.pg.SetSchedState(key, strconv.FormatInt(maxID, 10)); err != nil {
			return fmt.Errorf("写入 %s: %w", key, err)
		}
	default:
		return fmt.Errorf("未知播种键 %s", key)
	}
	return nil
}

func (sc *Scheduler) isSeeded(key string) bool {
	sc.seedMu.Lock()
	defer sc.seedMu.Unlock()
	return sc.seeded[key]
}

func (sc *Scheduler) markSeeded(key string) {
	sc.seedMu.Lock()
	defer sc.seedMu.Unlock()
	if sc.seeded == nil {
		sc.seeded = map[string]bool{}
	}
	sc.seeded[key] = true
}

// ensureSeeded 是 step() 的播种前置门：仅对尚未播种的键重试 seedKey，成功后
// 标记已播种并在本轮放行；读错/查错/写错均不标记，返回的 map 中该键为 false，
// 调用方必须跳过对应 fire*（不推进水位、不回放历史事件）。
func (sc *Scheduler) ensureSeeded() map[string]bool {
	status := make(map[string]bool, len(schedSeedKeys))
	for _, key := range schedSeedKeys {
		if !sc.isSeeded(key) {
			if err := sc.seedKey(key); err != nil {
				log.Printf("[scheduler] 播种 %s 失败（跳过对应 fire*，下轮重试）: %v", key, err)
			} else {
				sc.markSeeded(key)
			}
		}
		status[key] = sc.isSeeded(key)
	}
	return status
}

func (sc *Scheduler) step() {
	// curator 每小时跑一次（小时级水位）：策略晋级 / 淘汰是**重裁决**（刷 utility
	// 物化视图 + 扫一遍全库），不能挂在 5 秒 tick 的同步路径上 ⇒ 异步跑。
	//
	// 放在 step() 最前面：step() 在「一个 trigger 都没有」时会提前返回，curator
	// 不能被这个提前返回挡掉（否则没配 trigger 时策略永远不晋级）。
	sc.dispatchStrategyCurator()
	sc.sweepApprovedOrphans() // P2-12：认领后崩溃窗口孤儿补偿（1min 节流，10min 宽限）
	sc.sweepStaleReviews()
	sc.sweepExpiredLeases()                                    // D-05（0.15.128）：过期租约回收（30s 节流，见函数内水位）
	sc.sweepBlobStoreGC()                                      // P0-2：BlobStore TTL 物理回收（1h 节流，Protected 保护 traffic 抓包 blob）
	sc.sweepKnowledgeCache()                                   // G-04（0.15.189）：知识缓存过期行清理（30min 节流，复用本调度器）
	sc.sweepTokenBudgets()                                     // G-06（0.15.191）：token 预算超线告警（1h 节流，度量层只告警不拦截）
	sc.sweepTokenAdvisor()                                     // G-08（0.15.193）：优化顾问每周评估（7d 水位，确定性规则零 LLM）
	sc.runHealthProbes()                                       // D-09-W2（0.15.140）：四类健康探针（60s 节流，见 healthcheck.go）
	sc.s.exceptionCenter().SweepTimeouts(sc.ctxOrBackground()) // D-12-W2（0.15.151）：异常超时默认处置 + 近似预算触发（60s 内部水位，见 exception_center.go）
	sc.sweepRSITriggers()                                      // D-15-W1（0.15.164）：RSI 失败聚类触发器（30min 水位，只产提案不自动改文件，见 rsi_trigger.go）
	sc.sweepRSIWatchdogs()                                     // D-15-W3（0.15.167）：RSI 看门狗——3 次运行观察 + 守卫违规 0 容忍自动 revert Tier-1（10min 水位，见 rsi_watchdog.go）
	sc.maybeCVEMatch()
	sc.maybeMonitorPoll() // B-09F：Monitor 增量轮询（节流水位+轮次互斥，形态同 maybeCVEMatch；实现与状态全在 monitor_poller.go）
	// 主动提醒（0.15.222 J-04）：每 tick 的确定性扫描（委派 blocked/逾期、发现
	// 待复核超 SLA、项目闲置），24h 去重 + 既有通知管线投递；无 LLM、无常驻
	// goroutine——实现与状态全在 personal_reminders.go。
	sc.dispatchPersonalReminders()
	// Nuclei 订阅定时同步（0.15.226 K-01）：cron 命中 + 同分钟去重，每 tick 至多
	// 一源（内联无 goroutine 增量）；无启用源/无 schedule 时零开销。实现全在
	// nuclei_sync.go。
	sc.dispatchNucleiSyncs()
	// Amber curator 观察模式（0.15.40，批次 J2）：每小时水位闸内扫隔离区产
	// 拟晋升清单——观察态不落写。
	// SCHED-AMBER-GATE-1：每 5s tick 无条件起 goroutine + 2 次 DB 查询（约
	// 17,280 次/天空转）收敛为廉价前置门控；水位写仍只在 AmberCuratorObserve
	// 内完成，语义/审计不变。
	if sc.s.amberEnabled() && sc.amberCuratorDue() {
		runGuardedGoroutine("scheduler:amber-curator", nil, func() {
			sc.s.AmberCuratorObserve()
		})
	}
	// 偏锋轮转唤醒（EDGE E7）：放在 triggers 提前返回之前——edge_exec 是内置
	// agent，不能配 agent_triggers（HTTP 面对内置 400），它的轮间接力走这里。
	schedCounters.tickTotal.Add(1)
	sc.fireEdgeWake()
	// LOOP-TRIG-1：每 tick 兜底处理任务暂停期间停泊的 agent 触发事件。放在
	// triggers 提前返回之前：没有启用触发器时也要把重启/直改暂停标志留下的
	// 停泊队列收敛掉（恢复 drain / 终态丢弃）。
	sc.s.sweepParkedTriggers()
	// 意图仲裁唤醒（0.14.1 批次二）：open 冲突按水位唤醒 arbiter 调研判定。
	sc.fireConflictArbitration()
	triggers, err := sc.pg.ListEnabledTriggers()
	if err != nil {
		return
	}
	if len(triggers) == 0 {
		return
	}
	// C10-P1-1：播种前置门——仅对 init() 未成功的键按 tick 重试；只有播种
	// 成功的键才放行对应 fire*，未播种键绝不按空水位 0/{} 回放全史。
	seeded := sc.ensureSeeded()
	sc.fireIntervals(triggers)
	if seeded[schedKeyLastFinding] {
		sc.fireFindings(triggers)
	}
	if seeded[schedKeyFiredGoals] {
		sc.fireGoals(triggers)
	}
	if seeded[schedKeyLastTimeout] {
		sc.fireTaskTimeouts(triggers)
	}
	if seeded[schedKeyLastToolCall] {
		sc.fireToolCalls(triggers)
	}
	if seeded[schedKeyLastTaskCreate] {
		sc.fireTaskCreates(triggers)
	}
}

// ── P2-12：认领后崩溃窗口 approved 孤儿补偿 ──────────────────────────────
//
// 缺口：人工批准先 CAS 抢占（task_escalation_proposals.status='approved' /
// kb_drafts.state='approved'），随后才做 spawnTaskCore 落 task_id 或
// CreateStrategy 建策略。CAS 与副作用之间进程崩溃会留下永久 approved 孤儿；
// 审批状态机又禁止重复裁决，人工无法重试。
//
// 纪律：
//   - CAS 写入的 decided_at / reviewed_at 即 claim 时刻；只对超过宽限窗口
//     （10min）且尚无 task_id / 无策略证据的行做补偿，在途请求不受影响；
//   - 优先只对明确未完成的行补偿：先查副作用证据（同描述任务 / 同名策略），
//     命中则跳过补偿并留日志，避免重复执行已成功副作用；
//   - 退回走与原请求补偿同谓词的 CAS，影响行数 0 即放弃（请求侧已收尾）；
//   - 只对真正翻面成功的行写审计留痕；水位仅在两轮扫描都无查询失败时推进，
//     失败下轮重试；单轮每类有界 50 行，不阻塞人工审批路径。

// sweepApprovedOrphans 是有界周期孤儿补偿入口（复用 scheduler tick，1min 节流）。
func (sc *Scheduler) sweepApprovedOrphans() {
	if sc == nil || sc.pg == nil {
		return
	}
	if !sc.orphanSweepRunning.CompareAndSwap(false, true) {
		return
	}
	defer sc.orphanSweepRunning.Store(false)
	lastRaw, err := sc.readState(schedKeyApprovedOrphanSweep)
	if err != nil {
		log.Printf("[approved-orphan] 水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(approvedOrphanSweepInterval/time.Second) {
		return
	}
	// 惰性幂等建表（与请求侧同款 Ensure* 入口）：避免未开通过升级/KB 面的
	// 部署在每轮 tick 上刷 42P01；失败时水位不推进，下轮重试。
	if err := sc.pg.EnsureSelfLoopSchema(); err != nil {
		log.Printf("[approved-orphan] 升级提议 schema 未就绪（下轮重试）: %v", err)
		return
	}
	if err := sc.pg.EnsureKBSchema(); err != nil {
		log.Printf("[approved-orphan] KB schema 未就绪（下轮重试）: %v", err)
		return
	}
	escErr := sc.revertEscalationOrphans()
	kbErr := sc.revertKBDraftOrphans()
	if escErr != nil || kbErr != nil {
		return // 扫描失败不推进水位，下轮重试
	}
	_ = sc.pg.SetSchedState(schedKeyApprovedOrphanSweep, strconv.FormatInt(now, 10))
}

// revertEscalationOrphans 补偿 approved AND task_id IS NULL 的升级提议孤儿。
func (sc *Scheduler) revertEscalationOrphans() error {
	const tag = "[approved-orphan:escalation]"
	cutoff := sc.now().Add(-approvedOrphanGraceWindow)
	rows, err := sc.pg.Query(`
SELECT id, title, payload::text, decided_at
  FROM task_escalation_proposals
 WHERE status='approved' AND task_id IS NULL AND decided_at < $1
 ORDER BY id LIMIT $2`, cutoff, approvedOrphanSweepBatch)
	if err != nil {
		log.Printf("%s 扫描超窗 approved 孤儿失败: %v", tag, err)
		return err
	}
	type candidate struct {
		id        int64
		title     string
		payload   string
		claimedAt time.Time
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		var claimedAt sql.NullTime
		if err := rows.Scan(&c.id, &c.title, &c.payload, &claimedAt); err != nil {
			_ = rows.Close()
			log.Printf("%s 扫描行解析失败: %v", tag, err)
			return err
		}
		if claimedAt.Valid {
			c.claimedAt = claimedAt.Time
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		log.Printf("%s 扫描迭代失败: %v", tag, err)
		return err
	}
	_ = rows.Close()

	for _, c := range cands {
		// 副作用证据：崩溃若发生在 CreateTaskWithOptions 提交之后、落 task_id
		// 之前，库里已有同描述的任务；此时绝不重复建任务，留日志交人工核对。
		desc := escalationEvidenceDescription(c.title, c.payload)
		var hasTask bool
		if err := sc.pg.QueryRow(`
SELECT EXISTS(SELECT 1 FROM tasks
               WHERE description=$1 AND created_at >= $2::timestamptz - interval '1 minute'
                 AND deleted_at IS NULL)`, desc, c.claimedAt).Scan(&hasTask); err != nil {
			log.Printf("%s 提议 #%d 副作用证据查询失败（下轮重试）: %v", tag, c.id, err)
			return err
		}
		if hasTask {
			log.Printf("%s 提议 #%d 已超窗但检出疑似已建任务，跳过补偿（避免重复副作用）", tag, c.id)
			continue
		}
		res, err := sc.pg.Exec(`
UPDATE task_escalation_proposals
   SET status='pending', decided_at=NULL
 WHERE id=$1 AND status='approved' AND task_id IS NULL AND decided_at < $2`, c.id, cutoff)
		if err != nil {
			log.Printf("%s 提议 #%d 退回 pending 失败: %v", tag, c.id, err)
			continue
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			continue // 请求侧已收尾或并发裁决：CAS 输了就不留审计
		}
		auditPayload, _ := json.Marshal(map[string]any{
			"proposal_id":   c.id,
			"grace_minutes": int(approvedOrphanGraceWindow / time.Minute),
			"claimed_at":    c.claimedAt,
			"trigger":       "sweeper",
		})
		if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "system",
			ToolName: "task_escalation",
			Action:   "task_escalation.orphan_reverted",
			Reason:   "认领后崩溃窗口 approved 孤儿补偿回 pending",
			Payload:  auditPayload,
			Source:   "server",
		}); err != nil {
			log.Printf("%s 提议 #%d 补偿审计写失败（不回滚补偿）: %v", tag, c.id, err)
		}
		log.Printf("%s 提议 #%d 已补偿回 pending", tag, c.id)
	}
	return nil
}

// revertKBDraftOrphans 补偿 state='approved' 但无策略证据的草稿孤儿。
func (sc *Scheduler) revertKBDraftOrphans() error {
	const tag = "[approved-orphan:kb-draft]"
	cutoff := sc.now().Add(-approvedOrphanGraceWindow)
	rows, err := sc.pg.Query(`
SELECT id, payload::text, reviewed_at
  FROM kb_drafts
 WHERE state='approved' AND reviewed_at < $1
 ORDER BY id LIMIT $2`, cutoff, approvedOrphanSweepBatch)
	if err != nil {
		log.Printf("%s 扫描超窗 approved 孤儿失败: %v", tag, err)
		return err
	}
	type candidate struct {
		id        int64
		payload   string
		claimedAt time.Time
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		var claimedAt sql.NullTime
		if err := rows.Scan(&c.id, &c.payload, &claimedAt); err != nil {
			_ = rows.Close()
			log.Printf("%s 扫描行解析失败: %v", tag, err)
			return err
		}
		if claimedAt.Valid {
			c.claimedAt = claimedAt.Time
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		log.Printf("%s 扫描迭代失败: %v", tag, err)
		return err
	}
	_ = rows.Close()

	for _, c := range cands {
		// 副作用证据：strategies.name 唯一，若已存在同认领窗口内新建的同名策略，
		// 说明 CreateStrategy 已成功提交，跳过补偿避免重审再撞唯一键。
		name := kbEvidenceStrategyName(c.payload)
		if name != "" {
			var hasStrategy bool
			if err := sc.pg.QueryRow(`
SELECT EXISTS(SELECT 1 FROM strategies
               WHERE name=$1 AND created_at >= $2::timestamptz - interval '1 minute')`,
				name, c.claimedAt).Scan(&hasStrategy); err != nil {
				log.Printf("%s 草稿 #%d 副作用证据查询失败（下轮重试）: %v", tag, c.id, err)
				return err
			}
			if hasStrategy {
				log.Printf("%s 草稿 #%d 已超窗但检出疑似已建策略，跳过补偿（避免重复副作用）", tag, c.id)
				continue
			}
		}
		res, err := sc.pg.Exec(`
UPDATE kb_drafts
   SET state='draft', reviewed_by='', reviewed_at=NULL
 WHERE id=$1 AND state='approved' AND reviewed_at < $2`, c.id, cutoff)
		if err != nil {
			log.Printf("%s 草稿 #%d 退回 draft 失败: %v", tag, c.id, err)
			continue
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			continue
		}
		auditPayload, _ := json.Marshal(map[string]any{
			"draft_id":      c.id,
			"grace_minutes": int(approvedOrphanGraceWindow / time.Minute),
			"claimed_at":    c.claimedAt,
			"trigger":       "sweeper",
		})
		if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "system",
			ToolName: "kb_draft",
			Action:   "kb_draft.orphan_reverted",
			Reason:   "认领后崩溃窗口 approved 孤儿补偿回 draft",
			Payload:  auditPayload,
			Source:   "server",
		}); err != nil {
			log.Printf("%s 草稿 #%d 补偿审计写失败（不回滚补偿）: %v", tag, c.id, err)
		}
		log.Printf("%s 草稿 #%d 已补偿回 draft", tag, c.id)
	}
	return nil
}

// escalationEvidenceDescription 与 escalation_api.go / spawnTaskCore 同口径推导
// 建任务描述，用于检出「已建任务但未落 task_id」的崩溃窗口行。
func escalationEvidenceDescription(title, payloadText string) string {
	var a spawnArgs
	if len(payloadText) > 0 {
		_ = json.Unmarshal([]byte(payloadText), &a)
	}
	desc := strings.TrimSpace(a.Description)
	if desc == "" {
		desc = strings.TrimSpace(title)
	}
	if desc == "" {
		desc = "未命名任务"
	}
	return desc
}

// kbEvidenceStrategyName 与 kb_api.go 同口径从草稿 payload 推导策略名。
func kbEvidenceStrategyName(payloadText string) string {
	var m map[string]any
	if len(payloadText) == 0 || json.Unmarshal([]byte(payloadText), &m) != nil {
		return ""
	}
	name := strings.TrimSpace(kbPayloadString(m, "name"))
	if name == "" {
		name = strings.TrimSpace(kbPayloadString(m, "category"))
	}
	return name
}

// amberCuratorDue 前置水位判断（与 AmberCuratorObserve 内的水位同键同间隔）。
// 读错时返回 true，由函数内水位逻辑再判，不改变 fail 语义。
func (sc *Scheduler) amberCuratorDue() bool {
	raw := sc.mustState(schedKeyAmberCurator)
	if raw == "" {
		return true
	}
	last, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return true
	}
	return time.Since(time.Unix(last, 0)) >= amberCuratorInterval
}

// dispatchStrategyCurator 判定是否该跑 curator，并在**独立 goroutine** 里跑。
//
// 为什么异步：curator 一轮要刷 utility 物化视图 + 扫一遍全库策略。同步挂在
// 5 秒 tick 上会把 tick 拖慢到秒级 ⇒ 触发器派发全部滞后。
//
// 水位判断有两道：这里判一次（省掉绝大多数 tick 的 goroutine 开销），
// runStrategyCurator → RunCuratorIfDue 里再判一次（真正写水位的那道闸）。
func (sc *Scheduler) dispatchStrategyCurator() {
	if sc == nil || sc.pg == nil {
		return
	}
	if !sc.shouldRunCurator() {
		return
	}
	// 互斥：同一时刻只允许一轮 curator 在跑（裁决写必须串行）。
	if !sc.curatorRunning.CompareAndSwap(false, true) {
		return
	}
	runGuardedGoroutine("scheduler:strategy-curator", func() {
		sc.curatorRunning.Store(false)
	}, func() {
		sc.runStrategyCurator()
	})
}

// schedKeyLeaseSweep 是租约回收的调度水位键（30s 节流，形态同 schedKeyCVEMatchSweep）。
const schedKeyLeaseSweep = "lease_sweep_last"

// leaseSweepInterval 是租约回收周期（卡面默认 30s；tick 本身 5s，靠水位节流）。
const leaseSweepInterval = 30 * time.Second

// schedKeyKnowledgeCacheSweep 是知识缓存过期行清理的水位键（G-04：30min 节流，
// 复用调度器既有周期清扫——不新增常驻进程）。
const schedKeyKnowledgeCacheSweep = "knowledge_cache_sweep_last"

// knowledgeCacheSweepInterval 是过期行清理周期（与缓存 TTL 默认值同量级）。
const knowledgeCacheSweepInterval = 30 * time.Minute

// sweepExpiredLeases（D-05，0.15.128）：把租约过期的 running 意图收回 open。
// 每 30s 一次（水位节流）；回收走 transitionIntentState——CAS 是唯一回 open
// 的写路径，失败=已被接管或已结算，跳过；成功后 outcomes 记 LEASE_EXPIRED、
// plan DAG 镜像由咽喉点钩子自动回 pending、唤醒本任务 worker（有意图可再认领）。
// Supervisor 的 lease_expired 事件属 D-01 引擎接线批，本批不含。
func (sc *Scheduler) sweepExpiredLeases() {
	if sc.pg == nil || sc.s == nil || sc.s.m == nil {
		return
	}
	lastRaw, err := sc.readState(schedKeyLeaseSweep)
	if err != nil {
		log.Printf("[lease] 水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(leaseSweepInterval/time.Second) {
		return
	}
	// C-P2-4：先读后写水位（同 sweepTokenBudgets）——读失败不推进游标，
	// 下轮仍能重试，不会静默漏掉一整轮过期租约回收。
	expired, err := sc.pg.ExpiredLeases(100)
	if err != nil {
		log.Printf("[lease] 过期租约扫描失败（水位不推进，下轮重试）: %v", err)
		return
	}
	_ = sc.pg.SetSchedState(schedKeyLeaseSweep, strconv.FormatInt(now, 10))
	for _, lx := range expired {
		store := sc.pg.Exploration(lx.ExplorationID)
		if err := transitionIntentState(store, lx.IntentID, "running", "open"); err != nil {
			continue // CAS 失败：已被接管/已结算，不重复处置
		}
		if err := store.AppendLeaseExpiredOutcome(lx.IntentID); err != nil {
			log.Printf("[lease] 意图 #%d LEASE_EXPIRED 标注失败: %v", lx.IntentID, err)
		}
		// D-01-W2：lease_expired 事件的消费需要 supervisor.go 转移表增加
		// lease_expired 映射（状态机语义变更，独立小卡 D-01-W3）——本批先不消费，
		// 避免发出必然被「未知事件」拒绝的哑事件。
		if t := sc.s.m.ResolveTask(strconv.FormatInt(lx.TaskID, 10)); t != nil {
			t.Notify()
			// D-06（0.15.132）：意图回 open → 广播唤醒空闲 worker 再认领。
			t.NotifyWorkers()
		}
		log.Printf("[lease] task %d 意图 #%d 租约过期，已回 open 可再认领", lx.TaskID, lx.IntentID)
	}
}

// sweepBlobStoreGC 把统一 BlobStore 的 TTL 回收接到调度器周期清扫（P0-2）：
// 与 evidenceStore().RunGC 同频（1h 水位节流），有界（互斥位 + 2min 超时），
// 失败只记日志、不推进水位、不影响主链；Store.Protected 已在启动装配处注入
// traffic SQLite blob_refs 保护回调，回收绝不触碰被抓包引用的物理 blob。
func (sc *Scheduler) sweepBlobStoreGC() {
	if sc == nil || sc.pg == nil || sc.s == nil || sc.s.blobStore == nil {
		return
	}
	if !sc.blobStoreRunning.CompareAndSwap(false, true) {
		return
	}
	defer sc.blobStoreRunning.Store(false)
	lastRaw, err := sc.readState(schedKeyBlobStoreGC)
	if err != nil {
		log.Printf("[blobstore] GC 水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(blobStoreGCInterval/time.Second) {
		return
	}
	ctx, cancel := context.WithTimeout(sc.ctxOrBackground(), blobStoreGCTimeout)
	defer cancel()
	if err := sc.s.blobStore.GC(ctx); err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("[blobstore] TTL GC 失败（水位不推进，下轮重试）: %v", err)
		}
		return
	}
	if err := sc.pg.SetSchedState(schedKeyBlobStoreGC, strconv.FormatInt(now, 10)); err != nil {
		log.Printf("[blobstore] TTL GC 水位写入失败（下轮重试）: %v", err)
	}
}

// sweepKnowledgeCache 每 30 分钟跑一次（G-04）：删 knowledge_cache 里已过期
// 的行（db.PurgeExpiredKnowledgeCache）。缓存表是惰性 DDL——没建过表时静默
// 返回。水位未到点时是一次字符串比较，零开销。
func (sc *Scheduler) sweepKnowledgeCache() {
	if sc.pg == nil {
		return
	}
	lastRaw, err := sc.readState(schedKeyKnowledgeCacheSweep)
	if err != nil {
		log.Printf("[knowledge-cache] 水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(knowledgeCacheSweepInterval/time.Second) {
		return
	}
	// C6-P2-1：先读后写水位（同 sweepExpiredLeases / sweepTokenBudgets）——
	// 清理失败不推进游标，下轮仍能重试，不会静默漏掉一整轮过期缓存行。
	n, err := sc.pg.PurgeExpiredKnowledgeCache()
	if err != nil {
		log.Printf("[knowledge-cache] 过期行清理失败（水位不推进，下轮重试）: %v", err)
		return
	}
	// 任务 3.1：同水位复用清扫 CVE 组件共享缓存与 peaksearch 检索缓存
	// （两种缓存表均为惰性/启动期 DDL，空表或无表时静默成功）。
	if cn, cerr := sc.pg.PurgeExpiredCVEComponentCache(); cerr != nil {
		log.Printf("[knowledge-cache] CVE 组件缓存清理失败（下轮重试）: %v", cerr)
	} else if cn > 0 {
		log.Printf("[knowledge-cache] 清理过期 CVE 组件缓存行 %d 条", cn)
	}
	if pn, perr := sc.pg.PurgeExpiredPeakCache(); perr != nil {
		log.Printf("[knowledge-cache] peaksearch 缓存清理失败（下轮重试）: %v", perr)
	} else if pn > 0 {
		log.Printf("[knowledge-cache] 清理过期 peaksearch 缓存行 %d 条", pn)
	}
	_ = sc.pg.SetSchedState(schedKeyKnowledgeCacheSweep, strconv.FormatInt(now, 10))
	if n > 0 {
		log.Printf("[knowledge-cache] 清理过期缓存行 %d 条", n)
	}
}

// ── G-06（0.15.191）token 预算超线告警 ─────────────────────────────────
// 度量层只告警不拦截（拦截是 H-05 的事）：每小时跑一次归因作业（复用本调度器
// 的水位节流，不新增常驻进程），预算使用率 ≥warn_ratio 记 warn 告警、≥100% 记
// critical 严重告警——两档都落审计链（AppendAuditEvent，operator 在审计页可见）
// + 服务器日志。升级水位（sched 状态键）保证同一预算同档只报一次：warn 已报过
// 不再重复报，warn→critical 升档才再报；回落 ok 清水位。评估范围：
//  1. 所有任务级预算行逐行评估；
//  2. 存在全局默认行时，扫「自上次 sweep 以来有用量」且无任务级行的任务，
//     按全局兜底逐任务评估——只配全局默认的任务也能被覆盖到。
//
// 全局行自身不单独评估（它没有自己的用量；兜底默认值语义见 db/token_budget.go）。
// 水位键按（预算来源 + 任务 + 口径）区分：全局兜底下不同任务档位互不覆盖。
const (
	schedKeyTokenBudgetSweep = "token_budget_sweep_last" // unix sec：节流水位
	tokenBudgetSweepInterval = time.Hour                 // 卡面：每小时一次
)

// budgetAlertStateKey 是单预算的升级水位键（值 = 上次已告警档位）。
func budgetAlertStateKey(source, taskID, period string) string {
	return "budget_alert_" + source + "_" + taskID + "_" + period
}

func (sc *Scheduler) sweepTokenBudgets() {
	if sc.pg == nil {
		return
	}
	lastRaw, err := sc.readState(schedKeyTokenBudgetSweep)
	if err != nil {
		log.Printf("[budget] 节流水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(tokenBudgetSweepInterval/time.Second) {
		return
	}
	// C-P2-7 / C7-P3-2：先读后写水位——读取/评估任一失败即返回，不推进游标，
	// 下轮仍能重试，不吞错（与 personalTokenBudget 的 fail-closed 口径一致）。
	budgets, err := sc.pg.TokenBudgets()
	if err != nil {
		log.Printf("[budget] 预算配置读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	type budgetAlert struct {
		usage *db.TokenBudgetUsage
		key   string
	}
	var alerts []budgetAlert
	hasGlobal := false
	ownRows := map[string]bool{}
	for _, b := range budgets {
		if b.Scope == db.BudgetScopeGlobal {
			hasGlobal = true
			continue // 全局行走下面的兜底评估路径
		}
		ownRows[b.TaskID] = true
		usage, err := sc.pg.EvaluateTokenBudgetRow(b)
		if err != nil {
			log.Printf("[budget] task %s 预算评估失败（水位不推进，下轮重试）: %v", b.TaskID, err)
			return
		}
		alerts = append(alerts, budgetAlert{usage, budgetAlertStateKey("task", b.TaskID, b.Period)})
	}
	// 全局兜底：上次 sweep 以来有用量、且无任务级行的任务。
	var activeTasks []string
	if hasGlobal {
		since := time.Unix(last, 0)
		if last == 0 {
			since = sc.now().Add(-tokenBudgetSweepInterval) // 首跑只看最近一小时，不回扫全史
		}
		rows, err := sc.pg.Query(`
SELECT DISTINCT task_id FROM llm_usage
WHERE COALESCE(task_id,'') <> '' AND ts >= $1`, since)
		if err != nil {
			log.Printf("[budget] 活跃任务扫描失败（水位不推进，下轮重试）: %v", err)
			return
		}
		for rows.Next() {
			var taskID string
			if err := rows.Scan(&taskID); err != nil {
				log.Printf("[budget] 活跃任务扫描行解析失败（水位不推进，下轮重试）: %v", err)
				rows.Close()
				return
			}
			activeTasks = append(activeTasks, taskID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			log.Printf("[budget] 活跃任务扫描迭代失败（水位不推进，下轮重试）: %v", err)
			return
		}
		rows.Close()
	}
	for _, taskID := range activeTasks {
		if ownRows[taskID] {
			continue // 任务有自己的行 → 上面逐行评估已覆盖
		}
		usage, err := sc.pg.EvaluateTokenBudget(taskID) // 全局兜底解析 + 任务用量评估
		if err != nil {
			log.Printf("[budget] task %s 兜底评估失败（水位不推进，下轮重试）: %v", taskID, err)
			return
		}
		if usage == nil {
			continue
		}
		alerts = append(alerts, budgetAlert{usage, budgetAlertStateKey("global_default", taskID, usage.Period)})
	}
	// 所有读取与评估均成功后才推进节流水位；失败上面已直接返回，下轮重试。
	if err := sc.pg.SetSchedState(schedKeyTokenBudgetSweep, strconv.FormatInt(now, 10)); err != nil {
		log.Printf("[budget] 节流水位写入失败（下轮重试）: %v", err)
	}
	for _, a := range alerts {
		sc.recordBudgetAlert(a.usage, a.key)
	}
}

// recordBudgetAlert 按升级水位发告警（同档只报一次，warn→critical 升档再报，
// 回落 ok 清水位）。告警 = 审计链事件 + 日志。
func (sc *Scheduler) recordBudgetAlert(usage *db.TokenBudgetUsage, alertKey string) {
	prev, err := sc.readState(alertKey)
	if err != nil {
		log.Printf("[budget] 告警水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	if usage.Level == db.BudgetLevelOK {
		if prev != "" {
			_ = sc.pg.SetSchedState(alertKey, "") // 回落清水位
		}
		return
	}
	if prev == usage.Level {
		return // 同档只报一次
	}
	target := usage.TaskID
	if target == "" {
		target = "(全局默认)"
	}
	reason := fmt.Sprintf("预算告警[%s] 任务 %s %s 口径 token 用量 %d（%.0f%%）、成本 %.4f CNY（%.0f%%）",
		usage.Level, target, usage.Period, usage.TokensUsed, usage.TokenRatio*100,
		usage.CostUsedCNY, usage.CostRatio*100)
	payload, _ := json.Marshal(usage)
	if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "scheduler", ToolName: "token-budget",
		Action:  "budget." + usage.Level, // budget.warn / budget.critical
		Reason:  reason,
		Payload: payload,
		Source:  "token-budget",
	}); err != nil {
		log.Printf("[budget] 告警落审计链失败（水位不推进，下轮重试）: %v", err)
		return
	}
	// C7-P2-2：仅在审计链落库成功后写告警档位水位；写水位失败宁可下轮重复审计也不丢链。
	if err := sc.pg.SetSchedState(alertKey, usage.Level); err != nil {
		log.Printf("[budget] 告警水位写入失败（下轮可能重复审计）: %v", err)
	}
	log.Printf("[budget] %s", reason)
}

// sweepStaleReviews 每小时跑一次：把挂起超 24h 的 needs_review 项自动结案为
// dismissed（方案 v3 缺陷 D4——对抗复核队列不能无限堆积）。水位未到点时是
// 一次字符串比较，零开销。
func (sc *Scheduler) sweepStaleReviews() {
	if sc.pg == nil {
		return
	}
	lastRaw, err := sc.readState(schedKeyLastRevSweep)
	if err != nil {
		log.Printf("[scheduler] needs_review 节流水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := time.Now().Unix()
	if now-last < int64(time.Hour/time.Second) {
		return
	}
	// C6-P2-1：先读后写水位（同 sweepExpiredLeases / sweepTokenBudgets）——
	// 读取 TTL/过期结案失败不推进游标，下轮仍能重试，不会静默漏掉一整轮结案。
	// TTL 可配（settings.sod_review_ttl_hours，小时；默认 24，下限 1）——运维按
	// 积压承受度调（0.15.5 靶场实测一天积 120 条 pending）。扫描间隔仍为 1h。
	ttlHours := sc.pg.GetInt(settingSodReviewTtlHours, 24)
	if ttlHours < 1 {
		ttlHours = 1
	}
	n, err := sc.pg.DismissStaleAdversarialReviews(time.Duration(ttlHours) * time.Hour)
	if err != nil {
		log.Printf("[scheduler] needs_review 过期结案失败（水位不推进，下轮重试）: %v", err)
		return
	}
	_ = sc.pg.SetSchedState(schedKeyLastRevSweep, strconv.FormatInt(now, 10))
	if n > 0 {
		log.Printf("[scheduler] needs_review 过期闸：自动结案 %d 条挂起超 %dh 的复核项", n, ttlHours)
	}
}

// maybeCVEMatch CVE 反向匹配批次触发（B-04G）：15 分钟节流闸 + 双水位（sweep
// 尝试闸 / window 成功推进）。批次异步跑（sweepStaleReviews 同款：不占 5 秒
// tick 同步路径）；同一时刻只允许一轮（cveMatchRunning 互斥，curatorRunning
// 同款）。CVE_MCP_URL 未配置时批次自身静默降级（B-01E），这里只在水位种子
// 阶段零开销返回。
func (sc *Scheduler) maybeCVEMatch() {
	if sc.pg == nil {
		return
	}
	lastRaw, err := sc.readState(schedKeyCVEMatchSweep)
	if err != nil {
		log.Printf("[cve-batch] 节流闸水位读取失败（水位不推进，下轮重试）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	now := sc.now().Unix()
	if now-last < int64(cveMatchSweepInterval/time.Second) {
		return
	}
	window, err := sc.readState(schedKeyCVEMatchWindow)
	if err != nil {
		log.Printf("[cve-batch] 时间窗水位读取失败（不推进节流闸，下轮重试）: %v", err)
		return
	}
	_ = sc.pg.SetSchedState(schedKeyCVEMatchSweep, strconv.FormatInt(now, 10))
	if window == "" {
		window = sc.now().UTC().Format(time.RFC3339)
		_ = sc.pg.SetSchedState(schedKeyCVEMatchWindow, window)
	}
	if sc.cveMatchRunning.CompareAndSwap(false, true) {
		runGuardedGoroutine("scheduler:cve-match", func() {
			sc.cveMatchRunning.Store(false)
		}, func() {
			w, err := time.Parse(time.RFC3339, window)
			if err != nil {
				log.Printf("[cve-batch] 水位 %q 非法，重置为当前时刻: %v", window, err)
				_ = sc.pg.SetSchedState(schedKeyCVEMatchWindow, time.Now().UTC().Format(time.RFC3339))
				return
			}
			// P1-12：查询前取水位上界 upper，成功后只推进到 upper（而非批次结束后的
			// sc.now()）。否则 (upper, 批次结束] 期间发布、本轮来不及枚举到的 CVE
			// 会被下轮 published_after=T1 永久排除。新窗与上轮略有重叠，由 Emit 台账幂等兜底。
			upper := sc.now()
			stats, err := sc.s.RunCVEMatchBatch(sc.ctxOrBackground(), w)
			if err != nil {
				// 失败不推进 window：下轮重试同一时间窗（绝不丢窗）。
				log.Printf("[cve-batch] 批次失败（window 保持 %s）: %v", window, err)
				return
			}
			if stats.Unavailable {
				// 未配置同样不推进 window：sidecar 恢复后从旧窗继续（台账幂等）。
				log.Printf("[cve-batch] CVE_MCP_URL 未配置，本轮静默跳过（swept=0）")
				return
			}
			_ = sc.pg.SetSchedState(schedKeyCVEMatchWindow, upper.UTC().Format(time.RFC3339))
			if stats.Swept > 0 || stats.Emitted > 0 {
				log.Printf("[cve-batch] swept=%d no_tokens=%d matched_assets=%d emitted=%d deduped=%d throttled=%d skipped=%d",
					stats.Swept, stats.NoTokens, stats.MatchedAssets, stats.Emitted, stats.Deduped, stats.Throttled, stats.Skipped)
			}
		})
	}
}

// taskPausedByUser 报告一条任务型触发事件所属任务是否被用户暂停。
// scheduler 可能被裸构造（sc.s 为 nil，如 finding_traffic_test.go），必须判空；
// interval 触发器 taskID=0（agent 级时钟）恒不暂停。
func (sc *Scheduler) taskPausedByUser(taskID int64) bool {
	if sc == nil || sc.s == nil || taskID <= 0 {
		return false
	}
	return sc.s.taskPausedByUser(taskID)
}

// fireAgentTrigger 是 agent 触发器的统一发火点（LOOP-TRIG-1）：
//   - 任务未暂停 ⇒ 照常 StartTriggeredRun；
//   - 任务已暂停 ⇒ 事件写入持久停泊队列（不发起 LLM 请求、不丢事件），水位由
//     调用方照常推进；
//   - 停泊写失败 ⇒ 返回 error，调用方不推进该批水位 / 不标记 fired，下轮重试
//     （at-least-once；重复发火比丢事件可接受）。
//
// 只服务 agent_triggers 的六个发火点。其它共用 StartTriggeredRun 的唤醒
// （supervision/gapwake/arbiter/SoD/edge）不在本机制作用域内。
func (sc *Scheduler) fireAgentTrigger(p parkedTrigger) error {
	if sc.taskPausedByUser(p.TaskID) {
		return sc.s.parkTrigger(p.TaskID, p)
	}
	sc.s.StartTriggeredRun(p.AgentKey, p.Title, p.Message, p.TaskID, p.Mergeable, p.TaskDesc, p.TaskGoal)
	return nil
}

// fireIntervals fires triggers whose interval has elapsed since last_fire.
// interval 触发器是 agent 级时钟（taskID=0），不属于任何任务 ⇒ 任务暂停不影响
// 它（LOOP-TRIG-1 的明确不覆盖项）。
func (sc *Scheduler) fireIntervals(triggers []*db.AgentTrigger) {
	now := time.Now()
	for _, tr := range triggers {
		if tr.IntervalSec <= 0 {
			continue
		}
		due := tr.LastFire == nil || now.Sub(*tr.LastFire) >= time.Duration(tr.IntervalSec)*time.Second
		if !due {
			continue
		}
		// C-P2-6：last_fire 推进失败却照常 StartTriggeredRun 会让每 5s 的调度
		// 反复判定到期、重复发火（触发风暴）。失败时记日志并跳过本轮，下轮重试。
		if err := sc.pg.TouchTriggerFire(tr.ID); err != nil {
			log.Printf("[trigger] 定时触发 #%d 推进 last_fire 失败（跳过本轮，避免重复触发）: %v", tr.ID, err)
			continue
		}
		ctx := "\n\n【本次为定时触发】" + now.Format(" 2006-01-02 15:04:05 MST")
		sc.s.StartTriggeredRun(tr.AgentKey, fmt.Sprintf("定时触发 · %s", now.Format("15:04")), tr.IntervalMessage+ctx, 0, false, "", "")
	}
}

// fireFindings fires on_finding triggers for findings above the persisted
// watermark (monotonic node id → no double-fire across restarts).
func (sc *Scheduler) fireFindings(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnFinding {
			want = append(want, tr)
		}
	}
	lastRaw, err := sc.readState(schedKeyLastFinding)
	if err != nil {
		log.Printf("[trigger] finding 水位读取失败（跳过本轮，避免回放历史事件）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	events, err := sc.pg.NewFindingsSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark whether or not any on_finding trigger is active: a
	// finding fires only for triggers live at the moment it appears. Otherwise a
	// trigger enabled later would replay the entire historical backlog at once.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := fmt.Sprintf("\n\n【本次由任务发现 finding 触发】\n发现: [%s/%s] %s",
			e.VulnClass, e.Severity, e.Summary)
		for _, tr := range want {
			if err := sc.fireAgentTrigger(parkedTrigger{
				Key:       triggerParkKey("finding", e.NodeID, tr.ID),
				AgentKey:  tr.AgentKey,
				Title:     fmt.Sprintf("finding 触发 · task#%d", e.TaskID),
				Message:   tr.FindingMessage + msgCtx,
				TaskID:    e.TaskID,
				TaskDesc:  e.TaskDesc,
				TaskGoal:  e.TaskGoal,
				Mergeable: true,
			}); err != nil {
				// 停泊写失败：不推进该批水位，下轮重试（at-least-once）。
				log.Printf("[trigger] 任务 %d 暂停，finding 事件停泊失败（水位不推进）: %v", e.TaskID, err)
				return
			}
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastFinding, strconv.FormatInt(maxID, 10))
}

// fireGoals fires on_goal_met triggers for met goals not yet in the fired set.
//
// G3（方案 v10 §15）水位收窄：候选流改走 MetGoalsActive()（活跃任务 + 刚终态 1h 内
// 的任务），不再每 5s 全表 join。终态已久的任务其 met goal 早已进已触发集合、
// 也不可能再新达标（引擎停了就没有 prove_goal），收窄不影响触发语义；重启播种仍用
// 全表 MetGoals()（见 init）。
//
// 集合写入确认（方案 ②）：saveFiredGoalSet 仅在本次确实【新增】了未触发 id 时调用
// （changed 标记），纯命中的 tick 既不重写 JSON 也不发 UPDATE —— 本来就是增量的，
// 此处只注明不改动。
func (sc *Scheduler) fireGoals(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnGoalMet {
			want = append(want, tr)
		}
	}
	events, err := sc.pg.MetGoalsActive()
	if err != nil || len(events) == 0 {
		return
	}
	// Mark goals as consumed whether or not a trigger is active, so enabling an
	// on_goal_met trigger later doesn't replay every already-met goal.
	fired, err := sc.readFiredGoalSet()
	if err != nil {
		log.Printf("[trigger] 已触发目标集合读取失败（跳过本轮，避免回放历史事件）: %v", err)
		return
	}
	changed := false
	for _, e := range events {
		if fired[e.NodeID] {
			continue
		}
		if len(want) == 0 {
			// Mark goals as consumed even with no active trigger (see above).
			fired[e.NodeID] = true
			changed = true
			continue
		}
		msgCtx := fmt.Sprintf("\n\n【本次由任务完成目标触发】\n达成目标: %s", e.Summary)
		parkFailed := false
		for _, tr := range want {
			if err := sc.fireAgentTrigger(parkedTrigger{
				Key:       triggerParkKey("goal", e.NodeID, tr.ID),
				AgentKey:  tr.AgentKey,
				Title:     fmt.Sprintf("目标触发 · task#%d", e.TaskID),
				Message:   tr.GoalMessage + msgCtx,
				TaskID:    e.TaskID,
				TaskDesc:  e.TaskDesc,
				TaskGoal:  e.TaskGoal,
				Mergeable: true,
			}); err != nil {
				// 停泊写失败：不标记 fired，下轮重试（at-least-once）。
				log.Printf("[trigger] 任务 %d 暂停，goal 事件停泊失败（不标记 fired）: %v", e.TaskID, err)
				parkFailed = true
				break
			}
		}
		if parkFailed {
			break
		}
		fired[e.NodeID] = true
		changed = true
	}
	if changed {
		sc.saveFiredGoalSet(fired)
	}
}

// fireTaskTimeouts fires on_task_timeout triggers for tasks that newly reached
// status='timeout' above the persisted watermark (task id → no double-fire).
func (sc *Scheduler) fireTaskTimeouts(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnTaskTimeout {
			want = append(want, tr)
		}
	}
	lastRaw, err := sc.readState(schedKeyLastTimeout)
	if err != nil {
		log.Printf("[trigger] 超时水位读取失败（跳过本轮，避免回放历史事件）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	events, err := sc.pg.TimedOutTasksSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务超时触发】"
		for _, tr := range want {
			if err := sc.fireAgentTrigger(parkedTrigger{
				Key:       triggerParkKey("task_timeout", e.NodeID, tr.ID),
				AgentKey:  tr.AgentKey,
				Title:     fmt.Sprintf("超时触发 · task#%d", e.TaskID),
				Message:   tr.TaskTimeoutMessage + msgCtx,
				TaskID:    e.TaskID,
				TaskDesc:  e.TaskDesc,
				TaskGoal:  e.TaskGoal,
				Mergeable: true,
			}); err != nil {
				// 停泊写失败：不推进该批水位，下轮重试（at-least-once）。
				log.Printf("[trigger] 任务 %d 暂停，超时事件停泊失败（水位不推进）: %v", e.TaskID, err)
				return
			}
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastTimeout, strconv.FormatInt(maxID, 10))
}

// fireTaskCreates fires on_task_create triggers for tasks newly created above the
// persisted watermark (task id → no double-fire across restarts).
func (sc *Scheduler) fireTaskCreates(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnTaskCreate {
			want = append(want, tr)
		}
	}
	lastRaw, err := sc.readState(schedKeyLastTaskCreate)
	if err != nil {
		log.Printf("[trigger] 任务创建水位读取失败（跳过本轮，避免回放历史事件）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	events, err := sc.pg.NewTasksSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		msgCtx := "\n\n【本次由任务创建触发】"
		for _, tr := range want {
			if err := sc.fireAgentTrigger(parkedTrigger{
				Key:       triggerParkKey("task_create", e.NodeID, tr.ID),
				AgentKey:  tr.AgentKey,
				Title:     fmt.Sprintf("任务创建触发 · task#%d", e.TaskID),
				Message:   tr.TaskCreateMessage + msgCtx,
				TaskID:    e.TaskID,
				TaskDesc:  e.TaskDesc,
				TaskGoal:  e.TaskGoal,
				Mergeable: true,
			}); err != nil {
				// 停泊写失败：不推进该批水位，下轮重试（at-least-once）。
				log.Printf("[trigger] 任务 %d 暂停，任务创建事件停泊失败（水位不推进）: %v", e.TaskID, err)
				return
			}
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastTaskCreate, strconv.FormatInt(maxID, 10))
}

// fireToolCalls fires on_tool_call triggers for tool calls (tool_result rows) above
// the persisted watermark whose tool name is in the trigger's selected set. The fire
// message carries the task id/desc/goal + tool name + (truncated) input & output.
func (sc *Scheduler) fireToolCalls(triggers []*db.AgentTrigger) {
	var want []*db.AgentTrigger
	for _, tr := range triggers {
		if tr.OnToolCall && len(tr.ToolNames) > 0 {
			want = append(want, tr)
		}
	}
	lastRaw, err := sc.readState(schedKeyLastToolCall)
	if err != nil {
		log.Printf("[trigger] 工具调用水位读取失败（跳过本轮，避免回放历史事件）: %v", err)
		return
	}
	last, _ := strconv.ParseInt(lastRaw, 10, 64)
	events, err := sc.pg.NewToolCallsSince(last)
	if err != nil || len(events) == 0 {
		return
	}
	// Advance the watermark even with no active trigger — see fireFindings.
	maxID := last
	for _, e := range events {
		if e.NodeID > maxID {
			maxID = e.NodeID
		}
		if len(want) == 0 {
			continue
		}
		errTag := ""
		if e.ToolIsErr {
			errTag = "[error] "
		}
		msgCtx := fmt.Sprintf("\n\n【本次由工具调用触发】\n工具: %s\n入参: %s\n返回: %s%s",
			e.Tool, trunc(e.ToolInput, 1500), errTag, trunc(e.ToolOutput, 1500))
		for _, tr := range want {
			if !containsFold(tr.ToolNames, e.Tool) {
				continue
			}
			// C-P2-11：失败的 report_finding 没有已提交的 finding，只跳过 reporter
			// agent 自身的空转触发；用户另配的同工具自定义触发仍可停泊（与 CARD-05
			// 证据门同口径：按 agent key 识别 reporter，不吞掉其它 agent）。
			if e.ToolIsErr && e.Tool == "report_finding" &&
				strings.Contains(strings.ToLower(tr.AgentKey), "reporter") {
				continue
			}
			// CARD-05 / STEP3 A-P2-1：reporter 证据门只跳过该 reporter 触发器的
			// 空转（unverified / 同版本报告已存在），不得吞掉用户另配的同工具自定义触发。
			if shouldSkipReportFindingTrigger(tr.AgentKey, e.Tool, e.ToolOutput, sc.pg) {
				log.Printf("[trigger] 跳过 reporter 空转触发：finding 证据未验证或同版本报告已存在（tool_call=%d, agent=%s）", e.NodeID, tr.AgentKey)
				continue
			}
			if err := sc.fireAgentTrigger(parkedTrigger{
				Key:       triggerParkKey("tool_call", e.NodeID, tr.ID),
				AgentKey:  tr.AgentKey,
				Title:     fmt.Sprintf("工具触发 · %s · task#%d", e.Tool, e.TaskID),
				Message:   tr.ToolCallMessage + msgCtx,
				TaskID:    e.TaskID,
				TaskDesc:  e.TaskDesc,
				TaskGoal:  e.TaskGoal,
				Mergeable: true,
			}); err != nil {
				// 停泊写失败：不推进该批水位，下轮重试（at-least-once）。
				log.Printf("[trigger] 任务 %d 暂停，工具调用事件停泊失败（水位不推进）: %v", e.TaskID, err)
				return
			}
		}
	}
	_ = sc.pg.SetSchedState(schedKeyLastToolCall, strconv.FormatInt(maxID, 10))
}

// containsFold reports whether name is in set (case-insensitive).
func containsFold(set []string, name string) bool {
	for _, s := range set {
		if strings.EqualFold(s, name) {
			return true
		}
	}
	return false
}

// trunc caps s to max runes, appending an ellipsis + original length when cut.
func trunc(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + fmt.Sprintf("…(已截断,共 %d 字)", len(r))
}

// readState 读取 scheduler_state 水位。db.GetSchedState 已把 sql.ErrNoRows 归一为
// "", nil，因此 err != nil 即真实 DB 读错（与 strategy_curator.ShouldRunCurator 同口径）。
// 发火 / 预算 / 播种等水位敏感路径必须使用该返回值：读错时跳过本轮，既不回放历史
// 事件也不推进水位，避免 DB 抖动触发触发风暴或漏预算告警。
func (sc *Scheduler) readState(key string) (string, error) {
	return sc.pg.GetSchedState(key)
}

// mustState 是非水位敏感路径与既有测试沿用的 best-effort 包装；读错归一空串，
// 不得用于发火 / 预算 / 播种（请改用 readState 显式处理错误）。
func (sc *Scheduler) mustState(key string) string {
	v, _ := sc.readState(key)
	return v
}

// readFiredGoalSet 是 firedGoalSet 的显式错误版本，供 fireGoals 在读错时跳过本轮。
func (sc *Scheduler) readFiredGoalSet() (map[int64]bool, error) {
	out := map[int64]bool{}
	raw, err := sc.readState(schedKeyFiredGoals)
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return out, nil
	}
	var ids []int64
	if json.Unmarshal([]byte(raw), &ids) == nil {
		for _, id := range ids {
			out[id] = true
		}
	}
	return out, nil
}

func (sc *Scheduler) firedGoalSet() map[int64]bool {
	out, _ := sc.readFiredGoalSet()
	if out == nil {
		return map[int64]bool{}
	}
	return out
}

// saveFiredGoalSetErr 写 fired_goals 集合并上抛写错，供 seedKey 判成败（
// 写失败不得标记已播种，否则下轮 fireGoals 会以空集合回放全史）。
func (sc *Scheduler) saveFiredGoalSetErr(set map[int64]bool) error {
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	b, _ := json.Marshal(ids)
	return sc.pg.SetSchedState(schedKeyFiredGoals, string(b))
}

func (sc *Scheduler) saveFiredGoalSet(set map[int64]bool) {
	if err := sc.saveFiredGoalSetErr(set); err != nil {
		log.Printf("[scheduler] save fired goals failed: %v", err)
	}
}
