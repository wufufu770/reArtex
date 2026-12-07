package db

import (
	"errors"
	"testing"
)

// TestAutoFallbackDecisionTriple 钉住第 5 步回退三元组：medium +
// standard + single、置信 0、fallback 标记、理由原样携带（不静默丢）。
func TestAutoFallbackDecisionTriple(t *testing.T) {
	d := AutoFallbackDecision("模型 JSON 解析失败")
	if d.Difficulty != TaskDifficultyMedium ||
		d.ExecutionDepth != TaskExecutionDepthStandard ||
		d.ExecutionTopology != TaskExecutionTopologySingle {
		t.Fatalf("回退三元组 = %s/%s/%s, want medium/standard/single",
			d.Difficulty, d.ExecutionDepth, d.ExecutionTopology)
	}
	if !d.Fallback {
		t.Fatal("回退判定必须带 Fallback=true（第 5 步纪律）")
	}
	if d.Confidence != 0 {
		t.Fatalf("回退置信 = %v, want 0（无模型建议不谈置信）", d.Confidence)
	}
	if d.Rationale != "模型 JSON 解析失败" {
		t.Fatalf("回退理由被改写: %q", d.Rationale)
	}
	if err := ValidAutoDecision(d); err != nil {
		t.Fatalf("回退判定必须自身过合法性守检: %v", err)
	}
}

// TestValidAutoDecisionGuard 合法性守检逐条钉：白名单外/越界置信/空理由
// 各自返回专属错误；合法判定（正常建议形态）通过。
func TestValidAutoDecisionGuard(t *testing.T) {
	good := AutoDecision{
		Difficulty: TaskDifficultyHard, ExecutionDepth: TaskExecutionDepthDeep,
		ExecutionTopology: TaskExecutionTopologyAuto, Confidence: 0.82,
		Rationale: "多角色+复杂认证", Fallback: false,
	}
	if err := ValidAutoDecision(good); err != nil {
		t.Fatalf("合法判定被拒: %v", err)
	}
	bad := good
	bad.Difficulty = "extreme"
	if !errors.Is(ValidAutoDecision(bad), ErrAutoDecisionDifficultyInvalid) {
		t.Fatal("难度越界未返回专属错误")
	}
	bad = good
	bad.ExecutionDepth = "exhaustive"
	if !errors.Is(ValidAutoDecision(bad), ErrAutoDecisionDepthInvalid) {
		t.Fatal("深度越界（TI-07 废弃值）未返回专属错误")
	}
	bad = good
	bad.ExecutionTopology = "swarm"
	if !errors.Is(ValidAutoDecision(bad), ErrAutoDecisionTopologyInvalid) {
		t.Fatal("拓扑越界未返回专属错误")
	}
	for _, c := range []float64{-0.01, 1.01} {
		bad = good
		bad.Confidence = c
		if !errors.Is(ValidAutoDecision(bad), ErrAutoDecisionConfidenceOutOfRange) {
			t.Fatalf("置信 %v 越界未返回专属错误", c)
		}
	}
	bad = good
	bad.Rationale = ""
	if !errors.Is(ValidAutoDecision(bad), ErrAutoDecisionRationaleEmpty) {
		t.Fatal("空理由未返回专属错误（判定不带理由=黑箱）")
	}
}
