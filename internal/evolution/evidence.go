package evolution

import (
	"fmt"
	"strings"
)

// evidence（卡 CRSI-28 Phase-1：SIM 数据层与上下文收集——工作项②「把任务、意
// 图、finding、retest、tool activity、llm_usage 的 ID 统一收集到 evidence_refs」）。
//
// 卡面对账（现状盘点）：db/schema_evolution.sql+db/evolution.go=CRSI-05 已建
// （工作项①③）；reartex_sim.v1 export/import=CRSI-06 已建（工作项④）；失败
// attempts/拒绝候选/回滚候选写 SIM=CRSI-13 已落（工作项⑤）；context fingerprint
// =CRSI-16 已落四维本卡增 AUTO task profile 第五维（工作项⑥）；SIMProblem.
// EvidenceRefs 字段在册（CRSI-04）但六源 ID 的统一收集面缺=本卡。

// EvidenceSourceKind 六源前缀（卡面逐条顺序：任务、意图、finding、retest、
// tool activity、llm_usage）。
const (
	EvidenceTask         = "task:"
	EvidenceIntent       = "intent:"
	EvidenceFinding      = "finding:"
	EvidenceRetest       = "retest:"
	EvidenceToolActivity = "tool_activity:"
	EvidenceLLMUsage     = "llm_usage:"
)

// EvidenceSourceKinds 六源键注册表（卡面顺序）。
func EvidenceSourceKinds() []string {
	return []string{EvidenceTask, EvidenceIntent, EvidenceFinding, EvidenceRetest, EvidenceToolActivity, EvidenceLLMUsage}
}

// CollectEvidenceRefs 把六源 ID 统一收集到 evidence_refs（卡面②机器面）：
// 逐源补前缀、源内与跨源统一保序去重；空 ID 跳过（不产空引用）。
func CollectEvidenceRefs(taskIDs, intentIDs, findingIDs, retestIDs, toolActivityIDs, llmUsageIDs []string) []string {
	tag := func(prefix string, ids []string) []string {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			if strings.TrimSpace(id) == "" {
				continue
			}
			out = append(out, prefix+id)
		}
		return out
	}
	all := []string{}
	all = append(all, tag(EvidenceTask, taskIDs)...)
	all = append(all, tag(EvidenceIntent, intentIDs)...)
	all = append(all, tag(EvidenceFinding, findingIDs)...)
	all = append(all, tag(EvidenceRetest, retestIDs)...)
	all = append(all, tag(EvidenceToolActivity, toolActivityIDs)...)
	all = append(all, tag(EvidenceLLMUsage, llmUsageIDs)...)
	return dedupPreserve(all)
}

// ValidEvidenceRef 引用闸：六源前缀之一+ID 体非空（引用可追溯回源系统）。
func ValidEvidenceRef(ref string) error {
	for _, k := range EvidenceSourceKinds() {
		if strings.HasPrefix(ref, k) && strings.TrimSpace(strings.TrimPrefix(ref, k)) != "" {
			return nil
		}
	}
	return fmt.Errorf("evidence 引用 %q 不在六源（任务/意图/finding/retest/tool activity/llm_usage）", ref)
}

// ValidEvidenceRefs 批量闸（任一坏引用拒——SIM 记录可追溯）。
func ValidEvidenceRefs(refs []string) error {
	for _, r := range refs {
		if err := ValidEvidenceRef(r); err != nil {
			return err
		}
	}
	return nil
}

// EvidenceSelfCheck 机器自检：六源键序；收集保序去重+空 ID 不产空引用；六源
// 闸全形态。
func EvidenceSelfCheck() error {
	kinds := EvidenceSourceKinds()
	want := []string{EvidenceTask, EvidenceIntent, EvidenceFinding, EvidenceRetest, EvidenceToolActivity, EvidenceLLMUsage}
	for i := range want {
		if kinds[i] != want[i] {
			return fmt.Errorf("六源键序漂移: %v", kinds)
		}
	}
	refs := CollectEvidenceRefs(
		[]string{"49", "50"}, []string{"i-1"}, []string{"f-9", "49"}, []string{""}, []string{"ta-7"}, []string{"lu-3"},
	)
	if len(refs) != 7 {
		return fmt.Errorf("应收集 7 条（task:2+intent:1+finding:2+tool_activity:1+llm_usage:1；空 ID 不产；finding:49 与 task:49 跨源各自保留）: %v", refs)
	}
	if refs[0] != "task:49" || refs[6] != "llm_usage:lu-3" {
		return fmt.Errorf("六源顺序应为卡面序: %v", refs)
	}
	if err := ValidEvidenceRefs(refs); err != nil {
		return fmt.Errorf("合法引用应过闸: %v", err)
	}
	if err := ValidEvidenceRef("trace:x"); err == nil {
		return fmt.Errorf("越六源引用应拒")
	}
	if err := ValidEvidenceRef("task:"); err == nil {
		return fmt.Errorf("空 ID 引用应拒")
	}
	return nil
}
