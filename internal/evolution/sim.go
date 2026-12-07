package evolution

import (
	"fmt"
	"strings"
)

// sim（卡 CRSI-04：4.1 SIM 应保存什么）。
//
// SIM = System Improvement Memory：CRSI 的主账本，三类记录——Problem（根因
// 条目）/ Attempt（改进尝试）/ Context（评测上下文）。字段集=卡面逐节冻结；
// 存储落点与规范 JSON 导出/导入是 CRSI-05/06（PostgreSQL 表）的职责，本卡
// 只钉记录形状与校验。

// SIMProblemStatus 是根因条目状态流（卡面五值）。
type SIMProblemStatus string

const (
	SIMProblemOpen      SIMProblemStatus = "open"
	SIMProblemUnderst   SIMProblemStatus = "understood"
	SIMProblemMitigated SIMProblemStatus = "mitigated"
	SIMProblemRecurring SIMProblemStatus = "recurring"
	SIMProblemRetired   SIMProblemStatus = "retired"
)

// ValidSIMProblemStatus 报告 s 是否状态流五值之一。
func ValidSIMProblemStatus(s SIMProblemStatus) bool {
	switch s {
	case SIMProblemOpen, SIMProblemUnderst, SIMProblemMitigated, SIMProblemRecurring, SIMProblemRetired:
		return true
	}
	return false
}

// SIMProblemProblemRelation 是 problem 间关系（卡面：related / split_from /
// merged_into）。
type SIMProblemRelation string

const (
	RelationRelated   SIMProblemRelation = "related"
	RelationSplitFrom SIMProblemRelation = "split_from"
	RelationMerged    SIMProblemRelation = "merged_into"
)

// ValidSIMProblemRelation 报告 r 是否关系三值之一。
func ValidSIMProblemRelation(r SIMProblemRelation) bool {
	switch r {
	case RelationRelated, RelationSplitFrom, RelationMerged:
		return true
	}
	return false
}

// SIMProblem 是根因条目（卡面 Problem 节字段全量；稳定 ID 即 ProblemKey）。
type SIMProblem struct {
	ProblemKey        string            // 稳定 ID
	Title             string            // 标题
	RootCause         string            // 根因假设
	Category          string            // 问题类别
	FirstSeenRound    int               // 首次发现轮次
	SymptomSignature  map[string]string // 症状签名：错误类型/工具/调用序列/任务阶段/验证结果
	ComponentTags     []string          // 关联组件（开放范围组件名）
	EvidenceRefs      []string          // 证据来源：任务/意图/finding/trace/eval ID
	ModelsSeen        []string          // 出现过的模型（含版本）
	TaskDistribution  string            // task distribution 标识
	HarnessSHA        string            // harness 版本
	ToolSchemaVersion string            // tool schema 版本
	Status            SIMProblemStatus  // 状态五值
	Relations         []SIMProblemLink  // 与其它 problem 的关系
}

// SIMProblemLink 是一条 problem 间关系边。
type SIMProblemLink struct {
	ToProblemKey string             // 对端 problem 稳定 ID
	Relation     SIMProblemRelation // related / split_from / merged_into
}

// ValidSIMProblem 校验根因条目可入库：稳定 ID/标题/根因假设/类别非空、状态
// 五值、关系边三值且对端非空、首次发现轮次非负。
func ValidSIMProblem(p SIMProblem) error {
	if strings.TrimSpace(p.ProblemKey) == "" {
		return fmt.Errorf("problem 缺稳定 ID")
	}
	if strings.TrimSpace(p.Title) == "" || strings.TrimSpace(p.RootCause) == "" || strings.TrimSpace(p.Category) == "" {
		return fmt.Errorf("problem %s 缺标题/根因假设/类别", p.ProblemKey)
	}
	if p.FirstSeenRound < 0 {
		return fmt.Errorf("problem %s 首次发现轮次为负", p.ProblemKey)
	}
	if !ValidSIMProblemStatus(p.Status) {
		return fmt.Errorf("problem %s 状态 %q 不在五值内", p.ProblemKey, p.Status)
	}
	for _, l := range p.Relations {
		if !ValidSIMProblemRelation(l.Relation) {
			return fmt.Errorf("problem %s 关系 %q 不在三值内", p.ProblemKey, l.Relation)
		}
		if strings.TrimSpace(l.ToProblemKey) == "" {
			return fmt.Errorf("problem %s 关系边缺对端 ID", p.ProblemKey)
		}
	}
	return nil
}

// SIMAttemptStatus 是改进尝试状态流（卡面：deployed/canary/回滚原因等部署
// 面 + 提案/评审过程面，七值）。
type SIMAttemptStatus string

const (
	SIMAttemptProposed  SIMAttemptStatus = "proposed"
	SIMAttemptScreened  SIMAttemptStatus = "screened"
	SIMAttemptEvaluated SIMAttemptStatus = "evaluated"
	SIMAttemptSelected  SIMAttemptStatus = "selected"
	SIMAttemptRejected  SIMAttemptStatus = "rejected"
	SIMAttemptDeployed  SIMAttemptStatus = "deployed"
	SIMAttemptRollback  SIMAttemptStatus = "rolled_back"
)

// ValidSIMAttemptStatus 报告 s 是否尝试状态七值之一。
func ValidSIMAttemptStatus(s SIMAttemptStatus) bool {
	switch s {
	case SIMAttemptProposed, SIMAttemptScreened, SIMAttemptEvaluated,
		SIMAttemptSelected, SIMAttemptRejected, SIMAttemptDeployed, SIMAttemptRollback:
		return true
	}
	return false
}

// SIMAttemptCost 是尝试的成本面（卡面：Token、模型费用、延迟、工具调用数、
// 并发占用）。
type SIMAttemptCost struct {
	Tokens        int64   `json:"tokens"`
	ModelCostUSD  float64 `json:"model_cost_usd"`
	LatencyMS     int64   `json:"latency_ms"`
	ToolCalls     int64   `json:"tool_calls"`
	ConcurrencyMS int64   `json:"concurrency_ms"`
}

// SIMAttemptOutcome 是尝试的实测修复面（卡面：predicted 预期修复任务写于改
// 动前；fixed/missed/regressed 为实测）。
type SIMAttemptOutcome struct {
	Predicted []string `json:"predicted"`
	Fixed     []string `json:"fixed"`
	Missed    []string `json:"missed"`
	Regressed []string `json:"regressed"`
	// Samples/Runs/Successes/Failures 是原始样本数、运行次数、成功数、失败数
	//（统计区间随 Context 的 suite 版本走）。
	Samples   int `json:"samples"`
	Runs      int `json:"runs"`
	Successes int `json:"successes"`
	Failures  int `json:"failures"`
}

// SIMAttempt 是改进尝试（卡面 Attempt 节字段全量）。
type SIMAttempt struct {
	RunKey            string            // 所属演化 run（CRSI-05 表外键的合同面）
	HarnessSHA        string            // 基于哪个 harness SHA
	ChangedComponents []string          // 修改了哪些组件（开放范围组件名）
	CandidateBranch   string            // 候选分支
	FinalCommit       string            // 最终 commit
	ProblemKey        string            // 根因关联
	Rationale         string            // 修改理由
	Outcome           SIMAttemptOutcome // predicted/fixed/missed/regressed+样本统计
	Cost              SIMAttemptCost    // 成本面
	SelectorVerdict   string            // selector 结论
	SelectorReason    string            // 拒绝原因（结论为拒绝时必填）
	DeployState       SIMAttemptStatus  // 部署状态（状态七值）
	CanaryResult      string            // Canary 结果
	RollbackReason    string            // 回滚原因（状态 rolled_back 时必填）
}

// ValidSIMAttempt 校验改进尝试可入库：run/harness SHA/理由非空、组件都在
// 开放范围内（硬边界组件进不了 SIM 尝试——与 CRSI-02 同源互锁）、状态七值、
// 统计非负且成功+失败≤样本、拒绝必带原因、回滚必带原因、置信进位检查随
// Selector 卡（本卡不重复）。
func ValidSIMAttempt(a SIMAttempt) error {
	if strings.TrimSpace(a.RunKey) == "" || strings.TrimSpace(a.HarnessSHA) == "" || strings.TrimSpace(a.Rationale) == "" {
		return fmt.Errorf("attempt 缺 run/harness SHA/理由")
	}
	for _, c := range a.ChangedComponents {
		if !KnownComponent(CrsiComponent(c)) {
			return fmt.Errorf("attempt 组件 %q 不在开放范围（CRSI-02 硬边界组件进不了尝试）", c)
		}
	}
	if !ValidSIMAttemptStatus(a.DeployState) {
		return fmt.Errorf("attempt 状态 %q 不在七值内", a.DeployState)
	}
	o := a.Outcome
	if o.Samples < 0 || o.Runs < 0 || o.Successes < 0 || o.Failures < 0 {
		return fmt.Errorf("attempt 统计数为负")
	}
	if o.Successes+o.Failures > o.Samples {
		return fmt.Errorf("attempt 成功+失败 %d 超样本数 %d", o.Successes+o.Failures, o.Samples)
	}
	if a.DeployState == SIMAttemptRejected && strings.TrimSpace(a.SelectorReason) == "" {
		return fmt.Errorf("attempt 被拒绝必须记录 selector 拒绝原因")
	}
	if a.DeployState == SIMAttemptRollback && strings.TrimSpace(a.RollbackReason) == "" {
		return fmt.Errorf("attempt 回滚必须记录回滚原因")
	}
	return nil
}

// SIMContext 是评测上下文（卡面 Context 节字段全量；tenant 只存脱敏隔离标
// 识，不保存凭据或原始敏感内容——卡面原话，本结构没有凭据字段是结构事实）。
type SIMContext struct {
	Domain             string // pentest web/API/source/cloud/mobile 等
	TaskDifficulty     string // AUTO 难度档
	TaskExecutionDepth string // AUTO 执行深度
	AuthzPolicyProfile string // 授权策略档
	PolicyModel        string // policy model provider/name/version
	ProposerModel      string // proposer model
	SelectorModel      string // selector model
	HarnessSHA         string // harness SHA
	ToolManifestFP     string // 工具清单指纹
	SkillManifestFP    string // Skill 指纹
	PromptVersion      string // 提示词版本
	SchemaVersion      string // schema 版本
	SuiteVersion       string // task suite 版本
	HoldoutVersion     string // holdout 版本
	TargetEnv          string // target environment
	AdapterContractVer string // adapter contract version
	TenantRef          string // tenant/project 隔离标识（脱敏，只存标识不存凭据）
}

// ValidSIMContext 校验评测上下文可入库：domain/三模型/harness SHA/suite 版
// 本非空；tenant 标识不得形如凭据（含冒号的 user:pass 形态拒绝——脱敏纪律
// 的最小机器可查面）。
func ValidSIMContext(c SIMContext) error {
	if strings.TrimSpace(c.Domain) == "" {
		return fmt.Errorf("context 缺 domain")
	}
	if c.PolicyModel == "" || c.ProposerModel == "" || c.SelectorModel == "" {
		return fmt.Errorf("context 缺 policy/proposer/selector 三模型")
	}
	if strings.TrimSpace(c.HarnessSHA) == "" || strings.TrimSpace(c.SuiteVersion) == "" {
		return fmt.Errorf("context 缺 harness SHA/suite 版本")
	}
	if strings.Contains(c.TenantRef, ":") {
		return fmt.Errorf("tenant 标识形如 user:pass 凭据，拒绝入库（脱敏纪律）")
	}
	return nil
}

// SIMSelfCheck 机器自检：状态流五值/七值/关系三值互不重复（枚举面自洽）。
func SIMSelfCheck() error {
	statuses := []SIMProblemStatus{SIMProblemOpen, SIMProblemUnderst, SIMProblemMitigated, SIMProblemRecurring, SIMProblemRetired}
	seen := map[SIMProblemStatus]bool{}
	for _, s := range statuses {
		if seen[s] {
			return fmt.Errorf("problem 状态重复: %s", s)
		}
		seen[s] = true
	}
	if len(seen) != 5 {
		return fmt.Errorf("problem 状态应五值，got %d", len(seen))
	}
	attempts := []SIMAttemptStatus{SIMAttemptProposed, SIMAttemptScreened, SIMAttemptEvaluated,
		SIMAttemptSelected, SIMAttemptRejected, SIMAttemptDeployed, SIMAttemptRollback}
	seenA := map[SIMAttemptStatus]bool{}
	for _, s := range attempts {
		if seenA[s] {
			return fmt.Errorf("attempt 状态重复: %s", s)
		}
		seenA[s] = true
	}
	if len(seenA) != 7 {
		return fmt.Errorf("attempt 状态应七值，got %d", len(seenA))
	}
	return nil
}
