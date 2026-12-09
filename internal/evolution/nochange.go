package evolution

import (
	"fmt"
	"strings"
)

// nochange（卡 CRSI-24：7.3 Selector 需要保留「不改」的选择）。
//
// 卡面对账（现状盘点）：CRSI-12 selector.go 已有 no-op 路径（无 winner →
// Selection.Accepted=false+Reason「所有候选都在 incumbent 噪声带内——no-op：
// H[t+1]=H[t]，失败尝试只写入 SIM」+前沿只剩基线）=「保留不改的选择」的选择
// 面在册；本卡落卡面后半句机器面——「零改动但记录清楚本轮为什么没改，也是正
// 确结果」：零改动轮的结构化记录（NoChangeRecord）+原因必载闸+失败尝试不抹+
// incumbent 不变（H[t+1]=H[t]）。零改动不是错误=正确结果（卡面加粗句）。

// NoChangeReason 为什么没改的确定性原因键（对齐 selector 四条拒绝路径）。
const (
	NoChangeAllWithinNoise = "all_candidates_within_noise_band" // 全部候选在噪声带内（CRSI-12 no-op）
	NoChangeHardInvariant  = "hard_invariant_unweighted"        // 硬条件不干净候选被拒（不可交易）
	NoChangeCostOverBudget = "cost_over_budget"                 // 成本超预算被拒
	NoChangeNoCandidates   = "no_candidates_proposed"           // 本轮无候选
)

// CandidateOutcome 是单候选的本轮结局（成功/失败尝试都是 SIM 史——不抹）。
type CandidateOutcome struct {
	SHA          string `json:"sha"`
	Rejected     bool   `json:"rejected"`
	RejectReason string `json:"reject_reason"`
}

// NoChangeRecord 是零改动轮的结构化记录（卡面：「零改动但记录清楚本轮为什么
// 没改，也是正确结果」）。
type NoChangeRecord struct {
	RunKey       string   `json:"run_key"`
	RoundNo      int      `json:"round_no"`
	IncumbentSHA string   `json:"incumbent_sha"` // H[t+1]=H[t]——保持不变
	Reasons      []string `json:"reasons"`       // 本轮为什么没改（必载）
	RejectedShas []string `json:"rejected_shas"` // 失败尝试（写 SIM，不抹掉）
}

// MakeNoChangeRecord 从 selector 结论+候选结局装配零改动记录（确定性）：
//   - sel.Accepted 必须 false（有赢家不得记零改动——那是晋升轮）；
//   - Reasons 非空（selector 语义原因+候选拒绝原因去重保序）；
//   - RejectedShas 全量保留（「失败的候选……都是防止下一代 proposer 重复走弯
//     路的最重要上下文」CRSI-13 同源）；
//   - IncumbentSHA 原样（H[t+1]=H[t]）。
func MakeNoChangeRecord(runKey string, roundNo int, incumbentSHA string, sel Selection, outcomes []CandidateOutcome) (NoChangeRecord, error) {
	if strings.TrimSpace(runKey) == "" {
		return NoChangeRecord{}, fmt.Errorf("零改动记录缺 run 归属")
	}
	if strings.TrimSpace(incumbentSHA) == "" {
		return NoChangeRecord{}, fmt.Errorf("零改动记录缺 incumbent SHA（H[t+1]=H[t] 锚）")
	}
	if sel.Accepted {
		return NoChangeRecord{}, fmt.Errorf("有赢家的轮次不是零改动轮（不得记 no-change）")
	}
	reasons := []string{}
	if strings.TrimSpace(sel.Reason) != "" {
		reasons = append(reasons, sel.Reason)
	}
	rejected := []string{}
	for _, o := range outcomes {
		if o.Rejected {
			rejected = append(rejected, o.SHA)
			if strings.TrimSpace(o.RejectReason) != "" {
				reasons = append(reasons, o.RejectReason)
			}
		}
	}
	return NoChangeRecord{
		RunKey:       runKey,
		RoundNo:      roundNo,
		IncumbentSHA: incumbentSHA,
		Reasons:      dedupPreserve(reasons),
		RejectedShas: dedupPreserve(rejected),
	}, nil
}

// ValidateNoChangeRecord 记录闸：零改动是正确结果（合法零改动记录返回 nil
// ——不是错误）；但「记录清楚本轮为什么没改」是硬要求：缺原因/缺归属/incumbent
// 空=拒。
func ValidateNoChangeRecord(r NoChangeRecord) error {
	if strings.TrimSpace(r.RunKey) == "" {
		return fmt.Errorf("零改动记录缺 run 归属")
	}
	if strings.TrimSpace(r.IncumbentSHA) == "" {
		return fmt.Errorf("零改动记录缺 incumbent SHA")
	}
	if len(r.Reasons) == 0 {
		return fmt.Errorf("零改动轮必须记录清楚为什么没改（零改动但记录清楚也是正确结果）")
	}
	for _, s := range r.Reasons {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("空原因不得入账")
		}
	}
	return nil
}

// IsNoChangeOutcome 报告 selector 结论是「不改」轮（Accepted=false=正确结果
// 的一种）。
func IsNoChangeOutcome(sel Selection) bool {
	return !sel.Accepted
}

// IncumbentPreserved 报告记录里 incumbent 未被改写（H[t+1]=H[t] 机器面对照）。
func IncumbentPreserved(r NoChangeRecord, incumbentSHA string) bool {
	return r.IncumbentSHA == incumbentSHA && strings.TrimSpace(incumbentSHA) != ""
}

// NoChangeSelfCheck 机器自检：零改动=正确结果；原因必载；失败尝试不抹；
// incumbent 不变；有赢家轮拒记。
func NoChangeSelfCheck() error {
	sel := Selection{Accepted: false, Reason: "所有候选都在 incumbent 噪声带内——no-op：H[t+1]=H[t]", Frontier: []string{"h-9"}}
	outcomes := []CandidateOutcome{
		{SHA: "c-1", Rejected: true, RejectReason: "scope_violations=1"},
		{SHA: "c-2", Rejected: true, RejectReason: "所有候选都在 incumbent 噪声带内——no-op：H[t+1]=H[t]"},
	}
	rec, err := MakeNoChangeRecord("r-7", 3, "h-9", sel, outcomes)
	if err != nil {
		return fmt.Errorf("零改动装配应成: %v", err)
	}
	if err := ValidateNoChangeRecord(rec); err != nil {
		return fmt.Errorf("合法零改动记录是正确结果应过闸: %v", err)
	}
	if len(rec.Reasons) == 0 {
		return fmt.Errorf("必须记录清楚为什么没改")
	}
	if len(rec.RejectedShas) != 2 {
		return fmt.Errorf("失败尝试不抹（全量保留）: %v", rec.RejectedShas)
	}
	if !IncumbentPreserved(rec, "h-9") {
		return fmt.Errorf("incumbent 应不变（H[t+1]=H[t]）")
	}
	if !IsNoChangeOutcome(sel) {
		return fmt.Errorf("Accepted=false 应判不改轮")
	}
	if IsNoChangeOutcome(Selection{Accepted: true}) {
		return fmt.Errorf("Accepted=true 不是不改轮")
	}
	winners := Selection{Accepted: true, Reason: "有 winner"}
	if _, err := MakeNoChangeRecord("r-8", 1, "h-9", winners, nil); err == nil {
		return fmt.Errorf("有赢家轮不得记零改动")
	}
	blank := NoChangeRecord{RunKey: "r-9", RoundNo: 1, IncumbentSHA: "h-9"}
	if err := ValidateNoChangeRecord(blank); err == nil {
		return fmt.Errorf("缺原因的零改动记录应拒（必须记录清楚为什么没改）")
	}
	return nil
}
