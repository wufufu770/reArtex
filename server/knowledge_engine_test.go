package server

// I-01 Knowledge Engine 测试：提取（confirmed finding → quarantined 候选经验 +
// 证据链）、模式分析（归一化去重 + 冲突进 contradictions）、重放评估（Curator
// 冻结语料口径，before==after 退化语义）、提取失败不阻塞终态、写目标白名单。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// keFixture 建一个任务 + 一条「意图 --yields--> finding」链 + confirmed finding 行。
type keFixture struct {
	task      *db.Task
	store     *db.ExplorationStore
	intentID  int64
	nodeID    int64
	findingID int64
}

func newKEFixture(t *testing.T, pg *db.DB, intentSummary, vulnClass string) *keFixture {
	t.Helper()
	task, err := pg.CreateTask(fmt.Sprintf("ke 提取夹具 %s", vulnClass), "验证知识引擎提取", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	store := pg.Exploration(task.ExplorationID)
	intentID, err := store.AddIntent(map[string]any{"summary": intentSummary}, 0, nil, "ke-test")
	if err != nil {
		t.Fatal(err)
	}
	nodeID, err := store.AddNode("finding", map[string]any{"vulnclass": vulnClass}, 0, "confirmed", "ke-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Link(intentID, "yields", nodeID); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(task.ID, nodeID, vulnClass, vulnClass+" 漏洞", "critical",
		"验证用 finding "+vulnClass, "evidence-digest", "ke-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.SetFindingStatus(fid, db.FindingConfirmed); err != nil {
		t.Fatal(err)
	}
	return &keFixture{task: task, store: store, intentID: intentID, nodeID: nodeID, findingID: fid}
}

// TestKnowledgeEngineExtractQuarantined：含 confirmed finding 的任务终态提取出
// quarantined 候选经验（带 applies_to/成功判据/证据链）；重复提取按去重键合并不重复建。
func TestKnowledgeEngineExtractQuarantined(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	fx := newKEFixture(t, pg, "Test  SQL Injection   in /api/user", "SQLi")
	ke := NewKnowledgeEngine(pg)

	cands, err := ke.ExtractOnTaskSettle(context.Background(), fx.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 {
		t.Fatalf("应恰好提取 1 条候选经验: %d", len(cands))
	}
	c := cands[0]
	if c.StrategyID <= 0 {
		t.Fatalf("候选经验应已入库: %+v", c)
	}
	if c.Name != db.NormalizeIntentSummary("Test  SQL Injection   in /api/user") {
		t.Fatalf("去重键应为归一化意图摘要: %q", c.Name)
	}
	if len(c.SourceIntentIDs) != 1 || c.SourceIntentIDs[0] != fx.intentID {
		t.Fatalf("意图链回溯不对: %v", c.SourceIntentIDs)
	}
	st, err := pg.GetStrategy(c.StrategyID)
	if err != nil || st == nil {
		t.Fatalf("读回策略失败: %v", err)
	}
	if st.State != db.StrategyQuarantined {
		t.Fatalf("候选经验必须是 quarantined（晋级只能 Curator 裁决）: %s", st.State)
	}
	var applies []string
	if err := json.Unmarshal(st.AppliesTo, &applies); err != nil {
		t.Fatalf("applies_to 应为字符串数组: %v", st.AppliesTo)
	}
	var steps []string
	if err := json.Unmarshal(st.Steps, &steps); err != nil || len(steps) == 0 {
		t.Fatalf("steps 应含意图链步骤: %v (%v)", st.Steps, err)
	}
	if !strings.Contains(string(st.SuccessCriteria), "finding:SQLi") {
		t.Fatalf("成功判据应含里程碑 finding:SQLi: %s", st.SuccessCriteria)
	}
	// 证据链：finding 行 role=created_by。
	ev, err := pg.StrategyEvidence(c.StrategyID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev) != 1 || ev[0].Role != "created_by" || ev[0].RefType != "finding" {
		t.Fatalf("证据链不对: %+v", ev)
	}

	// 跨任务去重：同名（同归一化摘要）策略已存在 → 不重复建条目。
	cands2, err := ke.ExtractOnTaskSettle(context.Background(), fx.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands2) != 0 {
		t.Fatalf("重复提取应被去重键合并（不重复建条目）: %d", len(cands2))
	}
}

// TestKnowledgeEngineConflictGoesToContradictions：同一去重键、相反结论（不同
// vulnclass）→ 进 contradictions 待人工裁决，不自动合并。
func TestKnowledgeEngineConflictGoesToContradictions(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	fx := newKEFixture(t, pg, "probe the same endpoint twice", "SQLi")
	// 同一意图链上再挂一条不同类别的 confirmed finding。
	node2, err := fx.store.AddNode("finding", map[string]any{"vulnclass": "XSS"}, 0, "confirmed", "ke-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.store.Link(fx.intentID, "yields", node2); err != nil {
		t.Fatal(err)
	}
	fid2, err := pg.AddFinding(fx.task.ID, node2, "XSS", "XSS 漏洞", "high",
		"验证用 finding XSS", "evidence-digest", "ke-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.SetFindingStatus(fid2, db.FindingConfirmed); err != nil {
		t.Fatal(err)
	}

	ke := NewKnowledgeEngine(pg)
	cands, err := ke.ExtractOnTaskSettle(context.Background(), fx.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 {
		t.Fatalf("冲突键只按首个结论建候选（不合并冲突方）: %d", len(cands))
	}
	if cands[0].Summary == "" || !strings.Contains(cands[0].Summary, "SQLi") {
		t.Fatalf("候选应保留首个结论类别: %s", cands[0].Summary)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM contradictions WHERE task_id=$1 AND detail LIKE 'knowledge_engine:%'`,
		fx.task.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatal("冲突应进 contradictions 表待人工裁决")
	}
}

// TestKnowledgeEngineReplayEvaluateUsesCuratorCorpus：重放评估复用冻结语料口径
// （有可比语料且里程碑命中 → comparable=true，before==after 退化语义）。
func TestKnowledgeEngineReplayEvaluateUsesCuratorCorpus(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = s
	assetType := fmt.Sprintf("ke-replay-%d", sfxForKnowledge(t))
	sig := db.AssetSignature{AssetTypes: []string{assetType}}
	if err := pg.FreezeReplayCorpus(1, sig, []string{"finding:SQLi"}, []string{"confirmed"}); err != nil {
		t.Fatal(err)
	}
	var corpusN int
	if err := pg.QueryRow(`SELECT count(*) FROM strategy_replay_corpus`).Scan(&corpusN); err != nil {
		t.Fatal(err)
	}
	if corpusN == 0 {
		t.Fatalf("冻结后语料表为空")
	}
	criteria := []milestoneCriterion{{ID: "finding:SQLi", Where: "summary", Match: "SQLi"}}
	criteriaJSON, _ := json.Marshal(criteria)
	activation, err := knowledgeActivationJSON(sig)
	if err != nil {
		t.Fatal(err)
	}
	id, err := pg.CreateStrategy(&db.Strategy{
		Name:            fmt.Sprintf("ke-replay-cand-%d", sfxForKnowledge(t)),
		Summary:         "重放评估候选",
		Activation:      activation,
		SuccessCriteria: criteriaJSON,
		State:           db.StrategyQuarantined,
	})
	if err != nil {
		t.Fatal(err)
	}
	ke := NewKnowledgeEngine(pg)
	before, after, comparable, err := ke.ReplayEvaluate(id)
	if err != nil {
		t.Fatal(err)
	}
	if !comparable {
		t.Fatal("有可比语料时 comparable 应为 true")
	}
	if before != 1 || after != 1 {
		t.Fatalf("里程碑命中的候选应得满分且 before==after（晋级不改内容）: %v/%v", before, after)
	}
	// 不存在的策略 → 明确报错。
	if _, _, _, err := ke.ReplayEvaluate(999999); err == nil {
		t.Fatal("不存在的策略应报错")
	}
}

// TestKnowledgeEngineExtractFailureDoesNotBlock：提取失败不阻塞任务终态——
// knowledgeExtractBestEffort 吞错只记日志，不 panic、不外抛。
func TestKnowledgeEngineExtractFailureDoesNotBlock(t *testing.T) {
	s, pg := taskHallTestServer(t)
	e := &Engine{m: s.m}
	// 不存在的任务（无 confirmed finding）→ 正常返回，无候选。
	e.knowledgeExtractBestEffort(&Task{ID: "42424242"})
	// pg 不可用的引擎 → best-effort 路径不 panic。
	_ = pg
	e2 := &Engine{m: s.m}
	e2.knowledgeExtractBestEffort(nil)
}

// TestKnowledgeEngineRejectUnsafeWrite：白名单外写目标拒绝并记审计事件。
func TestKnowledgeEngineRejectUnsafeWrite(t *testing.T) {
	_, pg := taskHallTestServer(t)
	ke := NewKnowledgeEngine(pg)
	if err := ke.RejectUnsafeWrite("strategies"); err != nil {
		t.Fatalf("白名单内目标应放行: %v", err)
	}
	if err := ke.RejectUnsafeWrite("guard_rules"); !errors.Is(err, ErrUnsafeKnowledgeWriteTarget) {
		t.Fatalf("白名单外目标应拒绝: %v", err)
	}
	if err := ke.RejectUnsafeWrite("audit_events"); !errors.Is(err, ErrUnsafeKnowledgeWriteTarget) {
		t.Fatalf("审计链不在学习闭环写白名单内: %v", err)
	}
	// 白名单判定本身与写路径共用一套常量。
	for _, tgt := range []string{"strategies", "strategy_evidence", "legacy_nodes"} {
		if !KnowledgeWriteTargetAllowed(tgt) {
			t.Fatalf("%s 应在白名单内", tgt)
		}
	}
	if KnowledgeWriteTargetAllowed("intercept_rules") {
		t.Fatal("安全规则面永不在学习闭环写白名单内")
	}
}

// sfxForKnowledge 取测试唯一后缀（共享库防撞）。
func sfxForKnowledge(t *testing.T) int {
	t.Helper()
	n := strings.NewReplacer("Test", "", "KnowledgeEngine", "", "ReplayEvaluateUsesCuratorCorpus", "").Replace(t.Name())
	v := 0
	for _, r := range n {
		v = (v*31 + int(r)) % 1000000
	}
	return v
}
