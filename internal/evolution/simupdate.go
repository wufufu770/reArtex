package evolution

import (
	"fmt"
	"strings"
)

// simupdate（卡 CRSI-13：5.6 SIM 更新——成功与失败都记录）。
//
// 卡面纪律逐条：选出候选后对应 problem entry 追加 attempt；记录
// predicted/fixed/missed/regressed；记录评测样本、任务分层、模型与 harness
// SHA；候选没被采用 accepted=false 仍保留；被采用但 Canary 失败记录
// rolled_back 和具体回滚原因；新证据推翻旧诊断时创建新 problem 或拆分旧
// problem，而不是重写旧历史。
// 卡面原话「不可只记录 winner。失败的候选、selector 拒绝、评测未修复的任
// 务都是防止下一代 proposer 重复走弯路的最重要上下文」——本文件全部纯函数
// 不改写输入，不提供任何覆盖旧根因的入口（存储侧 CRSI-05 Upsert 只更 title
// 同源呼应）。

// AttemptResult 是 selector+canary 的结论面（选出候选后落到 attempt 状态）。
type AttemptResult struct {
	Accepted       bool   // selector 是否采用
	CanaryFailed   bool   // 采用后 Canary 是否失败
	SelectorReason string // 拒绝原因（不采用时必填——拒绝必带原因）
	RollbackReason string // 回滚原因（Canary 失败时必填——记录具体原因）
}

// FinalizeAttemptStatus 把结论面映射为 attempt 终态（确定性状态机）：
// 不采用 → rejected（必带 selector 原因）；采用+Canary 失败 → rolled_back
// （必带回滚原因）；采用+Canary 通过 → deployed。
func FinalizeAttemptStatus(r AttemptResult) (SIMAttemptStatus, error) {
	if !r.Accepted {
		if strings.TrimSpace(r.SelectorReason) == "" {
			return "", fmt.Errorf("不采用的 attempt 必带 selector 拒绝原因（防重复走弯路的上下文）")
		}
		return SIMAttemptRejected, nil
	}
	if r.CanaryFailed {
		if strings.TrimSpace(r.RollbackReason) == "" {
			return "", fmt.Errorf("Canary 失败回滚必带具体原因")
		}
		return SIMAttemptRollback, nil
	}
	return SIMAttemptDeployed, nil
}

// AttemptRecord 是单条尝试的记录束（卡面「记录评测样本、任务分层、模型与
// harness SHA」——样本统计在 Attempt.Outcome、harness SHA 在 Attempt 本体，
// 分层/模型/评测器版本在此补齐成完整记录单元）。
type AttemptRecord struct {
	Attempt          SIMAttempt
	TaskProfiles     []string // 任务分层（CRSI-11 profile 键）
	PolicyModel      string   // 记录模型（含版本）
	EvaluatorVersion string   // 评测器可信根身份（CRSI-05 必填语义同源）
}

// ValidAttemptRecord 校验记录束成立：attempt 本体过闸+分层在册非空+模型与
// 评测器版本必填（缺任一=记录不完整，下一代 proposer 读不到关键上下文）。
func ValidAttemptRecord(r AttemptRecord) error {
	if err := ValidSIMAttempt(r.Attempt); err != nil {
		return err
	}
	if len(r.TaskProfiles) == 0 {
		return fmt.Errorf("attempt 记录缺任务分层（评测样本按分层记录）")
	}
	seen := map[string]bool{}
	for _, p := range r.TaskProfiles {
		if !KnownProfile(p) {
			return fmt.Errorf("任务分层 %q 不在 CRSI-11 清单", p)
		}
		if seen[p] {
			return fmt.Errorf("任务分层重复: %s", p)
		}
		seen[p] = true
	}
	if strings.TrimSpace(r.PolicyModel) == "" {
		return fmt.Errorf("attempt 记录缺模型（含版本）")
	}
	if strings.TrimSpace(r.EvaluatorVersion) == "" {
		return fmt.Errorf("attempt 记录缺评测器版本")
	}
	return nil
}

// FinalizeAttemptRecords 把一批候选记录定稿（不可只记录 winner——输入多少
// 条输出多少条：rejected 保留、状态落盘、逐条校验）。长度不齐=调用方漏了
// 失败候选，直接拒（正是卡面警告的走弯路来源）。
func FinalizeAttemptRecords(recs []AttemptRecord, results []AttemptResult) ([]AttemptRecord, error) {
	if len(recs) != len(results) {
		return nil, fmt.Errorf("记录与结论数量不齐（%d vs %d）——不可只记录 winner", len(recs), len(results))
	}
	out := make([]AttemptRecord, 0, len(recs))
	for i := range recs {
		st, err := FinalizeAttemptStatus(results[i])
		if err != nil {
			return nil, fmt.Errorf("记录 %d: %w", i, err)
		}
		r := recs[i]
		r.Attempt.DeployState = st
		// 结论面的原因必须落进 attempt 本体（拒绝必带 selector 原因/回滚必带
		// 原因——ValidSIMAttempt 同闸；这是「防止下一代 proposer 重复走弯路」
		// 的关键上下文，不能只留在调用方手里）。
		r.Attempt.SelectorReason = results[i].SelectorReason
		r.Attempt.RollbackReason = results[i].RollbackReason
		if results[i].Accepted && !results[i].CanaryFailed {
			r.Attempt.CanaryResult = "pass"
		} else if results[i].Accepted && results[i].CanaryFailed {
			r.Attempt.CanaryResult = "fail"
		}
		if err := ValidAttemptRecord(r); err != nil {
			return nil, fmt.Errorf("记录 %d: %w", i, err)
		}
		out = append(out, r)
	}
	return out, nil
}

// RefutePlan 是新证据对旧诊断的处置计划（确定性三选一：同 canonical key=
// 只追加 attempt 不推翻；异键+症状签名有共享键值=拆分（SplitProblem 产双向
// 连线保留 lineage）；异键+无共享=新建。旧条目任何路径都不被重写）。
type RefutePlan struct {
	AppendAttemptOnly bool // 同键：不推翻，追加 attempt 即可
	ShouldSplit       bool // 拆分（配 CRSI-07 SplitProblem）
	ShouldCreateNew   bool // 新建（Decision.NewProblem 已装配）
	SignatureOverlap  bool
	Reason            string
}

// refutationKey 是条目的 canonical key（类别+主组件+规范化签名，CRSI-07 同
// 源函数；旧条目主组件取首个组件标签）。
func refutationKey(category, mainComponent string, signature map[string]string) string {
	return CanonicalProblemKey(category, mainComponent, signature)
}

// RefutationDecision 判定新证据是否推翻旧诊断、推翻时走哪条不重写历史的路
// （纯函数：不改写 old；rationale 必填=推翻/拆分/新建都要留依据）。
func RefutationDecision(old SIMProblem, diag ProblemDiagnosis, rationale string) (RefutePlan, MatchDecision, error) {
	if strings.TrimSpace(rationale) == "" {
		return RefutePlan{}, MatchDecision{}, fmt.Errorf("推翻旧诊断必带依据（rationale）")
	}
	oldKey := refutationKey(old.Category, firstComponentTag(old), old.SymptomSignature)
	newKey := refutationKey(diag.Category, diag.PrimaryComponent, diag.SymptomSignature)
	overlap := signatureOverlap(old.SymptomSignature, diag.SymptomSignature)

	if SameCanonicalKey(oldKey, newKey) {
		return RefutePlan{
			AppendAttemptOnly: true,
			SignatureOverlap:  overlap,
			Reason:            "canonical key 相同——新证据不推翻旧诊断，追加 attempt 即可",
		}, MatchDecision{ExistingProblemKey: old.ProblemKey, MatchEvidence: []string{rationale}}, nil
	}

	np := SIMProblem{
		ProblemKey:       newKey,
		Title:            diag.Title,
		RootCause:        diag.RootCause,
		Category:         diag.Category,
		FirstSeenRound:   diag.FirstSeenRound,
		SymptomSignature: diag.SymptomSignature,
		ComponentTags:    []string{diag.PrimaryComponent},
		EvidenceRefs:     diag.EvidenceRefs,
		Status:           SIMProblemOpen,
	}
	if err := ValidSIMProblem(np); err != nil {
		return RefutePlan{}, MatchDecision{}, fmt.Errorf("新诊断不成立: %w", err)
	}
	decision := MatchDecision{NewProblem: &np, MatchEvidence: []string{rationale}}
	if err := ValidMatchDecision(decision); err != nil {
		return RefutePlan{}, MatchDecision{}, err
	}

	if overlap {
		return RefutePlan{
			ShouldSplit:      true,
			SignatureOverlap: true,
			Reason:           "症状签名有共享键值——旧根因太宽，拆子 problem 保留历史 lineage",
		}, decision, nil
	}
	return RefutePlan{
		ShouldCreateNew: true,
		Reason:          "症状签名无共享——另立新 problem，旧条目保留原样",
	}, decision, nil
}

// firstComponentTag 取旧条目首个组件标签（无标签空串）。
func firstComponentTag(p SIMProblem) string {
	if len(p.ComponentTags) == 0 {
		return ""
	}
	return p.ComponentTags[0]
}

// signatureOverlap 报告两侧签名是否存在相同 k=v 对。
func signatureOverlap(a, b map[string]string) bool {
	for k, v := range a {
		if bv, ok := b[k]; ok && bv == v {
			return true
		}
	}
	return false
}

// SIMUpdateSelfCheck 机器自检：状态机三态+缺原因两拒；全量记录（rejected
// 保留+数量守恒+缺分层拒）；推翻三路（同键 append/异键重叠 split/异键无重叠
// create）+旧条目不被改写（RootCause/Status 原样）。
func SIMUpdateSelfCheck() error {
	if st, err := FinalizeAttemptStatus(AttemptResult{Accepted: true}); err != nil || st != SIMAttemptDeployed {
		return fmt.Errorf("采用+canary 过应 deployed")
	}
	if st, err := FinalizeAttemptStatus(AttemptResult{Accepted: true, CanaryFailed: true, RollbackReason: "r"}); err != nil || st != SIMAttemptRollback {
		return fmt.Errorf("canary 失败应 rolled_back")
	}
	if _, err := FinalizeAttemptStatus(AttemptResult{Accepted: true, CanaryFailed: true}); err == nil {
		return fmt.Errorf("回滚缺原因应拒")
	}
	if st, err := FinalizeAttemptStatus(AttemptResult{SelectorReason: "噪声带内 no-op"}); err != nil || st != SIMAttemptRejected {
		return fmt.Errorf("不采用应 rejected")
	}
	if _, err := FinalizeAttemptStatus(AttemptResult{}); err == nil {
		return fmt.Errorf("拒绝缺原因应拒")
	}

	old := SIMProblem{
		ProblemKey: "pk-old", Title: "t", RootCause: "旧根因", Category: "efficiency",
		FirstSeenRound:   1,
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "finish"},
		ComponentTags:    []string{string(ComponentPrompt)},
		Status:           SIMProblemOpen,
	}
	before := old.RootCause
	beforeStatus := old.Status

	// 同键：append-only。
	plan, _, err := RefutationDecision(old, ProblemDiagnosis{
		Title: "t2", RootCause: "r2", Category: "efficiency",
		PrimaryComponent: string(ComponentPrompt),
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "finish"},
	}, "同签名复现")
	if err != nil || !plan.AppendAttemptOnly {
		return fmt.Errorf("同 canonical key 应 append-only: %+v err=%v", plan, err)
	}
	// 异键+重叠：split。
	plan, dec, err := RefutationDecision(old, ProblemDiagnosis{
		Title: "t3", RootCause: "r3", Category: "efficiency",
		PrimaryComponent: string(ComponentPrompt),
		SymptomSignature: map[string]string{"kind": "tool_error", "phase": "plan"},
	}, "签名部分共享")
	if err != nil || !plan.ShouldSplit || plan.ShouldCreateNew {
		return fmt.Errorf("异键+重叠应拆分: %+v err=%v", plan, err)
	}
	if err := ValidMatchDecision(dec); err != nil {
		return fmt.Errorf("拆分决定应成立: %v", err)
	}
	// 异键+无重叠：create new。
	plan, dec, err = RefutationDecision(old, ProblemDiagnosis{
		Title: "t4", RootCause: "r4", Category: "quality",
		PrimaryComponent: string(ComponentVerification),
		SymptomSignature: map[string]string{"kind": "false_positive"},
	}, "另一类问题")
	if err != nil || !plan.ShouldCreateNew || plan.ShouldSplit {
		return fmt.Errorf("异键无重叠应新建: %+v err=%v", plan, err)
	}
	if dec.NewProblem == nil || dec.NewProblem.ProblemKey == "" {
		return fmt.Errorf("新建决定应装配新条目")
	}
	// 旧条目任何路径不被改写。
	if old.RootCause != before || old.Status != beforeStatus {
		return fmt.Errorf("推翻判定不得重写旧历史")
	}
	return nil
}
