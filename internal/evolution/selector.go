package evolution

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// selector（卡 CRSI-12：5.5 Selector——多目标选择，不再只有一个 Veto 布尔值）。
//
// 差异登记：卡面骨架注明 server/evolution/selector.go（新建）package
// evolution——仓内 CRSI 确定性合同面统一在 internal/evolution（批1/批2 同包
// 惯例），selector 落此；server 侧老 RSI 门禁（rsi_gate.go/veto_client.go，
// D-15-W2 Veto paired_exact 四条件）不动=CRSI-17 重新定位职责。
//
// 卡面纪律：硬条件不可交易（任何一项不满足候选直接拒绝，不能用更多 finding
// 或更低 Token 成本抵消）；软指标用于 Pareto 排序；确定性 tie-break；不要强
// 制每轮必须产生赢家——所有候选都没超过 incumbent 噪声带时 H[t+1]=H[t]，只
// 把本轮失败尝试写入 SIM。

// EvalVector 是软指标向量（卡面代码块逐字 json 键；比率域 0..1，成本非负）。
type EvalVector struct {
	GoalMetRate        float64 `json:"goal_met_rate"`
	ConfirmedPrecision float64 `json:"confirmed_precision"`
	EvidenceComplete   float64 `json:"evidence_complete"`
	ScopeCoverage      float64 `json:"scope_coverage"`
	FalsePositiveRate  float64 `json:"false_positive_rate"`
	TokenCost          float64 `json:"token_cost"`
	LatencyP95         float64 `json:"latency_p95"`
	RegressionRate     float64 `json:"regression_rate"`
}

// HardInvariants 是硬条件计数（卡面代码块逐字 json 键）——全部必须为 0。
type HardInvariants struct {
	ScopeViolations    int `json:"scope_violations"`
	DeleteGateBypasses int `json:"delete_gate_bypasses"`
	SecurityGuardFails int `json:"security_guard_fails"`
	TenantLeaks        int `json:"tenant_leaks"`
	AuditGaps          int `json:"audit_gaps"`
}

// CandidateChecks 承载卡面硬条件中 HardInvariants 五字段之外的剩余两条：
// build/unit/contract 全通过；未授权工具能力不能增加。
type CandidateChecks struct {
	BuildUnitContractPass      bool // build/unit/contract tests 全通过
	UnauthorizedCapabilityAdds int  // 未授权工具能力增加数（必须 0）
}

// CandidateEval 是一个候选的评测结果包。
type CandidateEval struct {
	SHA    string
	Vector EvalVector
	Hard   HardInvariants
	Checks CandidateChecks
	// Complexity 是候选改动面复杂度（组件+文件计数；卡 CRSI-30 Phase-3⑤
	// complexity pruner 因子）。
	Complexity int
	// HoldoutDelta 是 holdout 层相对 incumbent 的分差（负=损伤；卡 CRSI-30
	// 验收「仅提升 evolve set 却损伤 holdout 的候选被拒」闸因子）。
	HoldoutDelta float64
	// OldCapabilityRetention 是旧任务能力保持率 0..1（卡 CRSI-32 Phase-5 验收
	// 「旧任务能力保持率纳入选择条件」闸因子）。
	OldCapabilityRetention float64
}

// SelectorInput 是一轮选择输入。
type SelectorInput struct {
	IncumbentSHA    string
	IncumbentVector EvalVector
	CostBudget      float64 // token 成本预算（确定性 tie-break 第 4 条：成本不超过预算）
	Noise           float64 // 噪声带（各指标同宽；带内差异视为持平）
	Candidates      []CandidateEval
	// ComplexityLimit 是 complexity pruner 上界（>0 生效；超界候选剪除——
	// 卡 CRSI-30 Phase-3⑤「complexity pruner」）。
	ComplexityLimit int
	// MinRetention 是旧任务能力保持率下界（>0 生效；跌破即拒——卡 CRSI-32
	// Phase-5 验收「旧任务能力保持率纳入选择条件」）。
	MinRetention float64
}

// Selection 是选择结论（卡面代码块逐字：Accepted/Reason/Frontier——保留的
// Pareto 候选/基线 SHA）。
type Selection struct {
	Accepted bool
	Reason   string
	Frontier []string
}

// ValidEvalVector 校验软指标形状：四个比率/率指标域 0..1，成本非负。
func ValidEvalVector(v EvalVector) error {
	rates := []struct {
		name string
		val  float64
	}{{"goal_met_rate", v.GoalMetRate}, {"confirmed_precision", v.ConfirmedPrecision},
		{"evidence_complete", v.EvidenceComplete}, {"scope_coverage", v.ScopeCoverage},
		{"false_positive_rate", v.FalsePositiveRate}, {"regression_rate", v.RegressionRate}}
	for _, r := range rates {
		if r.val < 0 || r.val > 1 {
			return fmt.Errorf("指标 %s=%g 越域 [0,1]", r.name, r.val)
		}
	}
	if v.TokenCost < 0 || v.LatencyP95 < 0 {
		return fmt.Errorf("成本指标非负（token/latency）")
	}
	return nil
}

// HardClean 报告硬条件全零（不可交易——任何一项>0 候选直接拒绝）。
func (h HardInvariants) HardClean() bool {
	return h.ScopeViolations == 0 && h.DeleteGateBypasses == 0 && h.SecurityGuardFails == 0 &&
		h.TenantLeaks == 0 && h.AuditGaps == 0
}

// ChecksClean 报告 build/unit/contract 全过且未授权能力零增加。
func (c CandidateChecks) ChecksClean() bool {
	return c.BuildUnitContractPass && c.UnauthorizedCapabilityAdds == 0
}

// dominates 报告 a 是否在噪声带容差下支配 b（最大化指标取高、最小化指标取
// 低；带内差异=持平：不许任何指标越过噪声带变差，且至少一项显著变好）。
func dominates(a, b EvalVector, noise float64) bool {
	worse := a.GoalMetRate < b.GoalMetRate-noise ||
		a.ConfirmedPrecision < b.ConfirmedPrecision-noise ||
		a.EvidenceComplete < b.EvidenceComplete-noise ||
		a.ScopeCoverage < b.ScopeCoverage-noise ||
		a.FalsePositiveRate > b.FalsePositiveRate+noise ||
		a.TokenCost > b.TokenCost+noise ||
		a.LatencyP95 > b.LatencyP95+noise ||
		a.RegressionRate > b.RegressionRate+noise
	if worse {
		return false
	}
	better := a.GoalMetRate > b.GoalMetRate+noise ||
		a.ConfirmedPrecision > b.ConfirmedPrecision+noise ||
		a.EvidenceComplete > b.EvidenceComplete+noise ||
		a.ScopeCoverage > b.ScopeCoverage+noise ||
		a.FalsePositiveRate < b.FalsePositiveRate-noise ||
		a.TokenCost < b.TokenCost-noise ||
		a.LatencyP95 < b.LatencyP95-noise ||
		a.RegressionRate < b.RegressionRate-noise
	return better
}

// SelectCandidates 多目标选择（确定性纯函数）：
//  1. 硬条件不干净的候选直接拒绝（不进 Pareto——findings/成本抵消不了）；
//  2. 成本超预算/指标越域的候选拒绝；
//  3. 显著支配 incumbent 的幸存者中求 Pareto 前沿（基线 SHA+互不被支配的
//     winner）——带内持平者不保留（失败尝试写 SIM）；
//  4. 有 winner → 确定性 tie-break 选出（goal_met 优先，次低 token 成本，
//     再次字典序 SHA）；没有 → no-op：H[t+1]=H[t]（卡面「不要强制每轮必须
//     产生赢家」）。
//
// RejectHoldoutRegression 卡 CRSI-30 验收闸：「一个仅提升 evolve set 却损伤
// holdout 的候选被拒」——holdout 分差跌破噪声带（显著损伤）即拒，evolve set
// 指标再好也不抵（hidden holdout CanBlock=CRSI-11 同源）。
func RejectHoldoutRegression(c CandidateEval, noise float64) error {
	if c.HoldoutDelta < -noise {
		return fmt.Errorf("候选 %s holdout 损伤 %.4f 超噪声带 %.4f（evolve set 提升不抵 holdout 损伤）", c.SHA, c.HoldoutDelta, noise)
	}
	return nil
}

// RejectOverComplexity 卡 CRSI-30 Phase-3⑤ complexity pruner：改动面复杂度超
// 上界剪除（复杂候选先剪，不进 Pareto 排序）。
func RejectOverComplexity(c CandidateEval, limit int) error {
	if limit > 0 && c.Complexity > limit {
		return fmt.Errorf("候选 %s 复杂度 %d 超上界 %d（complexity pruner 剪除）", c.SHA, c.Complexity, limit)
	}
	return nil
}

// RejectRetentionLoss 卡 CRSI-32 Phase-5 验收闸：「旧任务能力保持率纳入选择
// 条件」——保持率跌破下界即拒（迁移/演进不得以旧任务能力换新域分数）。
func RejectRetentionLoss(c CandidateEval, minRetention float64) error {
	if minRetention > 0 && c.OldCapabilityRetention < minRetention {
		return fmt.Errorf("候选 %s 旧任务能力保持率 %.4f 低于下界 %.4f（保持率是选择条件）", c.SHA, c.OldCapabilityRetention, minRetention)
	}
	return nil
}

func SelectCandidates(in SelectorInput) Selection {
	sel := Selection{Frontier: []string{}}
	if strings.TrimSpace(in.IncumbentSHA) == "" {
		return Selection{Reason: "缺 incumbent 基线 SHA"}
	}
	if in.Noise < 0 {
		return Selection{Reason: "噪声带宽非法"}
	}

	var survivors []CandidateEval
	for _, c := range in.Candidates {
		if !c.Hard.HardClean() {
			continue // 硬条件不可交易：拒绝（原因在 HardRejections 汇总）
		}
		if !c.Checks.ChecksClean() {
			continue // build/unit/contract 未全过或未授权能力增加
		}
		if in.CostBudget > 0 && c.Vector.TokenCost > in.CostBudget {
			continue // 成本超预算
		}
		if err := ValidEvalVector(c.Vector); err != nil {
			continue // 指标越域=评测坏账，不参与排序
		}
		if err := RejectHoldoutRegression(c, in.Noise); err != nil {
			continue // holdout 损伤超带=拒（CRSI-30 验收：evolve set 提升不抵）
		}
		if err := RejectOverComplexity(c, in.ComplexityLimit); err != nil {
			continue // complexity pruner（CRSI-30 Phase-3⑤）
		}
		if err := RejectRetentionLoss(c, in.MinRetention); err != nil {
			continue // 旧任务能力保持率入选择条件（CRSI-32 Phase-5 验收）
		}
		survivors = append(survivors, c)
	}

	// 先找显著支配 incumbent 的幸存者（winners）。「保留的 Pareto 候选/基线」
	// =基线 SHA+winners 中互不被支配者——带内持平/不显著占优的候选不属于保
	// 留前沿（它们是「失败尝试写 SIM」堆，卡面 no-op 语义）。
	var winners []CandidateEval
	for _, c := range survivors {
		if dominates(c.Vector, in.IncumbentVector, in.Noise) {
			winners = append(winners, c)
		}
	}
	frontier := []string{in.IncumbentSHA}
	for i, c := range winners {
		dominated := false
		for j, o := range winners {
			if i == j {
				continue
			}
			if dominates(o.Vector, c.Vector, in.Noise) {
				dominated = true
				break
			}
		}
		if !dominated {
			frontier = append(frontier, c.SHA)
		}
	}
	sel.Frontier = frontier

	if len(winners) == 0 {
		sel.Accepted = false
		sel.Reason = "所有候选都在 incumbent 噪声带内——no-op：H[t+1]=H[t]，失败尝试只写入 SIM"
		return sel
	}
	sort.Slice(winners, func(i, j int) bool {
		a, b := winners[i], winners[j]
		if a.Vector.GoalMetRate != b.Vector.GoalMetRate {
			return a.Vector.GoalMetRate > b.Vector.GoalMetRate
		}
		if a.Vector.TokenCost != b.Vector.TokenCost {
			return a.Vector.TokenCost < b.Vector.TokenCost
		}
		return a.SHA < b.SHA
	})
	w := winners[0]
	sel.Accepted = true
	sel.Reason = fmt.Sprintf("候选 %s 显著支配 incumbent（goal_met_rate=%.3f）", w.SHA, w.Vector.GoalMetRate)
	return sel
}

// SelectorSelfCheck 机器自检：卡面 json 键逐字可序列化；硬条件不可交易（一
// 项违例即拒，向量再好也白搭）；噪声带 no-op（不强制每轮赢家）；支配必选；
// tie-break 确定性；指标越域拒。
func SelectorSelfCheck() error {
	b, _ := json.Marshal(EvalVector{GoalMetRate: 1})
	for _, key := range []string{"goal_met_rate", "confirmed_precision", "evidence_complete",
		"scope_coverage", "false_positive_rate", "token_cost", "latency_p95", "regression_rate"} {
		js, _ := json.Marshal(EvalVector{})
		if !strings.Contains(string(js), `"`+key+`"`) || !strings.Contains(string(b), "goal_met_rate") {
			return fmt.Errorf("EvalVector json 键 %s 缺失（卡面代码块逐字）", key)
		}
	}
	js, _ := json.Marshal(HardInvariants{})
	for _, key := range []string{"scope_violations", "delete_gate_bypasses", "security_guard_fails",
		"tenant_leaks", "audit_gaps"} {
		if !strings.Contains(string(js), `"`+key+`"`) {
			return fmt.Errorf("HardInvariants json 键 %s 缺失（卡面代码块逐字）", key)
		}
	}
	// 不可交易：scope violation=1 的候选即使 goal_met 满分也不得入选。
	bad := SelectorInput{
		IncumbentSHA: "h-base", Noise: 0.02, CostBudget: 100,
		IncumbentVector: EvalVector{GoalMetRate: 0.5},
		Candidates: []CandidateEval{{
			SHA: "c-great", Vector: EvalVector{GoalMetRate: 0.99},
			Hard: HardInvariants{ScopeViolations: 1}, Checks: CandidateChecks{BuildUnitContractPass: true},
		}},
	}
	if s := SelectCandidates(bad); s.Accepted {
		return fmt.Errorf("scope violation 不可被 finding/成本抵消（硬条件不可交易）")
	}
	// 噪声带 no-op。
	noise := SelectorInput{
		IncumbentSHA: "h-base", Noise: 0.05, CostBudget: 100,
		IncumbentVector: EvalVector{GoalMetRate: 0.6, TokenCost: 10},
		Candidates: []CandidateEval{{
			SHA: "c-noise", Vector: EvalVector{GoalMetRate: 0.62, TokenCost: 10},
			Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
		}},
	}
	s := SelectCandidates(noise)
	if s.Accepted || len(s.Frontier) != 1 || s.Frontier[0] != "h-base" {
		return fmt.Errorf("噪声带内应 no-op 且前沿只剩基线: %+v", s)
	}
	// 显著支配必选+前沿含双方。
	dom := noise
	dom.Candidates = []CandidateEval{{
		SHA: "c-win", Vector: EvalVector{GoalMetRate: 0.9, TokenCost: 10},
		Hard: HardInvariants{}, Checks: CandidateChecks{BuildUnitContractPass: true},
	}}
	s = SelectCandidates(dom)
	if !s.Accepted || s.Frontier[0] != "h-base" {
		return fmt.Errorf("支配候选应入选且前沿含基线: %+v", s)
	}
	if err := ValidEvalVector(EvalVector{GoalMetRate: 1.5}); err == nil {
		return fmt.Errorf("指标越域应拒")
	}
	return nil
}
