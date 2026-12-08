package evolution

import (
	"testing"
)

// loadFixtures 构造三 problem（两相关一无关）+多 attempts。
func loadFixtures() ([]SIMProblem, map[string][]SIMAttempt) {
	p1 := SIMProblem{ProblemKey: "pk-1", Title: "收尾重复调用", RootCause: "r1", Category: "efficiency",
		FirstSeenRound: 1, TaskDistribution: "web", ModelsSeen: []string{"m1", "m2"}, Status: SIMProblemOpen}
	p2 := SIMProblem{ProblemKey: "pk-2", Title: "上下文挤占", RootCause: "r2", Category: "efficiency",
		FirstSeenRound: 2, TaskDistribution: "web", ModelsSeen: []string{"m1"}, Status: SIMProblemOpen}
	pIrrel := SIMProblem{ProblemKey: "pk-x", Title: "云上问题", RootCause: "rx", Category: "c",
		FirstSeenRound: 1, TaskDistribution: "cloud", ModelsSeen: []string{"m9"}, Status: SIMProblemOpen}
	byMap := map[string][]SIMAttempt{
		"pk-1": {
			{RunKey: "run-1", HarnessSHA: "h0", ProblemKey: "pk-1", Rationale: "减少收尾调用", ChangedComponents: []string{string(ComponentPrompt)}, DeployState: SIMAttemptRejected, SelectorReason: "噪声带内"},
			{RunKey: "run-1", HarnessSHA: "h0", ProblemKey: "pk-1", Rationale: "换停止条件", ChangedComponents: []string{string(ComponentPrompt)}, DeployState: SIMAttemptRollback, RollbackReason: "holdout 回退"},
		},
		"pk-2": {
			{RunKey: "run-2", HarnessSHA: "h0", ProblemKey: "pk-2", Rationale: "压缩策略", ChangedComponents: []string{string(ComponentContext)}, DeployState: SIMAttemptDeployed},
		},
	}
	return []SIMProblem{p1, p2, pIrrel}, byMap
}

// TestRetrievalConditionedLoading 钉住卡面：只装载相关条目（无关不进 prompt）；
// 同一 root-cause 全部 attempts 完整一起加载（不能只取最新一条）；模型维过滤。
func TestRetrievalConditionedLoading(t *testing.T) {
	problems, byMap := loadFixtures()
	q := MemoryQuery{TaskClass: "web", PolicyModel: "m1"}

	views := SelectRelevantProblems(problems, byMap, q)
	if len(views) != 2 {
		t.Fatalf("应只装载两相关条目: %d", len(views))
	}
	for _, v := range views {
		if v.Problem.ProblemKey == "pk-x" {
			t.Fatalf("无关条目不得进 prompt")
		}
	}
	if len(views[0].Attempts) != 2 || len(views[1].Attempts) != 1 {
		t.Fatalf("attempts 应完整一起加载: %+v", views)
	}

	// 模型维过滤：m2 只命中 pk-1。
	narrow := SelectRelevantProblems(problems, byMap, MemoryQuery{TaskClass: "web", PolicyModel: "m2"})
	if len(narrow) != 1 || narrow[0].Problem.ProblemKey != "pk-1" {
		t.Fatalf("模型过滤应只留 pk-1: %+v", narrow)
	}

	// 空查询=不过滤（全量三件）。
	all := SelectRelevantProblems(problems, byMap, MemoryQuery{})
	if len(all) != 3 {
		t.Fatalf("空查询应全量装载: %d", len(all))
	}
}

// TestFailedDirectionsAndUntried 钉住两个注入面：失败方向摘要只收
// rejected/rolled_back 且带原因去重；未尝试组件=开放范围−已试。
func TestFailedDirectionsAndUntried(t *testing.T) {
	problems, byMap := loadFixtures()
	views := SelectRelevantProblems(problems, byMap, MemoryQuery{TaskClass: "web", PolicyModel: "m1"})

	sum := FailedDirectionSummary(views)
	if len(sum) != 2 {
		t.Fatalf("失败方向应两条（rejected+rolled_back）: %v", sum)
	}
	for _, d := range sum {
		if d == "压缩策略" {
			t.Fatalf("deployed 尝试不得进失败方向摘要")
		}
	}

	untried := UntriedComponents(views)
	if len(untried) != len(OpenScopes)-2 { // 已试 prompt+context
		t.Fatalf("未尝试应=12−已试两项: %d vs %d", len(untried), len(OpenScopes)-2)
	}
	for _, c := range untried {
		if c == string(ComponentPrompt) || c == string(ComponentContext) {
			t.Fatalf("已试组件不得进未尝试清单")
		}
	}
	if !KnownComponent(CrsiComponent(untried[0])) {
		t.Fatalf("未尝试清单应是开放范围组件名")
	}
}

// TestFullLineageQuery 钉住 selector 完整 lineage 面：直接边+间接闭包+无关边
// 不混入；selector 拿到的是完整链不是检索摘要。
func TestFullLineageQuery(t *testing.T) {
	edges := []LineageEdge{
		{FromRunKey: "run-a", ToRunKey: "run-b", Relation: "transfer"},
		{FromRunKey: "run-b", ToRunKey: "run-c", Relation: "transfer"},
		{FromRunKey: "run-x", ToRunKey: "run-y", Relation: "derived"},
	}
	got := FullLineageFor(edges, "run-a")
	if len(got) != 2 {
		t.Fatalf("a 的闭包应含 a→b 与 b→c（间接）: %+v", got)
	}
	directOnly := FullLineageFor(edges, "run-y")
	if len(directOnly) != 1 || directOnly[0].FromRunKey != "run-x" {
		t.Fatalf("y 只有一条直接边: %+v", directOnly)
	}
	if got := FullLineageFor(edges, "run-nobody"); len(got) != 0 {
		t.Fatalf("无关 run 应空: %+v", got)
	}
}

// TestHistoryLossAuditMonitoring 钉住对照监测：检索丢的条目可见（含带
// attempts 的关键历史丢失）——full-history vs retrieval-conditioned。
func TestHistoryLossAuditMonitoring(t *testing.T) {
	problems, byMap := loadFixtures()
	views := SelectRelevantProblems(problems, byMap, MemoryQuery{TaskClass: "web", PolicyModel: "m1"})

	audit := AuditHistoryLoss(problems, views, byMap)
	if len(audit.Missing) != 1 || audit.Missing[0] != "pk-x" {
		t.Fatalf("loss audit 应只报无关条目: %+v", audit)
	}

	// 模拟检索条件过窄丢掉带 attempts 的关键历史 → audit 必须可见。
	narrow := SelectRelevantProblems(problems, byMap, MemoryQuery{TaskClass: "web", PolicyModel: "m2"})
	audit2 := AuditHistoryLoss(problems, narrow, byMap)
	if len(audit2.MissingWithAttempts) != 1 || audit2.MissingWithAttempts[0] != "pk-2" {
		t.Fatalf("关键历史（带 attempts）丢失必须被监测到: %+v", audit2)
	}

	if err := MemoryLoadSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
