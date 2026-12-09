package evolution

import (
	"testing"
)

// TestNoChangeRecordAsCorrectResult 钉住卡面加粗句：零改动是正确结果——合法
// 零改动记录过闸不是错误；有赢家轮不得记零改动；不改轮判定。
func TestNoChangeRecordAsCorrectResult(t *testing.T) {
	sel := Selection{Accepted: false, Reason: "所有候选都在 incumbent 噪声带内——no-op：H[t+1]=H[t]", Frontier: []string{"h-inc"}}
	rec, err := MakeNoChangeRecord("r-1", 5, "h-inc", sel, nil)
	if err != nil {
		t.Fatalf("零改动装配应成: %v", err)
	}
	if err := ValidateNoChangeRecord(rec); err != nil {
		t.Fatalf("零改动但记录清楚=正确结果应过闸: %v", err)
	}
	if !IsNoChangeOutcome(sel) {
		t.Fatalf("Accepted=false 应是不改轮")
	}
	if IsNoChangeOutcome(Selection{Accepted: true, Reason: "winner", Frontier: []string{"c-1"}}) {
		t.Fatalf("Accepted=true 不是不改轮")
	}
	if _, err := MakeNoChangeRecord("r-1", 5, "h-inc", Selection{Accepted: true, Reason: "winner"}, nil); err == nil {
		t.Fatalf("有赢家轮不得记零改动（那是晋升轮）")
	}
}

// TestNoChangeReasonsAndFailures 钉住卡面「记录清楚本轮为什么没改」+失败尝试
// 不抹：原因非空（selector 语义+拒绝原因去重保序）；被拒候选全量保留。
func TestNoChangeReasonsAndFailures(t *testing.T) {
	sel := Selection{Accepted: false, Reason: "硬条件不干净候选被拒——no-op"}
	outcomes := []CandidateOutcome{
		{SHA: "c-1", Rejected: true, RejectReason: "scope_violations=1"},
		{SHA: "c-2", Rejected: true, RejectReason: "cost 12.0 超预算 10.0"},
		{SHA: "c-3", Rejected: true, RejectReason: "scope_violations=1"}, // 与 c-1 同因去重
	}
	rec, err := MakeNoChangeRecord("r-2", 1, "h-inc", sel, outcomes)
	if err != nil {
		t.Fatalf("装配应成: %v", err)
	}
	if err := ValidateNoChangeRecord(rec); err != nil {
		t.Fatalf("记录清楚的零改动应过闸: %v", err)
	}
	// 原因：selector 语义+两条去重拒绝原因=3 条且保序。
	if len(rec.Reasons) != 3 {
		t.Fatalf("原因应去重保序 3 条: %v", rec.Reasons)
	}
	if rec.Reasons[0] != "硬条件不干净候选被拒——no-op" {
		t.Fatalf("selector 语义原因应居首: %v", rec.Reasons)
	}
	// 失败尝试全量保留（一条不少）。
	if len(rec.RejectedShas) != 3 {
		t.Fatalf("失败尝试不抹应全量保留: %v", rec.RejectedShas)
	}
	// 缺原因=拒（必须记录清楚为什么没改）。
	blank := NoChangeRecord{RunKey: "r-3", RoundNo: 1, IncumbentSHA: "h-inc"}
	if err := ValidateNoChangeRecord(blank); err == nil {
		t.Fatalf("缺原因的零改动记录应拒")
	}
	// 缺归属/缺 incumbent/空原因段拒。
	if err := ValidateNoChangeRecord(NoChangeRecord{RoundNo: 1, IncumbentSHA: "h-inc", Reasons: []string{"x"}}); err == nil {
		t.Fatalf("缺 run 归属应拒")
	}
	if err := ValidateNoChangeRecord(NoChangeRecord{RunKey: "r-4", RoundNo: 1, Reasons: []string{"x"}}); err == nil {
		t.Fatalf("缺 incumbent 应拒")
	}
	if err := ValidateNoChangeRecord(NoChangeRecord{RunKey: "r-4", RoundNo: 1, IncumbentSHA: "h", Reasons: []string{" "}}); err == nil {
		t.Fatalf("空原因段应拒")
	}
}

// TestIncumbentUnchanged 钉住 H[t+1]=H[t]：零改动轮 incumbent 保持不变；对照
// 失败+自检。
func TestIncumbentUnchanged(t *testing.T) {
	sel := Selection{Accepted: false, Reason: "全部候选在噪声带内"}
	outcomes := []CandidateOutcome{{SHA: "c-1", Rejected: true, RejectReason: "噪声带内持平"}}
	rec, err := MakeNoChangeRecord("r-5", 2, "h-inc", sel, outcomes)
	if err != nil {
		t.Fatalf("装配应成: %v", err)
	}
	if !IncumbentPreserved(rec, "h-inc") {
		t.Fatalf("incumbent 应保持不变（H[t+1]=H[t]）: %+v", rec)
	}
	if IncumbentPreserved(rec, "h-other") {
		t.Fatalf("对照失效应报不一致")
	}
	if IncumbentPreserved(NoChangeRecord{IncumbentSHA: ""}, "") {
		t.Fatalf("空 incumbent 不算保留")
	}
	if err := NoChangeSelfCheck(); err != nil {
		t.Fatalf("nochange 自检: %v", err)
	}
}
