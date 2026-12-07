package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestValidSpecialistReport 钉住 specialist 结构化返回面（AUTO-18 第 3 条）：
// 结论非空白、置信度 [0,1] 越界整份拒绝（不 clamp）、证据引用与未解决问题
// 至少一项（空报告不采信）。
func TestValidSpecialistReport(t *testing.T) {
	good := SpecialistReport{
		EvidenceRefs:  []string{"finding:42", "evidence:7"},
		Conclusion:    "SQL 注入已确认（时间盲注，oracle 复现）",
		Confidence:    0.9,
		OpenQuestions: []string{"内网横向是否可达"},
		ExecutionLog:  "3 轮探测",
	}
	if err := ValidSpecialistReport(good); err != nil {
		t.Fatalf("完整报告应通过: %v", err)
	}
	// 只有未解决问题（证据 pending）也合法——但不能两样都没有。
	good.EvidenceRefs = nil
	if err := ValidSpecialistReport(good); err != nil {
		t.Fatalf("仅 OpenQuestions 应通过: %v", err)
	}
	for _, tc := range []struct {
		name string
		mut  func(*SpecialistReport)
	}{
		{"空白结论", func(r *SpecialistReport) { r.Conclusion = "  " }},
		{"置信度越界上", func(r *SpecialistReport) { r.Confidence = 1.5 }},
		{"置信度越界下", func(r *SpecialistReport) { r.Confidence = -0.1 }},
		{"空报告", func(r *SpecialistReport) { r.EvidenceRefs, r.OpenQuestions = nil, nil }},
	} {
		r := good
		r.Confidence = 0.5 // 隔离置信度腿
		tc.mut(&r)
		if err := ValidSpecialistReport(r); err == nil {
			t.Fatalf("%s 腿应拒绝", tc.name)
		} else if !strings.Contains(err.Error(), "不采信") {
			t.Fatalf("%s 腿错误文案应带不采信口径: %v", tc.name, err)
		}
	}
}

// TestSpecialistContractSelfCheck 钉住契约自检：五面禁写清单恰好五条且每行
// 锚点非空；首版配额不破契约总上限。负面腿：删除任一禁写面行或放大首版
// 配额，自检必须红。
func TestSpecialistContractSelfCheck(t *testing.T) {
	if err := SpecialistContractSelfCheck(); err != nil {
		t.Fatalf("契约自检应通过: %v", err)
	}
	if SpecialistFirstBatchMax != 1 {
		t.Fatalf("首版 specialist 配额应为 1（Golden Eval 后再议并行）, got %d", SpecialistFirstBatchMax)
	}
	faces := map[string]bool{}
	for _, row := range specialistForbiddenWrites {
		faces[row.Face] = true
	}
	for _, want := range []string{"scope 授权面", "difficulty/depth 人工锁", "运行 profile", "安全策略", "删除审批状态"} {
		if !faces[want] {
			t.Fatalf("禁写面清单缺 %q（卡面五面不全）", want)
		}
	}
	// 负面①：禁写面缺行 → 红。
	orig := specialistForbiddenWrites
	defer func() { specialistForbiddenWrites = orig }()
	specialistForbiddenWrites = specialistForbiddenWrites[:4]
	if err := SpecialistContractSelfCheck(); err == nil {
		t.Fatal("禁写面缺行自检应红")
	}
	specialistForbiddenWrites = orig
	// 首版配额与契约总上限的关系（const 契约面，可编译期核对不可注入）：
	// SpecialistFirstBatchMax(1) ≤ db.AutoMaxSpecialists(2)，放大属语义变更
	// 须 Golden Eval 证据 + 评审（ SpecialistContractSelfCheck 兜底）。
	if SpecialistFirstBatchMax > db.AutoMaxSpecialists {
		t.Fatalf("首版配额 %d 超契约总上限 %d", SpecialistFirstBatchMax, db.AutoMaxSpecialists)
	}
}
