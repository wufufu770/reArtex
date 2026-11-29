package server

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
)

// D-09-W3（0.15.141）：自愈恢复策略 + 检查点续跑。PG 用例：无库自动跳过。

func newSelfHealTest(t *testing.T, desc string) (*Server, *db.DB, *Task, *db.PlanStore, int64) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	if err := pg.EnsurePlanDagSchema(); err != nil {
		t.Fatalf("plan dag schema: %v", err)
	}
	task, tid := concurrencyTestTask(t, s, pg, desc)
	return s, pg, task, pg.Plan(task.Store.ID()), tid
}

// selfHealIntent 建一条 open 意图 + plan 镜像行（max_retries 可配）。
func selfHealIntent(t *testing.T, task *Task, ps *db.PlanStore, text string, maxRetries int) (*db.Node, int64) {
	t.Helper()
	id, err := task.Store.AddIntent(map[string]any{"text": text, "summary": text}, 0, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.UpsertNode(&db.PlanNode{
		NodeID: id, Status: db.PlanNodePending,
		MaxRetries: maxRetries, Payload: json.RawMessage(`{"summary":"` + text + `"}`),
	}); err != nil {
		t.Fatalf("建 plan 镜像: %v", err)
	}
	fr, err := task.Store.Frontier(10)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range fr {
		if n.ID == id {
			return n, id
		}
	}
	t.Fatal("意图不在 frontier")
	return nil, 0
}

// completePlanNode 把镜像行置 completed（经权威 CAS 写，带一条检查点）。
func completePlanNode(t *testing.T, ps *db.PlanStore, nodeID int64, summary string) {
	t.Helper()
	if err := ps.SetNodeStatus(nodeID, db.PlanNodeCompleted, -1, false); err != nil {
		t.Fatalf("置 completed: %v", err)
	}
	snap, err := ps.SnapshotJSON()
	if err != nil {
		t.Fatalf("快照: %v", err)
	}
	if _, err := ps.WriteCheckpoint(1, snap); err != nil {
		t.Fatalf("写检查点: %v", err)
	}
	_ = summary
}

// TestSelfHealResumeInjectsCompletedSteps：3 步计划，第 1 步 completed、意图
// （第 2 步）超时失败 requeue 后重新认领——注入块列出第 1 步（勿重做），不含
// 自身/未完成步骤；双跑幂等（同输入同 payload）；DB payload 不落库。
func TestSelfHealResumeInjectsCompletedSteps(t *testing.T) {
	s, pg, task, ps, _ := newSelfHealTest(t, "检查点续跑")
	_ = pg
	intent, intentID := selfHealIntent(t, task, ps, "第二步：对目标做注入验证", 2)
	step1, _ := selfHealIntent(t, task, ps, "第一步：端口扫描", 2)
	step3, _ := selfHealIntent(t, task, ps, "第三步：复测", 2)
	completePlanNode(t, ps, step1.ID, "第一步：端口扫描")
	_ = step3

	s.engine.injectSelfHealResume(task, intent)

	var p1 map[string]any
	if err := json.Unmarshal(intent.Payload, &p1); err != nil {
		t.Fatalf("解 payload: %v", err)
	}
	resume, ok := p1["selfheal_resume"].(string)
	if !ok {
		t.Fatalf("应注入 selfheal_resume，payload=%s", intent.Payload)
	}
	if !strings.Contains(resume, "勿重做") {
		t.Errorf("注入块应含「勿重做」：%s", resume)
	}
	if !strings.Contains(resume, "端口扫描") {
		t.Errorf("注入块应含已完成第 1 步描述：%s", resume)
	}
	if strings.Contains(resume, "注入验证") || strings.Contains(resume, "复测") {
		t.Errorf("注入块不得含自身/未完成步骤：%s", resume)
	}
	if _, exists := p1["text"]; !exists {
		t.Error("原 payload 字段应保留")
	}
	// 幂等：重跑（同检查点）产出一致。
	s.engine.injectSelfHealResume(task, intent)
	var p2 map[string]any
	if err := json.Unmarshal(intent.Payload, &p2); err != nil {
		t.Fatalf("解 payload: %v", err)
	}
	if p2["selfheal_resume"] != resume {
		t.Errorf("同检查点重复恢复应产出一致：\n%s\n---\n%s", resume, p2["selfheal_resume"])
	}
	// DB 权威 payload 不被注入污染（内存态注入）。
	var raw string
	if err := pg.QueryRow(`SELECT payload->>'text' FROM exploration_nodes WHERE id=$1`, intentID).Scan(&raw); err != nil {
		t.Fatalf("读 DB payload: %v", err)
	}
	if strings.Contains(raw, "selfheal_resume") {
		t.Error("注入不得落库（DB payload 应保持原样）")
	}
}

// TestSelfHealNoCheckpointIsNoop：无检查点（镜像行有 completed 但没写过检查点）
// 注入为 no-op——不造第二套检查点格式。
func TestSelfHealNoCheckpointIsNoop(t *testing.T) {
	s, pg, task, ps, _ := newSelfHealTest(t, "无检查点")
	_ = pg
	intent, _ := selfHealIntent(t, task, ps, "孤立意图", 2)
	// completed 但不写检查点。
	if err := ps.SetNodeStatus(intent.ID, db.PlanNodeCompleted, -1, false); err != nil {
		t.Fatal(err)
	}
	before := string(intent.Payload)
	s.engine.injectSelfHealResume(task, intent)
	if string(intent.Payload) != before {
		t.Errorf("无检查点应 no-op：%s → %s", before, intent.Payload)
	}
}

// TestSelfHealRetryThenBudgetExhausted：可重试失败（软模型错误）→ requeue
// （retries_used+1）；第二次失败超 max_retries=1 → stopped 不再认领 + 审计。
func TestSelfHealRetryThenBudgetExhausted(t *testing.T) {
	s, pg, task, ps, _ := newSelfHealTest(t, "预算耗尽")
	intent, intentID := selfHealIntent(t, task, ps, "易失败意图", 1)
	failErr := errors.New("provider error: status 500 upstream")

	// 第一次失败（blocked）：requeue 回 open，计数 1/1。
	if err := transitionIntentState(task.Store, intentID, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, intentID, "running", "blocked"); err != nil {
		t.Fatal(err)
	}
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonModelError, failErr)
	if st, err := task.Store.IntentState(intentID); err != nil || st != "open" {
		t.Fatalf("可重试失败应 requeue 回 open，实际 %s err=%v", st, err)
	}
	used, maxN, err := planRetryBudget(ps, intentID)
	if err != nil || used != 1 || maxN != 1 {
		t.Fatalf("计数应 1/1，实际 %d/%d err=%v", used, maxN, err)
	}

	// 第二次失败：open→blocked（新的一轮结算）→ 超预算 → stopped。
	if err := transitionIntentState(task.Store, intentID, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, intentID, "running", "blocked"); err != nil {
		t.Fatal(err)
	}
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonModelError, failErr)
	if st, err := task.Store.IntentState(intentID); err != nil || st != "stopped" {
		t.Fatalf("超预算应 stopped，实际 %s err=%v", st, err)
	}
	// 不再认领：stopped 不在 frontier。
	if got := s.engine.claimNext(task, "work#1"); got != nil {
		t.Fatalf("stopped 意图不得被认领，实际领到 #%d", got.ID)
	}
	// 审计必落。
	var audits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE action='retry_exhausted' AND payload::jsonb->>'intent_id'=$1`,
		strconv.FormatInt(intentID, 10)).Scan(&audits); err != nil {
		t.Fatalf("查审计: %v", err)
	}
	if audits != 1 {
		t.Fatalf("预算耗尽应落 1 条审计，实际 %d", audits)
	}
}

// TestSelfHealRateLimitedNotCounted：RATE_LIMITED 不计 retries（卡面明示）——
// requeue 但 retries_used 保持 0。
func TestSelfHealRateLimitedNotCounted(t *testing.T) {
	s, pg, task, ps, _ := newSelfHealTest(t, "限流不计")
	_ = pg
	intent, intentID := selfHealIntent(t, task, ps, "限流意图", 2)
	if err := transitionIntentState(task.Store, intentID, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, intentID, "running", "blocked"); err != nil {
		t.Fatal(err)
	}
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonModelError, errors.New("provider error: status 429 too many requests"))
	if st, _ := task.Store.IntentState(intentID); st != "open" {
		t.Fatalf("限流应 requeue，实际 %s", st)
	}
	used, _, err := planRetryBudget(ps, intentID)
	if err != nil || used != 0 {
		t.Fatalf("限流不得计入 retries_used，实际 %d err=%v", used, err)
	}
}

// TestSelfHealFailStaysTerminal：TOOL_ERROR（钩子停止）直接失败——不 requeue、
// 不计账。
func TestSelfHealFailStaysTerminal(t *testing.T) {
	s, pg, task, ps, _ := newSelfHealTest(t, "确定性失败")
	_ = pg
	intent, intentID := selfHealIntent(t, task, ps, "钩子意图", 2)
	if err := transitionIntentState(task.Store, intentID, "open", "running"); err != nil {
		t.Fatal(err)
	}
	if err := transitionIntentState(task.Store, intentID, "running", "blocked"); err != nil {
		t.Fatal(err)
	}
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonHookStopped, errors.New("hook stopped"))
	if st, _ := task.Store.IntentState(intentID); st != "blocked" {
		t.Fatalf("确定性失败应维持终态 blocked，实际 %s", st)
	}
	used, _, _ := planRetryBudget(ps, intentID)
	if used != 0 {
		t.Errorf("确定性失败不计账，实际 %d", used)
	}
	// UNKNOWN 升级人工日志同样维持终态。
	s.engine.selfHealOnSettlement(task, intent, "blocked", harness.ReasonAbortedStreaming, nil)
	if st, _ := task.Store.IntentState(intentID); st != "blocked" {
		t.Errorf("UNKNOWN 应维持终态，实际 %s", st)
	}
}

// TestSelfHealTimeoutPolicy：TIMEOUT → 检查点重试（计入 retries）——策略表钉值。
func TestSelfHealTimeoutPolicy(t *testing.T) {
	action, counts := selfHealPolicy(newFailure(agent.ErrTimeout, true))
	if action != healRetryCheckpoint || !counts {
		t.Errorf("TIMEOUT 应 retry_checkpoint 且计数，实际 %s/%v", action, counts)
	}
	action, counts = selfHealPolicy(newFailure(agent.ErrRateLimited, true))
	if action != healRetryOtherModel || counts {
		t.Errorf("RATE_LIMITED 应 retry_other_model 且不计，实际 %s/%v", action, counts)
	}
	action, counts = selfHealPolicy(newFailure(agent.ErrModelError, true))
	if action != healRetryOtherModel || !counts {
		t.Errorf("软模型失败应降档重试且计数，实际 %s/%v", action, counts)
	}
	action, _ = selfHealPolicy(newFailure(agent.ErrModelError, false))
	if action != healFail {
		t.Errorf("硬模型失败应 fail，实际 %s", action)
	}
	action, _ = selfHealPolicy(newFailure(agent.ErrToolError, false))
	if action != healFail {
		t.Errorf("TOOL_ERROR 应 fail，实际 %s", action)
	}
	action, _ = selfHealPolicy(newFailure(agent.ErrScopeDenied, false))
	if action != healFail {
		t.Errorf("SCOPE_DENIED 应 fail，实际 %s", action)
	}
	action, _ = selfHealPolicy(newFailure(agent.ErrEvidenceWeak, false))
	if action != healVerifyQueueAnnot {
		t.Errorf("EVIDENCE_WEAK 应 verify_queue，实际 %s", action)
	}
	action, _ = selfHealPolicy(newFailure(agent.ErrUnknown, false))
	if action != healEscalate {
		t.Errorf("UNKNOWN 应 escalate，实际 %s", action)
	}
}

func newFailure(kind agent.WorkerErrorKind, retryable bool) agent.WorkerFailure {
	return agent.WorkerFailure{Kind: kind, Retryable: retryable}
}

// TestSelfHealResumeDeadlineInjectLong：注入块长度边界——超过 800 字符截断
// （安全要求：注入内容过长度截断）。
func TestSelfHealResumeDeadlineInjectLong(t *testing.T) {
	s, _, task, ps, _ := newSelfHealTest(t, "长度截断")
	intent, _ := selfHealIntent(t, task, ps, "目标意图", 2)
	// 造 8 个超长已完成步骤。
	for i := 0; i < 8; i++ {
		id, err := task.Store.AddIntent(map[string]any{"text": "长步骤"}, 0, nil, "planner")
		if err != nil {
			t.Fatal(err)
		}
		long := strings.Repeat("步骤描述内容", 100)
		if err := ps.UpsertNode(&db.PlanNode{
			NodeID: id, Status: db.PlanNodePending,
			Payload: json.RawMessage(`{"summary":"` + long + `"}`),
		}); err != nil {
			t.Fatal(err)
		}
		if err := ps.SetNodeStatus(id, db.PlanNodeCompleted, -1, false); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := ps.SnapshotJSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ps.WriteCheckpoint(2, snap); err != nil {
		t.Fatal(err)
	}
	s.engine.injectSelfHealResume(task, intent)
	var p map[string]any
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		t.Fatal(err)
	}
	resume, _ := p["selfheal_resume"].(string)
	if len([]rune(resume)) > selfHealResumeBlockMax {
		t.Errorf("注入块应截断到 %d 字符内，实际 %d", selfHealResumeBlockMax, len([]rune(resume)))
	}
	if resume == "" {
		t.Fatal("应产出注入块")
	}
}
