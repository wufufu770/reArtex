package evolution

import (
	"fmt"
	"strings"
)

// contracts（卡 CRSI-09：5.2 Proposer——从 SIM 与实时失败中提出候选）。
//
// 卡面骨架逐字落地：CandidateManifest/FileChange（json 键与卡面代码块一致）
// +ProblemDiagnosis（新诊断形状，字段与 CRSI-04 SIMProblem 卡面对齐）。本卡
// 只交付 manifest 合同面+校验闸+动态 edit budget 调节——Proposer 的编排（喂
// 输入、生成候选）是宿主层职责随 CRSI-16 主控制器卡。
//
// 卡面预算原话：「初期每个 candidate 只允许改一个组件簇；……这个预算按历
// 史归因质量、失败率、可回滚能力动态调节，而不是永远写死"每个候选只能一文
// 件"」——AdjustedEditBudget 即该动态调节的确定性面。

// ManifestContractV1 是候选 manifest 的在册合同版本（ValidCandidateManifest
// 只认这一版；升版=新常量+评审，不静默兼容）。
const ManifestContractV1 = "crsi_manifest.v1"

// FileChange.Action 三值（卡面注释逐字：create / modify / delete）。
const (
	FileActionCreate = "create"
	FileActionModify = "modify"
	FileActionDelete = "delete"
)

var fileActions = map[string]bool{
	FileActionCreate: true,
	FileActionModify: true,
	FileActionDelete: true,
}

// ProblemDiagnosis 是候选新建 problem 时的诊断（字段与 CRSI-04 SIMProblem
// 卡面对齐：标题/根因假设/类别/主组件/症状签名/首轮发现/证据引用）。
type ProblemDiagnosis struct {
	Title            string            `json:"title"`
	RootCause        string            `json:"root_cause"`
	Category         string            `json:"category"`
	PrimaryComponent string            `json:"primary_component"`
	SymptomSignature map[string]string `json:"symptom_signature,omitempty"`
	FirstSeenRound   int               `json:"first_seen_round,omitempty"`
	EvidenceRefs     []string          `json:"evidence_refs,omitempty"`
}

// FileChange（卡面代码块逐字）。
type FileChange struct {
	Path   string `json:"path"`
	Action string `json:"action"` // create / modify / delete
	SHA256 string `json:"sha256,omitempty"`
}

// CandidateManifest（卡面代码块逐字：每个候选必须携带的结构化 manifest）。
type CandidateManifest struct {
	ProblemID         string            `json:"problem_id,omitempty"`
	NewProblem        *ProblemDiagnosis `json:"new_problem,omitempty"`
	Rationale         string            `json:"rationale"`
	ChangedComponents []string          `json:"changed_components"`
	ChangedFiles      []FileChange      `json:"changed_files"`
	PredictedFixes    []string          `json:"predicted_fixes"`
	PredictedRisks    []string          `json:"predicted_risks"`
	RequiredEvals     []string          `json:"required_evals"`
	ExpectedCostDelta float64           `json:"expected_cost_delta"`
	BaseHarnessSHA    string            `json:"base_harness_sha"`
	ContractVersion   string            `json:"contract_version"`
}

// BudgetSignals 是动态 edit budget 的历史信号（卡面三因子逐条：历史归因质
// 量、失败率、可回滚能力）。比率域 0..1。
type BudgetSignals struct {
	AttributionQuality float64 // 历史归因质量（预测修复面命中率）
	FailureRate        float64 // 历史候选失败率
	RollbackCapable    bool    // 可回滚能力
}

// ProposerInputs 是 Proposer 每轮输入（卡面六项逐条 pin 成合同形状——编排
// 侧按此凑输入；本包只校验形状不生成候选）。
type ProposerInputs struct {
	IncumbentHarnessSHA  string   // ① 当前 incumbent harness SHA 和组件清单
	TraceSummaries       []string // ② 本轮失败/成功 trace 摘要+deterministic evaluator 结果
	MatchedProblems      []string // ③ 与 task class/policy model/tool contract 匹配的 SIM problem entries
	PastRejections       []string // ④ 过去被拒绝或回滚的 attempts 与理由
	LastCostDelta        float64  // ⑤ 上轮成本
	LastScore            float64  // ⑤ 上轮得分
	UnexploredComponents []string // ⑤ 没有探索过的组件
	EditBudget           int      // ⑥ 当前 evolution edit budget
	Tier0Forbidden       []string // ⑥ 明确禁止触碰的 Tier-0 清单
}

// AdjustedEditBudget 按历史信号调节基础预算（卡面动态调节的确定性面）：归
// 因差或失败多 → 收紧一档；归因好+失败低+可回滚 → 放大一档；结果永远钳在
// [1, MaxComponentsPerCandidate]——不是永远写死一文件，也不许越过硬上限。
func AdjustedEditBudget(base int, s BudgetSignals) int {
	b := base
	if s.AttributionQuality < 0.5 {
		b-- // 归因差：收紧一档
	}
	if s.FailureRate > 0.5 {
		b-- // 失败多：再收紧一档（两个坏因子叠加）
	}
	if s.FailureRate < 0.2 && s.AttributionQuality >= 0.8 && s.RollbackCapable {
		b++
	}
	if b < 1 {
		b = 1
	}
	if b > MaxComponentsPerCandidate {
		b = MaxComponentsPerCandidate
	}
	return b
}

// ValidCandidateManifest 校验候选 manifest（editBudget 是宿主按
// AdjustedEditBudget 算出的当轮预算）：
//  1. 合同版本必须是在册版（ManifestContractV1）；
//  2. ProblemID/NewProblem 二选一（与 CRSI-07 MatchDecision 同款纪律——双空
//     不知为何而改，双设不知归谁）；
//  3. 新诊断过条目校验（标题/根因/类别/主组件非空+主组件在开放范围）；
//  4. 理由与 incumbent SHA 必填（卡面输入①③——候选必须说明为什么改）；
//  5. 组件在开放范围+去重+去重后种数 ≤ editBudget（预算为了归因）；
//  6. 文件动作三值+delete 必带 SHA256（CRSI-03 删除条目必带 digest 同源）；
//  7. PredictedFixes/RequiredEvals 非空（预测修复面+评测矩阵缺一不可）。
func ValidCandidateManifest(m CandidateManifest, editBudget int) error {
	if m.ContractVersion != ManifestContractV1 {
		return fmt.Errorf("manifest 合同版本 %q 不在册（应 %s）", m.ContractVersion, ManifestContractV1)
	}
	if m.ProblemID == "" && m.NewProblem == nil {
		return fmt.Errorf("候选必须挂既有 problem 或携带新诊断（双空不知为何而改）")
	}
	if m.ProblemID != "" && m.NewProblem != nil {
		return fmt.Errorf("ProblemID 与 NewProblem 二选一（双设归因不明）")
	}
	if m.NewProblem != nil {
		d := m.NewProblem
		if strings.TrimSpace(d.Title) == "" || strings.TrimSpace(d.RootCause) == "" ||
			strings.TrimSpace(d.Category) == "" || strings.TrimSpace(d.PrimaryComponent) == "" {
			return fmt.Errorf("新诊断缺关键字段（title/root_cause/category/primary_component）")
		}
		if !KnownComponent(CrsiComponent(d.PrimaryComponent)) {
			return fmt.Errorf("新诊断主组件 %q 不在开放范围", d.PrimaryComponent)
		}
		if len(d.EvidenceRefs) == 0 {
			return fmt.Errorf("新诊断缺证据支持（没有证据支持的候选不进入评测）")
		}
		if err := ValidEvidenceRefs(d.EvidenceRefs); err != nil {
			return fmt.Errorf("新诊断证据引用不可溯: %w", err)
		}
	}
	if strings.TrimSpace(m.Rationale) == "" {
		return fmt.Errorf("候选缺理由（rationale 必填）")
	}
	if strings.TrimSpace(m.BaseHarnessSHA) == "" {
		return fmt.Errorf("候选缺 incumbent harness SHA")
	}
	if editBudget < 1 {
		return fmt.Errorf("当轮 edit budget 非法: %d", editBudget)
	}
	if len(m.ChangedComponents) == 0 {
		return fmt.Errorf("候选缺改动组件")
	}
	seen := map[string]bool{}
	for _, c := range m.ChangedComponents {
		if !KnownComponent(CrsiComponent(c)) {
			return fmt.Errorf("改动组件 %q 不在开放范围", c)
		}
		if seen[c] {
			return fmt.Errorf("改动组件重复: %s", c)
		}
		seen[c] = true
	}
	if len(seen) > editBudget {
		return fmt.Errorf("改动组件种数 %d 超当轮预算 %d（预算为了归因）", len(seen), editBudget)
	}
	if len(m.ChangedFiles) == 0 {
		return fmt.Errorf("候选缺改动文件清单")
	}
	seenPath := map[string]bool{}
	for _, f := range m.ChangedFiles {
		if strings.TrimSpace(f.Path) == "" {
			return fmt.Errorf("文件改动缺路径")
		}
		if !fileActions[f.Action] {
			return fmt.Errorf("文件动作 %q 不在三值内（create/modify/delete）", f.Action)
		}
		if f.Action == FileActionDelete && strings.TrimSpace(f.SHA256) == "" {
			return fmt.Errorf("delete 条目缺 sha256（删除必带 digest——与一次性删除审批同源）")
		}
		if seenPath[f.Path] {
			return fmt.Errorf("文件路径重复: %s", f.Path)
		}
		seenPath[f.Path] = true
	}
	if len(m.PredictedFixes) == 0 {
		return fmt.Errorf("候选缺预测修复面（predicted_fixes——归因质量的输入）")
	}
	if len(m.RequiredEvals) == 0 {
		return fmt.Errorf("候选缺必跑评测（required_evals——每个候选必须匹配评测矩阵）")
	}
	return nil
}

// ValidProposerInputs 校验 Proposer 每轮输入形状：incumbent SHA 必填；预算
// ≥1；Tier-0 禁触清单必须喂（硬边界清单永远非空——没喂等于让 proposer 盲改）。
func ValidProposerInputs(p ProposerInputs) error {
	if strings.TrimSpace(p.IncumbentHarnessSHA) == "" {
		return fmt.Errorf("Proposer 输入缺 incumbent harness SHA")
	}
	if p.EditBudget < 1 {
		return fmt.Errorf("Proposer 输入 edit budget 非法: %d", p.EditBudget)
	}
	if len(p.Tier0Forbidden) == 0 {
		return fmt.Errorf("Proposer 输入缺 Tier-0 禁触清单")
	}
	return nil
}

// ContractsSelfCheck 机器自检：动作恰三值；动态预算在极端信号下永远落在
// [1, MaxComponentsPerCandidate]；健康 manifest 夹具过闸+delete 缺 digest 被
// 拒（闸活着）；健康 Proposer 输入过闸。
func ContractsSelfCheck() error {
	if len(fileActions) != 3 || !fileActions[FileActionCreate] || !fileActions[FileActionModify] || !fileActions[FileActionDelete] {
		return fmt.Errorf("文件动作应恰 create/modify/delete 三值")
	}
	extremes := []BudgetSignals{
		{AttributionQuality: 0, FailureRate: 1, RollbackCapable: false},
		{AttributionQuality: 1, FailureRate: 0, RollbackCapable: true},
		{AttributionQuality: 0.9, FailureRate: 0.1, RollbackCapable: false},
		{AttributionQuality: 0.1, FailureRate: 0.9, RollbackCapable: true},
	}
	for _, s := range extremes {
		for _, base := range []int{0, 1, 3, 99} {
			if b := AdjustedEditBudget(base, s); b < 1 || b > MaxComponentsPerCandidate {
				return fmt.Errorf("动态预算越界: base=%d signals=%+v -> %d", base, s, b)
			}
		}
	}
	ok := CandidateManifest{
		ProblemID:         "pk-abc",
		Rationale:         "工具错误聚类指向 prompt 收尾策略",
		ChangedComponents: []string{string(ComponentPrompt)},
		ChangedFiles:      []FileChange{{Path: "prompts/finish.md", Action: FileActionModify}},
		PredictedFixes:    []string{"减少重复收尾调用"},
		RequiredEvals:     []string{"suite:core"},
		BaseHarnessSHA:    "h0",
		ContractVersion:   ManifestContractV1,
	}
	if err := ValidCandidateManifest(ok, 1); err != nil {
		return fmt.Errorf("健康 manifest 应过闸: %v", err)
	}
	bad := ok
	bad.ChangedFiles = []FileChange{{Path: "prompts/finish.md", Action: FileActionDelete}}
	if err := ValidCandidateManifest(bad, 1); err == nil {
		return fmt.Errorf("delete 缺 digest 应拒（闸失效）")
	}
	inputs := ProposerInputs{IncumbentHarnessSHA: "h0", EditBudget: 1, Tier0Forbidden: []string{"guard/"}}
	if err := ValidProposerInputs(inputs); err != nil {
		return fmt.Errorf("健康 Proposer 输入应过闸: %v", err)
	}
	return nil
}
