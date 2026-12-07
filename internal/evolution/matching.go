package evolution

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// matching（卡 CRSI-07：4.4 根因匹配策略）。
//
// 卡面五条逐条落点：
//  1. problem_key 由确定性规范化字段组成（问题类别+主组件+规范化症状签名）
//     用于稳定去重，不使用模型自由生成 ID → CanonicalProblemKey；
//  2. Proposer 可输出 existing_problem_id 或 new_problem；引用已存在 ID 时
//     需提供匹配依据 → MatchDecision + ValidMatchDecision；
//  3. 同一 problem_key 的 attempts 永远追加不覆盖；描述变化保存 alias 不
//     重写旧根因 → UpsertEvolutionProblem（CRSI-05）只更新 title 不碰
//     root_cause 列（存储侧结构事实，引用不重复），别名面=AddProblemAlias；
//  4. 新证据显示旧根因太宽 → 拆分子 problem，以 split_from/related 关系连
//     接保留历史 lineage → SplitProblem；
//  5. 同名但实际含义不同的根因不得仅凭自然语言文本自动合并；canonical key
//     不同则独立保留 → SameCanonicalKey 是唯一合并依据（文本相似度不是）。

// CanonicalProblemKey 由确定性字段算稳定去重键：category|主组件|规范化签名
// （签名字典序 k=v 序列化）→ sha256 前 16 hex。同一问题三次算同一键（稳定
// 去重），签名差一键即不同键（第 5 条：含义不同独立保留）。
func CanonicalProblemKey(category, mainComponent string, signature map[string]string) string {
	pairs := make([]string, 0, len(signature))
	for k, v := range signature {
		pairs = append(pairs, k+"="+strings.TrimSpace(v))
	}
	sort.Strings(pairs)
	canonical := strings.TrimSpace(category) + "|" + strings.TrimSpace(mainComponent) +
		"|" + strings.Join(pairs, ";")
	sum := sha256.Sum256([]byte(canonical))
	return "pk-" + hex.EncodeToString(sum[:8])
}

// SameCanonicalKey 是唯一合并依据：两键相同才允许合并（第 5 条——同名不同
// 含义的两个问题 canonical key 不同，独立保留）。
func SameCanonicalKey(a, b string) bool {
	return a != "" && a == b
}

// MatchDecision 是 Proposer 的根因引用决定（第 2 条：existing 或 new 二选一；
// 引用已存在 ID 必须给匹配依据——凭空指认不接受）。
type MatchDecision struct {
	ExistingProblemKey string      // 引用既有根因（空=走新建）
	NewProblem         *SIMProblem // 新建诊断（ExistingProblemKey 非空时忽略）
	MatchEvidence      []string    // 匹配依据（既有引用必填：症状签名一致/同组件同类别复现记录等）
}

// ValidMatchDecision 校验决定成立：二选一不双空；引用既有键必带匹配依据；
// 新建必须过 ValidSIMProblem（含稳定 ID=CanonicalProblemKey 产物）。
func ValidMatchDecision(d MatchDecision) error {
	if d.ExistingProblemKey == "" && d.NewProblem == nil {
		return fmt.Errorf("根因匹配决定缺对象（existing 或 new 二选一）")
	}
	if d.ExistingProblemKey != "" && len(d.MatchEvidence) == 0 {
		return fmt.Errorf("引用既有根因 %s 必须提供匹配依据", d.ExistingProblemKey)
	}
	if d.NewProblem != nil {
		if err := ValidSIMProblem(*d.NewProblem); err != nil {
			return fmt.Errorf("新建诊断不成立: %w", err)
		}
	}
	return nil
}

// AddProblemAlias 保存描述变化的别名（第 3 条：不重写旧根因，别名追加）。
// 返回追加后的别名集（纯函数——存储落列随宿主编排卡）。
func AddProblemAlias(aliases []string, alias string) []string {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return aliases
	}
	for _, a := range aliases {
		if a == alias {
			return aliases
		}
	}
	out := make([]string, 0, len(aliases)+1)
	out = append(out, aliases...)
	return append(out, alias)
}

// SplitProblem 把过宽的旧根因拆出子 problem（第 4 条）：子条目建 split_from
// 边指回父条目，父条目建 related 边指向子条目——双向关系保留历史 lineage。
// 纯函数不改输入（返回两侧新副本）。
func SplitProblem(parent, sub SIMProblem) (SIMProblem, SIMProblem, error) {
	if parent.ProblemKey == "" || sub.ProblemKey == "" {
		return SIMProblem{}, SIMProblem{}, fmt.Errorf("拆分两侧缺稳定 ID")
	}
	if parent.ProblemKey == sub.ProblemKey {
		return SIMProblem{}, SIMProblem{}, fmt.Errorf("拆分两侧同键（拆分必须产出新 problem）")
	}
	if err := ValidSIMProblem(parent); err != nil {
		return SIMProblem{}, SIMProblem{}, fmt.Errorf("父条目不成立: %w", err)
	}
	if err := ValidSIMProblem(sub); err != nil {
		return SIMProblem{}, SIMProblem{}, fmt.Errorf("子条目不成立: %w", err)
	}
	subOut := sub
	subOut.Relations = append(append([]SIMProblemLink{}, sub.Relations...),
		SIMProblemLink{ToProblemKey: parent.ProblemKey, Relation: RelationSplitFrom})
	parentOut := parent
	parentOut.Relations = append(append([]SIMProblemLink{}, parent.Relations...),
		SIMProblemLink{ToProblemKey: sub.ProblemKey, Relation: RelationRelated})
	return parentOut, subOut, nil
}

// MatchingSelfCheck 机器自检：同输入同键（确定性）、不同签名不同键（独立
// 保留）、别名幂等（追加不重复）。
func MatchingSelfCheck() error {
	sig := map[string]string{"error_type": "redundant_call", "stage": "recon"}
	k1 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig)
	k2 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig)
	if !SameCanonicalKey(k1, k2) {
		return fmt.Errorf("同输入应同键（确定性去重）")
	}
	sig2 := map[string]string{"error_type": "redundant_call", "stage": "verify"}
	k3 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig2)
	if SameCanonicalKey(k1, k3) {
		return fmt.Errorf("签名不同应不同键（含义不同独立保留）")
	}
	aliases := AddProblemAlias(AddProblemAlias(nil, "旧描述 A"), "旧描述 A")
	if len(aliases) != 1 {
		return fmt.Errorf("别名追加应幂等")
	}
	return nil
}
