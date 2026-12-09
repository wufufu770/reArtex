package evolution

import (
	"fmt"
)

// ccpanels（卡 CRSI-26：8.2 Control Center 增加 CRSI 区域）。
//
// 卡面对账（现状盘点）：Control Center 后端在册（server/control_center_api.go
// ccDataSource/ccAutoProfileDTO/buildControlCenterSummary 模式，AUTO-44 生产增
// 量）；七卡片数据源全部已落各 CRSI 合同面（CRSI-16 状态七值/CRSI-04 SIM 体/
// CRSI-09 manifest/CRSI-13 outcome/CRSI-18 transfer/CRSI-22 canary/CRSI-23 回
// 滚事件）。本卡落七面板装配合同面+交互语义（卡面尾段逐字机器面）：「常规 CRSI
// 演化不需要人工逐条批准；界面主要用于观察、停止失控演化和审计。真正删除操作
// 仍走 DeleteApproval」。control_center_api.go 的 reader 接线是宿主编排面随
// CRSI-30/31（差异登记，同 CRSI-25 API 接线口径）。

// IncumbentPanel 卡面卡①「当前 incumbent」：harness SHA、policy model/
// version、当前 contract version、发布时间。
type IncumbentPanel struct {
	HarnessSHA      string `json:"harness_sha"`
	PolicyModel     string `json:"policy_model"`     // 含 version（policy model/version）
	ContractVersion string `json:"contract_version"` // 当前 contract version
	PublishedAt     string `json:"published_at"`     // 发布时间
}

// RunPanel 卡面卡②「当前 CRSI Run」：源/目标模型、任务域、轮次、预算、候选
// 数、当前阶段。
type RunPanel struct {
	RunKey         string `json:"run_key"`
	SourceModel    string `json:"source_model"`
	TargetModel    string `json:"target_model"`
	TaskDomain     string `json:"task_domain"`
	RoundNo        int    `json:"round"`
	Budget         int    `json:"budget"`
	CandidateCount int    `json:"candidate_count"`
	Stage          string `json:"stage"` // 当前阶段=RunStatus 七值（CRSI-16）
}

// ProblemExplorerPanel 卡面卡③「SIM Problem Explorer」：根因、重复出现频率、
// 组件、关联 task class、上次结果。
type ProblemExplorerPanel struct {
	ProblemKey  string           `json:"problem_key"`
	RootCause   string           `json:"root_cause"`   // 根因
	RepeatCount int              `json:"repeat_count"` // 重复出现频率（=该 root-cause attempts 数）
	Components  []string         `json:"components"`   // 组件（attempts ChangedComponents 并集）
	TaskClass   string           `json:"task_class"`   // 关联 task class（SIMProblem.TaskDistribution）
	LastResult  SIMAttemptStatus `json:"last_result"`  // 上次结果（最近 attempt 状态）
}

// AssembleProblemExplorer 从 SIM 体装配卡③（确定性：频率=attempts 全量计数
// 不截断；组件=并集去重保序；上次结果=最近一条 attempt 状态）。
func AssembleProblemExplorer(p SIMProblem, attempts []SIMAttempt) ProblemExplorerPanel {
	comps := []string{}
	for _, a := range attempts {
		comps = append(comps, a.ChangedComponents...)
	}
	var last SIMAttemptStatus
	if len(attempts) > 0 {
		last = attempts[len(attempts)-1].DeployState
	}
	return ProblemExplorerPanel{
		ProblemKey:  p.ProblemKey,
		RootCause:   p.RootCause,
		RepeatCount: len(attempts),
		Components:  dedupPreserve(comps),
		TaskClass:   p.TaskDistribution,
		LastResult:  last,
	}
}

// AttemptTimelineEntry 卡面卡④「Attempt Timeline」：每次候选改动、预测、
// fixed/missed/regressed、成本、selector 理由。
type AttemptTimelineEntry struct {
	Commit         string   `json:"commit"`    // 候选最终 commit（attempt 标识）
	Changes        []string `json:"changes"`   // 候选改动（组件面）
	Predicted      []string `json:"predicted"` // 预测
	Fixed          []string `json:"fixed"`
	Missed         []string `json:"missed"`
	Regressed      []string `json:"regressed"`
	CostTokens     int64    `json:"cost_tokens"`     // 成本（tokens）
	CostUSD        float64  `json:"cost_usd"`        // 成本（USD）
	SelectorReason string   `json:"selector_reason"` // selector 理由
}

// AssembleAttemptTimeline 从 attempt 实测体装配卡④（一项一条，保序）。
func AssembleAttemptTimeline(attempts []SIMAttempt) []AttemptTimelineEntry {
	out := make([]AttemptTimelineEntry, 0, len(attempts))
	for _, a := range attempts {
		out = append(out, AttemptTimelineEntry{
			Commit:         a.FinalCommit,
			Changes:        a.ChangedComponents,
			Predicted:      a.Outcome.Predicted,
			Fixed:          a.Outcome.Fixed,
			Missed:         a.Outcome.Missed,
			Regressed:      a.Outcome.Regressed,
			CostTokens:     a.Cost.Tokens,
			CostUSD:        a.Cost.ModelCostUSD,
			SelectorReason: a.SelectorReason,
		})
	}
	return out
}

// CandidateDiffPanel 卡面卡⑤「Candidate Diff」：工作区 diff、manifest、测试
// 报告、删除清单。
type CandidateDiffPanel struct {
	WorkdirDiff string   `json:"workdir_diff"` // 工作区 diff
	ManifestRef string   `json:"manifest_ref"` // manifest 引用（CandidateManifest 装载锚）
	TestReport  string   `json:"test_report"`  // 测试报告
	DeleteList  []string `json:"delete_list"`  // 删除清单——真正删除仍走 DeleteApproval
}

// TransferMatrixPanel 卡面卡⑥「Transfer Matrix」：同一个 harness 在旧模型/新
// 模型、旧任务分布/新任务分布的分层评测。
type TransferMatrixPanel struct {
	HarnessSHA string         `json:"harness_sha"`
	Rows       []TransferCell `json:"rows"`
}

// TransferCell 是矩阵一格（分层评测对照）。
type TransferCell struct {
	FromEnv   string  `json:"from_env"` // 旧模型/旧任务分布
	ToEnv     string  `json:"to_env"`   // 新模型/新任务分布
	Baseline  float64 `json:"baseline"`
	Candidate float64 `json:"candidate"`
	Verdict   string  `json:"verdict"` // compatible / regressed
}

// AssembleTransferMatrix 从 ModelTransferRecord 对照装配卡⑥（CompareModelTransfer
// minRetain 由宿主载明）。
func AssembleTransferMatrix(harnessSHA string, records []ModelTransferRecord, minRetain float64) TransferMatrixPanel {
	rows := make([]TransferCell, 0, len(records))
	for _, r := range records {
		v := CompareModelTransfer(r, minRetain)
		verdict := "compatible"
		if !v.Compatible {
			verdict = "regressed"
		}
		rows = append(rows, TransferCell{
			FromEnv: r.BaselineModel, ToEnv: r.CandidateModel,
			Baseline: r.BaselineScore, Candidate: r.CandidateScore, Verdict: verdict,
		})
	}
	return TransferMatrixPanel{HarnessSHA: harnessSHA, Rows: rows}
}

// CanaryRollbackPanel 卡面卡⑦「Canary / Rollback」：样本数、置信区间、分层
// 表现、自动回滚事件。
type CanaryRollbackPanel struct {
	Samples        int             `json:"samples"`        // 样本数（分层合计）
	ConfidenceLow  float64         `json:"confidence_low"` // 置信区间
	ConfidenceHigh float64         `json:"confidence_high"`
	Strata         []CanaryStratum `json:"strata"`          // 分层表现
	RollbackEvents []RollbackEvent `json:"rollback_events"` // 自动回滚事件
}

// AssembleCanaryRollback 从分层统计+回滚事件史装配卡⑦（Wilson 近似 95% 区间：
// p̂±1.96√(p̂(1−p̂)/n)；n=0 区间 [0,1]——显示面不虚构精度）。
func AssembleCanaryRollback(strata []CanaryStratum, events []RollbackEvent) CanaryRollbackPanel {
	total, succ := 0, 0
	for _, s := range strata {
		total += s.Samples
		succ += s.Successes
	}
	lo, hi := 0.0, 1.0
	if total > 0 {
		p := float64(succ) / float64(total)
		d := 1.96 * sqrtApprox(p*(1-p)/float64(total))
		lo, hi = p-d, p+d
		if lo < 0 {
			lo = 0
		}
		if hi > 1 {
			hi = 1
		}
	}
	return CanaryRollbackPanel{
		Samples: total, ConfidenceLow: lo, ConfidenceHigh: hi,
		Strata: strata, RollbackEvents: events,
	}
}

// sqrtApprox 开方（显示面低精度足够；不引 math 依赖保持自足）。
func sqrtApprox(x float64) float64 {
	if x <= 0 {
		return 0
	}
	g := x
	for i := 0; i < 32; i++ {
		g = 0.5 * (g + x/g)
	}
	return g
}

// CCRSISection 是 Control Center CRSI 区整面（七卡聚合）。
type CCRSISection struct {
	Incumbent   IncumbentPanel         `json:"incumbent"`
	Run         RunPanel               `json:"run"`
	Problems    []ProblemExplorerPanel `json:"problems"`
	Timeline    []AttemptTimelineEntry `json:"timeline"`
	Candidate   CandidateDiffPanel     `json:"candidate"`
	Transfer    TransferMatrixPanel    `json:"transfer"`
	Canary      CanaryRollbackPanel    `json:"canary"`
	Interaction CCRSIInteraction       `json:"interaction"`
}

// CCRSIInteraction 卡面尾段逐字语义。
type CCRSIInteraction struct {
	RoutineApprovalNotRequired bool `json:"routine_approval_not_required"` // 常规演化不需人工逐条批准
	ObserveStopAuditOnly       bool `json:"observe_stop_audit_only"`       // 界面用于观察/停止失控演化/审计
	DeleteRequiresApproval     bool `json:"delete_requires_approval"`      // 真正删除仍走 DeleteApproval
}

// CCRSIInteractionOf 卡面尾段语义常量面（三旗恒定）。
func CCRSIInteractionOf() CCRSIInteraction {
	return CCRSIInteraction{
		RoutineApprovalNotRequired: true,
		ObserveStopAuditOnly:       true,
		DeleteRequiresApproval:     true, // hardboundary.go「删除审批是唯一必须人工确认的执行动作」同源
	}
}

// ValidateCCRSISection 整面闸：阶段七值在册；删除清单非空时 DeleteRequires-
// Approval 必真（真正删除走 DeleteApproval）；交互三旗形态固定。
func ValidateCCRSISection(s CCRSISection) error {
	if !KnownRunStatus(s.Run.Stage) {
		return fmt.Errorf("run 阶段 %q 不在七值", s.Run.Stage)
	}
	if s.Run.RoundNo < 0 || s.Run.Budget < 0 || s.Run.CandidateCount < 0 {
		return fmt.Errorf("run 计数面不得为负")
	}
	if len(s.Candidate.DeleteList) > 0 && !s.Interaction.DeleteRequiresApproval {
		return fmt.Errorf("删除清单非空必须走删除审批（DeleteApproval；真正删除操作仍走 DeleteApproval）")
	}
	want := CCRSIInteractionOf()
	if s.Interaction != want {
		return fmt.Errorf("交互语义三旗固定形态漂移: %+v", s.Interaction)
	}
	return nil
}

// CCPanelsSelfCheck 机器自检：七面板装配面+交互三旗+删除审批闸+阶段七值。
func CCPanelsSelfCheck() error {
	// 卡③：频率=attempts 全量；组件并集；上次结果。
	p := SIMProblem{ProblemKey: "pk-1", RootCause: "上下文摘要丢失证据", TaskDistribution: "long_context"}
	attempts := []SIMAttempt{
		{FinalCommit: "c-1", ChangedComponents: []string{"server/context.go"}, DeployState: SIMAttemptDeployed, Outcome: SIMAttemptOutcome{Predicted: []string{"t-1"}, Fixed: []string{"t-1"}}},
		{FinalCommit: "c-2", ChangedComponents: []string{"agent/prompt.go", "server/context.go"}, DeployState: SIMAttemptRejected, SelectorReason: "噪声带内持平"},
	}
	ex := AssembleProblemExplorer(p, attempts)
	if ex.RepeatCount != 2 || len(ex.Components) != 2 || ex.LastResult != SIMAttemptRejected {
		return fmt.Errorf("卡③装配面失效: %+v", ex)
	}
	// 卡④：两项两 entry，selector 理由随行。
	tl := AssembleAttemptTimeline(attempts)
	if len(tl) != 2 || tl[1].SelectorReason != "噪声带内持平" {
		return fmt.Errorf("卡④装配面失效: %+v", tl)
	}
	// 卡⑥：verdict 翻译。
	tr := AssembleTransferMatrix("h-1", []ModelTransferRecord{
		{BaselineModel: "glm:m1", CandidateModel: "glm:m2", BaselineScore: 0.8, CandidateScore: 0.76},
		{BaselineModel: "glm:m1", CandidateModel: "glm:m3", BaselineScore: 0.8, CandidateScore: 0.6},
	}, 0.9)
	if len(tr.Rows) != 2 || tr.Rows[0].Verdict != "compatible" || tr.Rows[1].Verdict != "regressed" {
		return fmt.Errorf("卡⑥装配面失效: %+v", tr)
	}
	// 卡⑦：样本合计+区间收缩。
	cr := AssembleCanaryRollback([]CanaryStratum{{Samples: 100, Successes: 90}, {Samples: 100, Successes: 95}}, []RollbackEvent{{RunKey: "r-1", AttemptKey: "a-9", Reason: "canary 败", AuditRef: "ar-1"}})
	if cr.Samples != 200 || cr.ConfidenceLow >= cr.ConfidenceHigh || len(cr.RollbackEvents) != 1 {
		return fmt.Errorf("卡⑦装配面失效: %+v", cr)
	}
	// 交互三旗+删除审批闸。
	sec := CCRSISection{
		Run:         RunPanel{Stage: RunSelecting},
		Candidate:   CandidateDiffPanel{DeleteList: []string{"prompts/old.md"}},
		Interaction: CCRSIInteractionOf(),
	}
	if err := ValidateCCRSISection(sec); err != nil {
		return fmt.Errorf("合法整面应过: %v", err)
	}
	bad := sec
	bad.Interaction.DeleteRequiresApproval = false
	if err := ValidateCCRSISection(bad); err == nil {
		return fmt.Errorf("删除清单非空不得免审批（真正删除走 DeleteApproval）")
	}
	if !CCRSIInteractionOf().RoutineApprovalNotRequired || !CCRSIInteractionOf().ObserveStopAuditOnly {
		return fmt.Errorf("常规演化不需逐条批准/界面观察·停止·审计语义漂移")
	}
	return nil
}
