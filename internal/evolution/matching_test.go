package evolution

import "testing"

// TestCanonicalProblemKeyDeterminism 钉住卡 CRSI-07 第 1/5 条：键由确定性规
// 范化字段组成（类别+主组件+规范化签名），同输入同键、字典序无关、签名差
// 一键即不同键（同名不同含义独立保留，不凭文本合并）。
func TestCanonicalProblemKeyDeterminism(t *testing.T) {
	sig := map[string]string{"error_type": "redundant_call", "stage": "recon", "tool": "enum"}
	k1 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig)
	k2 := CanonicalProblemKey("loop_efficiency", "tool_selection", sig)
	if !SameCanonicalKey(k1, k2) {
		t.Fatalf("同输入应同键: %s vs %s", k1, k2)
	}
	// 键序无关（规范化：字典序排序后入键）。
	sigReordered := map[string]string{"tool": "enum", "stage": "recon", "error_type": "redundant_call"}
	if !SameCanonicalKey(k1, CanonicalProblemKey("loop_efficiency", "tool_selection", sigReordered)) {
		t.Fatalf("签名键序应无关（规范化去重）")
	}
	// 签名差一键 → 不同键（独立保留）。
	sigExtra := map[string]string{"error_type": "redundant_call", "stage": "recon", "tool": "enum", "extra": "1"}
	if SameCanonicalKey(k1, CanonicalProblemKey("loop_efficiency", "tool_selection", sigExtra)) {
		t.Fatalf("签名不同应不同键（第 5 条：不凭同名文本合并）")
	}
	// 类别或主组件不同 → 不同键。
	if SameCanonicalKey(k1, CanonicalProblemKey("evidence_gap", "tool_selection", sig)) {
		t.Fatalf("类别不同应不同键")
	}
	if SameCanonicalKey(k1, CanonicalProblemKey("loop_efficiency", "verification", sig)) {
		t.Fatalf("主组件不同应不同键")
	}
	if err := MatchingSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}

// TestMatchDecision 钉住第 2 条：引用既有 ID 必带匹配依据；新建过条目校验；
// 双空不成立。
func TestMatchDecision(t *testing.T) {
	ref := MatchDecision{ExistingProblemKey: "pk-ab12", MatchEvidence: []string{"签名一致+同组件复现 x3"}}
	if err := ValidMatchDecision(ref); err != nil {
		t.Fatalf("带依据的既有引用应成立: %v", err)
	}
	noEvidence := MatchDecision{ExistingProblemKey: "pk-ab12"}
	if err := ValidMatchDecision(noEvidence); err == nil {
		t.Fatalf("引用既有 ID 缺匹配依据应拒（凭空指认不接受）")
	}
	sub := SIMProblem{ProblemKey: "pk-cd34", Title: "子根因", RootCause: "更窄的原因", Category: "loop_efficiency", Status: SIMProblemOpen}
	if err := ValidMatchDecision(MatchDecision{NewProblem: &sub}); err != nil {
		t.Fatalf("新建应成立: %v", err)
	}
	badNew := sub
	badNew.Status = "closed"
	if err := ValidMatchDecision(MatchDecision{NewProblem: &badNew}); err == nil {
		t.Fatalf("新建条目不成立应拒")
	}
	if err := ValidMatchDecision(MatchDecision{}); err == nil {
		t.Fatalf("双空应拒")
	}
}

// TestSplitProblemAndAlias 钉住第 4/3 条：拆分产出双向关系（子 split_from
// 父、父 related 子）；别名追加幂等不覆盖；非法拆分拒。
func TestSplitProblemAndAlias(t *testing.T) {
	parent := SIMProblem{ProblemKey: "pk-wide", Title: "过宽根因", RootCause: "旧根因太宽", Category: "c", Status: SIMProblemUnderst}
	sub := SIMProblem{ProblemKey: "pk-narrow", Title: "子根因", RootCause: "更窄原因", Category: "c", Status: SIMProblemOpen}
	pOut, sOut, err := SplitProblem(parent, sub)
	if err != nil {
		t.Fatalf("拆分: %v", err)
	}
	sawSplit, sawRelated := false, false
	for _, l := range sOut.Relations {
		if l.ToProblemKey == "pk-wide" && l.Relation == RelationSplitFrom {
			sawSplit = true
		}
	}
	for _, l := range pOut.Relations {
		if l.ToProblemKey == "pk-narrow" && l.Relation == RelationRelated {
			sawRelated = true
		}
	}
	if !sawSplit || !sawRelated {
		t.Fatalf("拆分应双向连线（子 split_from 父/父 related 子）: %+v %+v", pOut.Relations, sOut.Relations)
	}
	// 原输入不被改写（纯函数）。
	if len(parent.Relations) != 0 || len(sub.Relations) != 0 {
		t.Fatalf("拆分不得改写输入（保留历史 lineage 的原条目）")
	}
	if _, _, err := SplitProblem(parent, parent); err == nil {
		t.Fatalf("同键拆分应拒")
	}

	aliases := []string{"旧描述一"}
	aliases = AddProblemAlias(aliases, "旧描述二")
	aliases = AddProblemAlias(aliases, "旧描述二")
	if len(aliases) != 2 || aliases[0] != "旧描述一" || aliases[1] != "旧描述二" {
		t.Fatalf("别名应追加且幂等（不重写旧记录）: %v", aliases)
	}
}
