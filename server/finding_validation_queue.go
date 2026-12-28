// finding 自动验证队列的执行器（E-05b，0.15.175）。
//
// 卡面顺序在仓库现实上的落法：租约 → 证据门（unverified 退回队列等补证据）→
// E-02 oracle（适用类别，RCE/XSS/SSRF，复用 retester 的任务守卫客户端）→
// retester 会话复测（复用 CreateFindingRetest/runConversation，不另起复测实现；
// 已有在途会话直接挂靠——卡面「不重复建会话」）→ 停租约等会话（每轮续租）→
// 会话完结后两路结论汇总 → E-01 ApplyRetestVerdict 回写。
//
// 两路共识矩阵（裁决留档，与卡面一致处不赘述）：
//   - reproduced+pass → confirmed；fixed+(fail|无 oracle) → fixed（走
//     ApplyRetestVerdict，与人工复测同一条状态链）
//   - reproduced+unsupported → confirmed（oracle 无该类探针=不参与共识，独立
//     复测单票足以升级——否则非三类的队列永远无法自动确认，队列失去意义）
//   - reproduced+fail、fixed+pass、inconclusive+pass → 结论冲突 → failed 待人工
//     （不自动升也不自动降，卡面原文）
//   - inconclusive+(fail|unsupported) → 双双不确认 → done、finding 保持 pending
//     （fail-conservative，与 E-01「inconclusive 零操作」同款裁决：证据不足不下结论）
//   - retester 会话 failed/stopped → 基础设施失败 → 退避重试 → 死信转人工
//
// 人工优先纪律：回写前 finding 已被人工处置（非 pending/in_progress）→ 不覆盖，
// 记 done（重放永不覆盖人工裁决，与 E-01 同纪律）。手动复测面（POST retest）零
// 变更：它经 CreateFindingRetest 的在途幂等与队列共享同一验证运行。
package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
)

const (
	validationLease = 5 * time.Minute
	validationBatch = 10
)

// validationPollInterval 为 var 以便定向测试注入短轮询周期（生产恒 10s）。
var validationPollInterval = 10 * time.Second

// validationWorkerOwner 本实例租约标识：hostname+pid（多实例互不踩租约）。
func validationWorkerOwner() string {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown-host"
	}
	return host + ":" + strconv.Itoa(os.Getpid())
}

// runValidationWorker 后台轮询主循环启动点（服务启动时 goroutine 拉起，随 s.ctx 退出）。
// S3-22A P2-3：用既有 runGuardedGoroutine 托管常驻 goroutine，server.go 的
// `go s.runValidationWorker()` 调用点不变；本函数把实际主循环交给守卫 goroutine，
// panic 被捕获留栈、不拖垮进程。
func (s *Server) runValidationWorker() {
	runGuardedGoroutine("validation-queue", nil, func() {
		s.runValidationWorkerLoop()
	})
}

// runValidationWorkerLoop 轮询主循环；单轮异常由 validationWorkerTick 兜底 recover。
func (s *Server) runValidationWorkerLoop() {
	owner := validationWorkerOwner()
	log.Printf("[validation-queue] 执行器启动（owner=%s，轮询 %v）", owner, validationPollInterval)
	ticker := time.NewTicker(validationPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		s.validationWorkerTick(owner)
	}
}

// validationWorkerTick 单轮轮询：panic 被吞并记录栈，循环继续。
func (s *Server) validationWorkerTick(owner string) {
	defer recoverBackgroundPanic("validation-queue")
	pg := s.m.pg
	if pg == nil {
		return
	}
	// 1) 在途项续租（retester 会话是异步的，队列行要在等待期间保活；
	//    崩溃后无人续租，自然过期回队）。
	if err := pg.RenewValidationLeases(s.ctx, owner, validationLease); err != nil {
		log.Printf("[validation-queue] 续租失败: %v", err)
	}
	// 2) 收割已完结的 retester 会话（停租约等会话的项）。
	s.reapLeasedValidations(pg, owner)
	// 3) 取新租约执行。
	items, err := pg.LeaseDueValidations(s.ctx, owner, validationBatch, validationLease)
	if err != nil {
		log.Printf("[validation-queue] 取租约失败: %v", err)
		return
	}
	for _, it := range items {
		s.validateOne(pg, owner, it)
	}
}

// reapLeasedValidations 对名下 leased 且挂了会话句柄的项查会话状态：完结则汇总
// 回写，仍在跑则继续等（租约已在主循环续过）。
func (s *Server) reapLeasedValidations(pg *db.DB, owner string) {
	ctx := db.WithValidationOwner(s.ctx, owner)
	// CARD-05：收租循环只读活跃项，避免 dead 历史项每 10s 反复占用 200 条窗口。
	items, err := pg.ListActiveValidationQueue(ctx, 200)
	if err != nil {
		log.Printf("[validation-queue] 读队列失败: %v", err)
		return
	}
	for _, it := range items {
		if it.Status != db.ValidationLeased || it.LeaseOwner != owner || it.RetestID <= 0 {
			continue
		}
		retests, err := pg.ListFindingRetests(it.FindingID)
		if err != nil {
			log.Printf("[validation-queue] 读复测记录失败（finding=%d）: %v", it.FindingID, err)
			continue
		}
		var latest *db.FindingRetest
		for _, r := range retests {
			if r.ID == it.RetestID {
				latest = r
				break
			}
		}
		if latest == nil {
			continue
		}
		switch latest.Status {
		case "pending", "running":
			continue // 会话还在跑
		case "completed":
			s.aggregateValidation(ctx, pg, it, latest.Verdict)
		default: // failed / stopped：基础设施失败，退避重试
			code, detail := db.RetestFailureClass(latest)
			reason := fmt.Sprintf("%s（status=%s, retest_id=%d）", detail, latest.Status, latest.ID)
			if detail == "" {
				reason = fmt.Sprintf("retester 会话未正常完结（status=%s, retest_id=%d）", latest.Status, latest.ID)
			}
			if err := pg.FinishValidationWithCode(ctx, it.ID, false, code, reason); err != nil {
				log.Printf("[validation-queue] 失败收尾（queue=%d finding=%d retest_id=%d code=%s status=%s）: %v",
					it.ID, it.FindingID, latest.ID, code, latest.Status, err)
				continue
			}
			log.Printf("[validation-queue] 失败退避（queue=%d finding=%d retest_id=%d code=%s status=%s）",
				it.ID, it.FindingID, latest.ID, code, latest.Status)
		}
	}
}

// validateOne 执行一项：证据门 → oracle → retester 会话（spawn 或挂靠）。
// 任何一步失败都走 FinishValidation(false) 退避；成功 spawn 后返回等待收割。
func (s *Server) validateOne(pg *db.DB, owner string, it *db.QueuedValidation) {
	ctx := db.WithValidationOwner(s.ctx, owner)
	f, err := pg.GetFinding(it.FindingID)
	if err != nil || f == nil {
		s.validationFailure(ctx, pg, it, "finding_missing", "finding 读取失败或不存在")
		return
	}
	// 人工优先：排队期间已被人工处置的不再自动验证（重放不覆盖人工裁决）。
	if f.Status != db.FindingPending && f.Status != db.FindingInProgress {
		_ = pg.FinishValidationWithCode(ctx, it.ID, true, "human_status_skip", "")
		return
	}
	// 证据门：unverified 退回队列等补证据（补通过由 SetFindingEvidenceStatus 触发补入队）。
	if f.EvidenceStatus == "unverified" {
		s.validationFailure(ctx, pg, it, "evidence_unverified", "evidence_status=unverified，等待补证据")
		return
	}
	if err := s.runOracleStage(ctx, pg, it, f); err != nil {
		// oracle 台账写失败 ⇒ 判定门证据不全，退避重试，绝不跳过 oracle 派复测
		// （否则后续聚合读不到 run 会按 unsupported 放行升 confirmed，fail-open）。
		s.validationFailure(ctx, pg, it, "oracle_ledger_write_failed", "oracle 台账落库失败: "+err.Error())
		return
	}
	if code, reason := s.spawnValidationRetest(ctx, pg, it, f); reason != "" {
		s.validationFailure(ctx, pg, it, code, reason)
	}
}

// validationFailure 统一失败收尾：落 reason_code + 退避/死信，并留分类日志（不打印原始入参）。
func (s *Server) validationFailure(ctx context.Context, pg *db.DB, it *db.QueuedValidation, code, reason string) {
	if code == "" {
		code = "spawn_failed"
	}
	if err := pg.FinishValidationWithCode(ctx, it.ID, false, code, reason); err != nil {
		log.Printf("[validation-queue] 失败收尾（queue=%d finding=%d code=%s）: %v", it.ID, it.FindingID, code, err)
		return
	}
	log.Printf("[validation-queue] 失败退避（queue=%d finding=%d code=%s）", it.ID, it.FindingID, code)
}

// runOracleStage E-02 oracle（仅适用类别跑探针；台账只落已知 kind——表的 CHECK
// 不收空 kind，聚合层把「无 run」当 unsupported=不参与共识，语义一致）。
// 台账写入失败必须向上返回：写失败被吞会让聚合层把「无 run」误读成
// unsupported 而自动升 confirmed（fail-open），故一律退避重试、不派复测。
func (s *Server) runOracleStage(ctx context.Context, pg *db.DB, it *db.QueuedValidation, f *db.DBFinding) error {
	kind := agent.OracleKindForClass(f.VulnClass, f.Name)
	if kind == "" {
		return nil
	}
	run := db.FindingOracleRun{FindingID: f.ID, Kind: kind, Verdict: string(agent.OracleUnsupported)}
	target := evidence.FirstEvidenceURL(f.Evidence)
	param := firstQueryParamName(target)
	insert := func() error {
		if _, err := pg.InsertFindingOracleRun(ctx, run); err != nil {
			return fmt.Errorf("finding=%d queue=%d kind=%s: %w", f.ID, it.ID, run.Kind, err)
		}
		return nil
	}
	if target == "" || param == "" {
		run.Detail = "证据无可注入的 URL/参数，oracle 不跑（不虚构结论）"
		return insert()
	}
	var client *http.Client
	if f.TaskID != nil {
		client = s.retestBaselineClient(*f.TaskID)
	}
	if client == nil {
		run.Detail = "任务守卫客户端不可用，oracle 不跑"
		return insert()
	}
	res, err := agent.RunFindingOracle(ctx, agent.OracleProbe{
		FindingID: f.ID, Kind: kind, TargetURL: target, Param: param, Client: client,
	})
	if err != nil {
		run.Verdict = string(agent.OracleFail)
		run.Detail = "oracle 执行失败: " + err.Error()
		return insert()
	}
	run.Verdict = string(res.Verdict)
	run.Assertion = res.Assertion
	run.Detail = res.Detail
	run.Token = res.Token
	run.EffectPreExisted = res.EffectPreExisted
	run.ElapsedMs = res.ElapsedMs
	return insert()
}

// spawnValidationRetest 挂靠/发起 retester 会话。返回非空 reason 表示失败（调用方退避），
// code 为机器可读失败分类。
func (s *Server) spawnValidationRetest(ctx context.Context, pg *db.DB, it *db.QueuedValidation, f *db.DBFinding) (code, reason string) {
	if st, c, r := s.findingRetestPrecondition(pg); st != 0 {
		if c == "" {
			c = "spawn_failed"
		}
		return c, r
	}
	// RETEST-TASKLESS-1（0.18.122）：无任务身份的 finding 永远拿不到 SoD 任务
	// 上下文，派发只会白烧一次 attempts（会话跑完也必被拒）。在工具绑定等前置
	// 条件校验之后直接判死转人工，不再自动重试。
	if f.TaskID == nil && it.ID > 0 {
		if err := pg.AbandonValidation(ctx, it.ID, "taskless_finding", "finding 未绑定任务，无法建立 SoD 任务上下文"); err != nil {
			log.Printf("[validation-queue] 判死失败（queue=%d finding=%d）: %v", it.ID, it.FindingID, err)
		}
		return "", ""
	}
	retest, conv, created, err := pg.CreateFindingRetest(ctx, f.ID, "自动验证队列派发（无人工发起）")
	if err != nil {
		return "spawn_failed", "创建复测会话失败: " + err.Error()
	}
	if err := pg.SetValidationRetest(ctx, it.ID, retest.ID); err != nil {
		// 本次新建的会话没能登记到队列行（行已不在 leased）→ 立即封口为 failed，
		// 避免遗留无主 pending 会话占住 finding 的在途复测幂等位。
		if created {
			s.finishRetest(retest.ID, "failed", "登记队列会话句柄失败")
		}
		return "spawn_failed", "登记会话句柄失败: " + err.Error()
	}
	if !created {
		return "", "" // 已有在途会话：直接挂靠等待（不重复建会话，卡面验收）
	}
	busyKey := s.convBusyKey(conv.ID)
	s.chatMu.Lock()
	s.chatBusy[busyKey] = true
	s.chatMu.Unlock()
	s.runFindingRetestBaseline(retest)
	s.runConversation(conv, retest.InitialMessage(), busyKey)
	return "", ""
}

// validationRetestBlocked 复测面的前置条件（与 startFindingRetest 单一真源，缺一
// 不可——缺了就退避重试，绝不跳过验证直接下结论）。返回空串表示通过。
func (s *Server) validationRetestBlocked(pg *db.DB) string {
	_, _, reason := s.findingRetestPrecondition(pg)
	return reason
}

// validationConsensus 两路共识矩阵（纯函数，单测全覆盖）。返回 (动作, 说明)：
//   - "apply"    → 两路一致（或 oracle 不参与共识）：按 retester verdict 回写
//   - "conflict" → 结论冲突：终态 failed 转人工
//   - "noop"     → 双双不确认：done、finding 保持原状（fail-conservative）
func validationConsensus(verdict string, oracle agent.OracleVerdict) (string, string) {
	switch {
	case verdict == "reproduced" && oracle == agent.OracleFail,
		verdict == "fixed" && oracle == agent.OraclePass,
		verdict == "inconclusive" && oracle == agent.OraclePass:
		return "conflict", fmt.Sprintf("结论冲突：retester=%s oracle=%s，转人工裁决", verdict, oracle)
	case verdict == "reproduced", verdict == "fixed":
		return "apply", ""
	default: // inconclusive（+fail/unsupported）：双双不确认，不下结论
		return "noop", ""
	}
}

// aggregateValidation 两路共识汇总：oracle 结论取台账最新 run（无 run =
// unsupported=不参与共识）；retester verdict 来自完结会话。结论落 Findings 状态
// 走 E-01 ApplyRetestVerdict（reproduced→confirmed、fixed→fixed；inconclusive
// 零操作）。冲突 → failed 待人工（终态，重试无意义）。
func (s *Server) aggregateValidation(ctx context.Context, pg *db.DB, it *db.QueuedValidation, verdict string) {
	// 读失败绝不能按 unsupported 放行：缺证据时退避重试，不升 confirmed，
	// finding 保持 pending 留人工裁决口（fail-closed）。
	runs, err := pg.ListFindingOracleRuns(ctx, it.FindingID, 1)
	if err != nil {
		log.Printf("[validation-queue] 读 oracle 台账失败（queue=%d finding=%d）: %v", it.ID, it.FindingID, err)
		s.validationFailure(ctx, pg, it, "oracle_ledger_read_failed", "读 oracle 台账失败: "+err.Error())
		return
	}
	oracle := agent.OracleUnsupported
	if len(runs) > 0 {
		oracle = agent.OracleVerdict(runs[0].Verdict)
	}
	action, reason := validationConsensus(verdict, oracle)
	switch action {
	case "conflict":
		if err := pg.FailValidationConflictWithCode(ctx, it.ID, "validation_conflict", reason); err != nil {
			log.Printf("[validation-queue] 冲突置 failed 失败（queue=%d）: %v", it.ID, err)
		}
		log.Printf("[validation-queue] finding=%d %s", it.FindingID, reason)
		return
	case "apply":
		// 人工优先：回写前再查一次处置状态（排队/等待期间可能已被人工裁决）。
		f, err := pg.GetFinding(it.FindingID)
		if err != nil || f == nil {
			_ = pg.FinishValidation(ctx, it.ID, false, "回写前读取 finding 失败")
			return
		}
		if f.Status != db.FindingPending && f.Status != db.FindingInProgress {
			_ = pg.FinishValidationWithCode(ctx, it.ID, true, "done_human_priority", "")
			return
		}
		// E-07 对抗性自检阶段：oracle 适用类别在升 confirmed 前先过变体矩阵
		//（换身份/换参数序/换客户端），任一变体失败不升级、失败变体落台账供人工。
		// fixed 是降级路径，无需对抗确认。
		if verdict == "reproduced" {
			blocked, err := s.adversarialGateBlocked(pg, f)
			if err != nil {
				// 台账读错是基础设施失败，不是「自检未过」：退避重试，绝不落
				// done_adversarial_blocked 把可恢复失败误判成确定性阻断。
				s.validationFailure(ctx, pg, it, "oracle_ledger_read_failed", "对抗自检读 oracle 台账失败: "+err.Error())
				return
			}
			if blocked {
				// 自检未过是确定性结论（done，重试无意义）：finding 保持 pending，
				// 失败变体在 finding_adversarial_checks 台账+日志供人工裁决。
				_ = pg.FinishValidationWithCode(ctx, it.ID, true, "done_adversarial_blocked", "")
				return
			}
		}
		var nodeID int64
		if f.NodeID != nil {
			nodeID = *f.NodeID
		}
		if err := agent.ApplyRetestVerdict(pg, it.FindingID, nodeID, verdict); err != nil {
			_ = pg.FinishValidationWithCode(ctx, it.ID, false, "apply_verdict_failed", "回写验证结论失败: "+err.Error())
			return
		}
		// I-02（0.15.212）Playbook 沉淀：reproduced（→confirmed）且过 oracle 的
		// critical/high finding 自动快照攻击链。best-effort：失败只记日志，
		// 不影响验证闭环；资格判定（confirmed+severity+oracle pass）在门面内。
		if verdict == "reproduced" {
			if _, _, err := NewPlaybook(pg).SnapshotFromFinding(ctx, it.FindingID); err != nil {
				log.Printf("[playbook] finding=%d 沉淀跳过: %v", it.FindingID, err)
			}
			// I-03（0.15.213）KB hit 记账：确认即兑现——沿 yields 边回溯产出意图，
			// 意图挂了 strategy_id（propose_intent W12）就按引用记成功（确定性，
			// 不调模型）。best-effort：失败只记日志。
			taskNum := int64(0)
			if f.TaskID != nil {
				taskNum = *f.TaskID
			}
			kbHitForFinding(pg, taskNum, it.FindingID)
		}
	}
	doneCode := "done_noop_inconclusive"
	if action == "apply" {
		doneCode = "done_applied_fixed"
		if verdict == "reproduced" {
			doneCode = "done_applied_reproduced"
		}
	}
	_ = pg.FinishValidationWithCode(ctx, it.ID, true, doneCode, "")
}

// adversarialGateBlocked E-07 升级门：oracle 适用类别（有 pass 台账 run）才跑
// 变体矩阵（非三类无机械探针可变异——不做对抗自检，维持 E-05 口径，绝不虚判）。
// 返回 (是否自检未过, 读台账错误)：只有明确的自检未过才返回 (true, nil)；
// 台账读错一律返回 (false, err)，由调用方走 oracle_ledger_read_failed 退避重试，
// 不得误落 done_adversarial_blocked 当成确定性阻断。台账每变体一行，全量落库。
func (s *Server) adversarialGateBlocked(pg *db.DB, f *db.DBFinding) (bool, error) {
	runs, err := pg.ListFindingOracleRuns(s.ctx, f.ID, 1)
	if err != nil {
		// 台账读失败不得当成「无 pass run」放行升 confirmed，也不得当成
		// 「自检未过」终结队列项——上抛让调用方退避重试（fail-closed）。
		log.Printf("[validation-queue] 对抗自检读 oracle 台账失败（finding=%d）: %v", f.ID, err)
		return false, fmt.Errorf("读 oracle 台账失败: %w", err)
	}
	if len(runs) == 0 || runs[0].Verdict != string(agent.OraclePass) {
		return false, nil // 无 pass run：无可变异的机械基线，不做对抗自检
	}
	target := evidence.FirstEvidenceURL(f.Evidence)
	base := agent.OracleProbe{
		FindingID: f.ID,
		Kind:      runs[0].Kind,
		TargetURL: target,
		Param:     firstQueryParamName(target),
		Token:     runs[0].Token, // 同一 token 打到底：变体判的是同一利用在不同条件下是否成立
		Client:    s.retestBaselineClient(ptrTaskID(f.TaskID)),
		Timeout:   30 * time.Second,
	}
	if base.TargetURL == "" || base.Param == "" || base.Client == nil {
		return false, nil // 无可注入面/守卫客户端不可用：跳过自检（不虚判，也不误伤升级）
	}
	res, err := agent.RunAdversarialSelfCheck(s.ctx, base, agent.VariantsForSeverity(f.Severity))
	if err != nil {
		log.Printf("[validation-queue] 对抗自检执行失败（finding=%d）: %v", f.ID, err)
		return false, nil // 执行失败不是「假漏洞证据」——不挡升级，oracle/retester 已过
	}
	rows := make([]db.AdversarialCheckRow, 0, len(res.Variants))
	for _, v := range res.Variants {
		rows = append(rows, db.AdversarialCheckRow{Variant: v.Name, Passed: v.Passed, Detail: v.Detail})
	}
	if err := pg.InsertAdversarialChecks(s.ctx, f.ID, rows); err != nil {
		log.Printf("[validation-queue] 自检台账落库失败（finding=%d）: %v", f.ID, err)
	}
	if res.Passed {
		return false, nil
	}
	var failed []string
	for _, v := range res.Variants {
		if !v.Passed {
			failed = append(failed, v.Name)
		}
	}
	log.Printf("[validation-queue] finding=%d 对抗自检未过（%s）——不升 confirmed，转人工", f.ID, strings.Join(failed, ","))
	return true, nil
}

// ptrTaskID 解引用任务 id（nil → 0）。
func ptrTaskID(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// validationQueueList 是 GET /api/exploration/findings/validation-queue：队列读面
// （卡面「队列状态可见」；发现列表列属 F 面，先给独立读端点不挤列表契约）。
// ARCH-3.2 附加 worker_enabled / manual_takeover_code 供人工接管读面使用（items 契约不变）。
func (s *Server) validationQueueList(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	items, err := pg.ListValidationQueue(r.Context(), 100)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if items == nil {
		items = []*db.QueuedValidation{}
	}
	writeJSON(w, 200, map[string]any{
		"items":                items,
		"worker_enabled":       db.CachedValidationWorkerEnabled(),
		"manual_takeover_code": db.ValidationManualTakeoverCode,
	})
}

// drainDisabledValidationQueue 是自动验证队列显式关闭时的存量补偿：
//   - 把 queued/leased 活跃行一次性收口为 done/manual_takeover（清租约），
//     使队列活跃行归零，不留悬挂 pending 队列项；
//   - 对 leased 行挂着的在途 retester 会话置 stopped（不调度新会话、不调用
//     ApplyRetestVerdict），避免遗留 running 会话占住 finding 在途复测幂等位；
//   - finding 保持 pending 由人工裁决；人工接管面为
//     POST /api/exploration/findings/{id}/retests 与 GET validation-queue 读面。
func (s *Server) drainDisabledValidationQueue() (int, error) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return 0, nil
	}
	pg := s.m.pg
	drained, err := pg.DrainActiveValidationQueueForManualTakeover(s.ctx, 200)
	if err != nil {
		return 0, err
	}
	for _, it := range drained {
		if it == nil || it.RetestID <= 0 {
			continue
		}
		rets, err := pg.ListFindingRetests(it.FindingID)
		if err != nil {
			log.Printf("[validation-queue] drain 读复测记录失败（finding=%d）: %v", it.FindingID, err)
			continue
		}
		for _, ret := range rets {
			if ret.ID != it.RetestID || (ret.Status != "pending" && ret.Status != "running") {
				continue
			}
			if err := pg.FinishFindingRetest(ret.ID, "stopped",
				"自动验证队列已显式关闭，转人工复测接管"); err != nil {
				log.Printf("[validation-queue] drain 收口在途复测会话失败（retest=%d）: %v", ret.ID, err)
			}
		}
	}
	return len(drained), nil
}

// drainDisabledValidationQueueLoop 仅当 ARTEX_VALIDATION_WORKER_ENABLED=false（或
// settings 显式 false）时拉起：启动即 drain 一次，并按轮询周期兜住关闭期间新入队的
// queued/leased 行，直到 ctx 取消。绝不调用 ApplyRetestVerdict、绝不自动派复测。
func (s *Server) drainDisabledValidationQueueLoop(ctx context.Context) {
	runGuardedGoroutine("validation-queue-drain", nil, func() {
		log.Printf("[validation-queue] 自动执行器已关闭，存量 queued/leased 转人工接管（%s）",
			db.ValidationManualTakeoverCode)
		tick := func() {
			defer recoverBackgroundPanic("validation-queue-drain")
			n, err := s.drainDisabledValidationQueue()
			if err != nil {
				log.Printf("[validation-queue] drain 失败，下轮重试: %v", err)
				return
			}
			if n > 0 {
				log.Printf("[validation-queue] drain 转人工接管 %d 条（finding 保持 pending，走人工复测面）", n)
			}
		}
		tick()
		ticker := time.NewTicker(validationPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			tick()
		}
	})
}

// firstQueryParamName 取 URL 第一个 query 参数名（oracle 探针的注入位）；无参数返回空。
//
// 0.15.207 修复：旧实现 `for k := range u.Query()` 迭代的是 map（url.Values），
// Go map 遍历顺序随机化——多参数时「第一个」是随机的（H-2 批尾回归抓到的存量
// flaky，E-07b 0.15.177 引入）。改为按 RawQuery 原始顺序取首个非空参数名；
// 键做与 url.Query() 一致的 unescape（失败回退原样，契约不变）。
func firstQueryParamName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.RawQuery
	for i := 0; i < len(q); {
		for i < len(q) && q[i] == '&' {
			i++
		}
		j := i
		for j < len(q) && q[j] != '&' {
			j++
		}
		if j > i {
			kv := q[i:j]
			if eq := strings.IndexByte(kv, '='); eq >= 0 {
				kv = kv[:eq]
			}
			if kv != "" {
				if k, uerr := url.QueryUnescape(kv); uerr == nil {
					kv = k
				}
				return kv
			}
		}
		i = j + 1
	}
	return ""
}
