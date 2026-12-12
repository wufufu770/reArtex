package evolution

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// evalsource（卡 CRSI-18：6.3 I-08 保留黄金基线，新增动态回归和隐藏 Holdout）。
//
// 卡面对账（现状盘点）：冻结黄金集（13 份定义文件）与 evals/ 资产目录自 0.18.12 起随外置
// 测评器（veto-eval）单独建库，不再随本仓分发——server/golden_suite.go 的只读装载
// 面与 evals/README.md 的目录声明一并移出。「旧 12–15 个 golden tasks 不废弃，它们
// 是固定锚点，不再代表全部能力」的语义不变，由测评器仓承接。
// evals/dynamic|holdout|model_transfer|contracts 四类=本卡落合同面
// （internal/evolution/evalsource.go，纯类型与门禁、零目录 IO）；各类实际
// 评测内容与执行编排随 CRSI-29/30 宿主卡（差异登记）。holdout 层语义
// （HiddenFromProposer=不允许进入 proposer prompt）已在 CRSI-11 evalmatrix.go
// 冻结，本卡补访问控制与泄漏检查面。

// goldenRepresentsFullCapability 编译面钉死卡面锚点语义：golden 只是固定锚点
// 之一，不代表全部能力（能力面=CRSI-11 七层评测矩阵）。恒 false。
const goldenRepresentsFullCapability = false

// ---------------------------------------------------------------------------
// evals/dynamic/：从 SIM predicted/missed/regressed 自动产出候选回归案例。
// ---------------------------------------------------------------------------

// DynamicEvalStage 三态（卡面「通过复现和验证后才晋级为可复用 eval」）。
const (
	DynEvalCandidate = "candidate" // 自动产出候选
	DynEvalVerified  = "verified"  // 复现+验证双过
	DynEvalPromoted  = "promoted"  // 晋级可复用 eval
)

// DynamicEvalCase 是一条候选回归案例（动态回归 eval 的最小单元）。
type DynamicEvalCase struct {
	CaseKey          string   `json:"case_key"`          // 确定性键
	SourceRunKey     string   `json:"source_run"`        // 产出源演化 run
	SourceProblemKey string   `json:"source_problem"`    // 产出源根因条目（CRSI-07 同源）
	SourceKind       string   `json:"source_kind"`       // missed / regressed / predicted_diff
	TaskRefs         []string `json:"task_refs"`         // 抽取的任务引用（保序去重）
	SymptomSignature string   `json:"symptom_signature"` // 症状签名（与根因条目同源）
	Stage            string   `json:"stage"`
	Reproduced       bool     `json:"reproduced"` // 复现通过
	Verified         bool     `json:"verified"`   // 验证通过
}

// DeriveDynamicCases 从一次尝试的实测面自动产出候选回归案例（卡面「自动产出」
// 确定性面）：missed 与 regressed 全抽（source_kind 同名）；predicted 只抽未兑
// 现差集 predicted−fixed（predicted_diff——改动前写下的预期没兑现也是回归候
// 选）。空产出不产案例。
func DeriveDynamicCases(runKey, problemKey, symptomSignature string, out SIMAttemptOutcome) []DynamicEvalCase {
	mk := func(kind string, refs []string) DynamicEvalCase {
		// CaseKey 是案例级确定性键（sha256 前 16 hex de- 前缀，与 ContextFingerprint
		// 同款手法；不是根因 canonical key——案例与根因经 SourceProblemKey 关联）。
		payload := strings.Join([]string{"run=" + runKey, "problem=" + problemKey, "kind=" + kind, "refs=" + strings.Join(dedupPreserve(refs), ",")}, ";")
		sum := sha256.Sum256([]byte(payload))
		return DynamicEvalCase{
			CaseKey:          fmt.Sprintf("de-%x", sum[:8]),
			SourceRunKey:     runKey,
			SourceProblemKey: problemKey,
			SourceKind:       kind,
			TaskRefs:         dedupPreserve(refs),
			SymptomSignature: symptomSignature,
			Stage:            DynEvalCandidate,
		}
	}
	var cases []DynamicEvalCase
	if len(out.Missed) > 0 {
		cases = append(cases, mk("missed", out.Missed))
	}
	if len(out.Regressed) > 0 {
		cases = append(cases, mk("regressed", out.Regressed))
	}
	fixed := map[string]bool{}
	for _, f := range out.Fixed {
		fixed[f] = true
	}
	var unfulfilled []string
	for _, p := range out.Predicted {
		if !fixed[p] {
			unfulfilled = append(unfulfilled, p)
		}
	}
	if len(unfulfilled) > 0 {
		cases = append(cases, mk("predicted_diff", unfulfilled))
	}
	return cases
}

// dedupPreserve 保序去重。
func dedupPreserve(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// VerifyDynamicCase 记录复现与验证结果：双过 ⇒ stage=verified；任一不过保持
// candidate（不降级不跳段）。
func VerifyDynamicCase(c DynamicEvalCase, reproduced, verified bool) DynamicEvalCase {
	c.Reproduced = reproduced
	c.Verified = verified
	if reproduced && verified {
		c.Stage = DynEvalVerified
	} else {
		c.Stage = DynEvalCandidate
	}
	return c
}

// PromoteDynamicEval 晋级闸（卡面「通过复现和验证后才晋级为可复用 eval」）：
// 只有 verified 态（复现+验证双过）可晋级 promoted。
func PromoteDynamicEval(c DynamicEvalCase) (DynamicEvalCase, error) {
	if c.Stage != DynEvalVerified || !c.Reproduced || !c.Verified {
		return c, fmt.Errorf("案例 %s 未通过复现+验证，不得晋级（stage=%s）", c.CaseKey, c.Stage)
	}
	c.Stage = DynEvalPromoted
	return c, nil
}

// ---------------------------------------------------------------------------
// evals/holdout/：版本化、只读、受访问控制保护；proposer/selector 只能拿到
// aggregate score。
// ---------------------------------------------------------------------------

// HoldoutAccessPolicy 卡面「Holdout 自身必须版本化、只读、受访问控制保护」。
type HoldoutAccessPolicy struct {
	SuiteID          string `json:"suite_id"`
	Version          string `json:"version"`           // 版本化
	ReadOnly         bool   `json:"read_only"`         // 只读
	AccessControlled bool   `json:"access_controlled"` // 访问控制
}

// ValidHoldoutAccessPolicy：三旗必须全真且 id/version 双在案。
func ValidHoldoutAccessPolicy(p HoldoutAccessPolicy) error {
	if strings.TrimSpace(p.SuiteID) == "" || strings.TrimSpace(p.Version) == "" {
		return fmt.Errorf("holdout 策略缺 suite id 或版本（必须版本化）")
	}
	if !p.ReadOnly {
		return fmt.Errorf("holdout 必须只读")
	}
	if !p.AccessControlled {
		return fmt.Errorf("holdout 必须受访问控制保护")
	}
	return nil
}

// HoldoutView 是 proposer/selector 能拿到的唯一形态（卡面「只能获取 aggregate
// score」）——结构面没有 per-task 答案/预期 finding 字段=类型级保证。
type HoldoutView struct {
	SuiteID        string   `json:"suite_id"`
	Version        string   `json:"version"`
	AggregateScore float64  `json:"aggregate_score"`    // 唯一可读指标
	Variants       []string `json:"variants,omitempty"` // 变体键（按目标结构和任务模板变体；非答案）
}

// ValidHoldoutView：id/version 在案且 score ∈ [0,1]。
func ValidHoldoutView(v HoldoutView) error {
	if strings.TrimSpace(v.SuiteID) == "" || strings.TrimSpace(v.Version) == "" {
		return fmt.Errorf("holdout 视图缺 suite id 或版本")
	}
	if v.AggregateScore < 0 || v.AggregateScore > 1 {
		return fmt.Errorf("aggregate score 越域 [0,1]: %v", v.AggregateScore)
	}
	return nil
}

// HoldoutLeakCheck 泄漏闸（卡面「不能让 proposer 因看到了 holdout 失败案例而
// 把它们写死到 prompt/代码里」）：prompt 引用面出现 holdout suite 键或其变体
// 键即判泄漏（ref==SuiteID / holdout:<SuiteID> / <SuiteID>#<variant>）。
func HoldoutLeakCheck(promptRefs []string, p HoldoutAccessPolicy) error {
	for _, ref := range promptRefs {
		if ref == p.SuiteID || ref == "holdout:"+p.SuiteID || strings.HasPrefix(ref, p.SuiteID+"#") {
			return fmt.Errorf("prompt 引用 holdout 键 %q=泄漏（holdout 不得写死进 prompt/代码）", ref)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// evals/model_transfer/：新 policy model / provider 上的模型迁移对比。
// ---------------------------------------------------------------------------

// ModelTransferRecord 是一次同套件双模型对比（CRSI-11 model_transfer 层证据源）。
type ModelTransferRecord struct {
	SuiteID        string  `json:"suite_id"`
	BaselineModel  string  `json:"baseline_model"`
	CandidateModel string  `json:"candidate_model"`
	BaselineScore  float64 `json:"baseline_score"`
	CandidateScore float64 `json:"candidate_score"`
}

// ModelTransferVerdict 是迁移对比结论（margin=候选−基线，负=回退幅度）。
type ModelTransferVerdict struct {
	Compatible bool    `json:"compatible"`
	Margin     float64 `json:"margin"`
}

// CompareModelTransfer 确定性对比：候选分 ≥ minRetain×基线分 ⇒ 兼容/有效
// （minRetain 由调用方载明——调阈值=语义变更须评审注释）。
func CompareModelTransfer(r ModelTransferRecord, minRetain float64) ModelTransferVerdict {
	margin := r.CandidateScore - r.BaselineScore
	return ModelTransferVerdict{Compatible: r.CandidateScore >= minRetain*r.BaselineScore, Margin: margin}
}

// ---------------------------------------------------------------------------
// evals/contracts/：工具 schema、MCP、报告格式、harness I/O contract 兼容测试。
// ---------------------------------------------------------------------------

// ContractCompatKind 四类（卡面逐字）。
const (
	ContractToolSchema   = "tool_schema"
	ContractMCP          = "mcp"
	ContractReportFormat = "report_format"
	ContractHarnessIO    = "harness_io"
)

// ContractCompatKinds 四键注册表（卡面顺序）。
func ContractCompatKinds() []string {
	return []string{ContractToolSchema, ContractMCP, ContractReportFormat, ContractHarnessIO}
}

// ContractCompatResult 是一份兼容测试结论。
type ContractCompatResult struct {
	Kind            string   `json:"kind"`
	ContractVersion string   `json:"contract_version"`
	Compatible      bool     `json:"compatible"`
	BreakingChanges []string `json:"breaking_changes,omitempty"`
}

// ValidContractCompatResult：kind 在册、version 必填；兼容⇒零 breaking；有
// breaking⇒不得标兼容。
func ValidContractCompatResult(r ContractCompatResult) error {
	ok := false
	for _, k := range ContractCompatKinds() {
		if k == r.Kind {
			ok = true
			break
		}
	}
	if !ok {
		return fmt.Errorf("contract kind %q 不在四类注册表", r.Kind)
	}
	if strings.TrimSpace(r.ContractVersion) == "" {
		return fmt.Errorf("contract version 必填")
	}
	if r.Compatible && len(r.BreakingChanges) > 0 {
		return fmt.Errorf("有 breaking changes 不得标兼容: %v", r.BreakingChanges)
	}
	return nil
}

// EvalSourceSelfCheck 机器自检：golden 锚点语义+动态回归三态晋级闸+holdout 三
// 旗与泄漏闸+迁移对比+contract 四类注册表。
func EvalSourceSelfCheck() error {
	if goldenRepresentsFullCapability {
		return fmt.Errorf("golden 只是固定锚点，不代表全部能力（CRSI-11 七层才是能力面）")
	}
	// 动态回归：derive→verify→promote 全链。
	out := SIMAttemptOutcome{Predicted: []string{"t-a", "t-b"}, Fixed: []string{"t-a"}, Missed: []string{"t-c"}, Regressed: []string{"t-d"}}
	cases := DeriveDynamicCases("r-1", "pk-1", "sig-x", out)
	if len(cases) != 3 {
		return fmt.Errorf("应产 3 案例（missed/regressed/predicted_diff）: %d", len(cases))
	}
	c := VerifyDynamicCase(cases[0], true, false)
	if c.Stage != DynEvalCandidate {
		return fmt.Errorf("单过不得进 verified")
	}
	c = VerifyDynamicCase(cases[0], true, true)
	if c.Stage != DynEvalVerified {
		return fmt.Errorf("双过应进 verified")
	}
	if _, err := PromoteDynamicEval(cases[0]); err == nil {
		return fmt.Errorf("candidate 态不得晋级")
	}
	if p, err := PromoteDynamicEval(c); err != nil || p.Stage != DynEvalPromoted {
		return fmt.Errorf("verified 态应晋级: %v", err)
	}
	// holdout：三旗+泄漏闸。
	pol := HoldoutAccessPolicy{SuiteID: "hold-v1", Version: "v3", ReadOnly: true, AccessControlled: true}
	if err := ValidHoldoutAccessPolicy(pol); err != nil {
		return fmt.Errorf("全真策略应过: %v", err)
	}
	if err := ValidHoldoutAccessPolicy(HoldoutAccessPolicy{SuiteID: "hold-v1", Version: "v3", ReadOnly: false, AccessControlled: true}); err == nil {
		return fmt.Errorf("非只读应拒")
	}
	if err := HoldoutLeakCheck([]string{"task-9", "hold-v1#auth-bypass"}, pol); err == nil {
		return fmt.Errorf("引用 holdout 变体键应判泄漏")
	}
	if err := HoldoutLeakCheck([]string{"task-9", "task-10"}, pol); err != nil {
		return fmt.Errorf("普通任务引用不应判泄漏: %v", err)
	}
	// 迁移对比。
	if !CompareModelTransfer(ModelTransferRecord{BaselineScore: 0.8, CandidateScore: 0.75}, 0.9).Compatible {
		return fmt.Errorf("0.75≥0.9×0.8 应兼容")
	}
	if CompareModelTransfer(ModelTransferRecord{BaselineScore: 0.8, CandidateScore: 0.6}, 0.9).Compatible {
		return fmt.Errorf("0.6<0.72 不应兼容")
	}
	// contract 四类。
	if err := ValidContractCompatResult(ContractCompatResult{Kind: ContractMCP, ContractVersion: "c-1", Compatible: true}); err != nil {
		return fmt.Errorf("无 breaking 兼容应过: %v", err)
	}
	if err := ValidContractCompatResult(ContractCompatResult{Kind: ContractMCP, ContractVersion: "c-1", Compatible: true, BreakingChanges: []string{"tool removed"}}); err == nil {
		return fmt.Errorf("有 breaking 不得标兼容")
	}
	return nil
}
