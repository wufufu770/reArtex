package evolution

import (
	"testing"
)

// TestPreCanaryGates 钉住进窗四闸（卡面①）：静态/自动测/动态回归/holdout 缺
// 一不得进 canary；策略参数闸（低比例上界/样本量策略化不写死 3）。
func TestPreCanaryGates(t *testing.T) {
	full := PreCanaryGates{StaticChecks: true, FullAutoTests: true, DynamicRegression: true, HiddenHoldout: true}
	if err := PreCanaryReady(full); err != nil {
		t.Fatalf("四闸全过应进 canary: %v", err)
	}
	for _, g := range []PreCanaryGates{
		{FullAutoTests: true, DynamicRegression: true, HiddenHoldout: true},
		{StaticChecks: true, DynamicRegression: true, HiddenHoldout: true},
		{StaticChecks: true, FullAutoTests: true, HiddenHoldout: true},
		{StaticChecks: true, FullAutoTests: true, DynamicRegression: true},
	} {
		if err := PreCanaryReady(g); err == nil {
			t.Fatalf("缺闸应拒: %+v", g)
		}
	}
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0.05, MinSamples: 30, NoiseBand: 0.02}); err != nil {
		t.Fatalf("合法策略应过: %v", err)
	}
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0, MinSamples: 30, NoiseBand: 0.02}); err == nil {
		t.Fatalf("ratio=0 应拒")
	}
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0.35, MinSamples: 30, NoiseBand: 0.02}); err == nil {
		t.Fatalf("ratio 超低比例上界应拒")
	}
	if err := ValidCanaryPolicy(CanaryPolicy{Ratio: 0.05, MinSamples: 0, NoiseBand: 0.02}); err == nil {
		t.Fatalf("样本量应 ≥1（策略化，不写死 3 也不许 0）")
	}
}

// TestCanaryWindowRules 钉住七规则序（卡面⑤⑥⑦）：硬安全立即回滚不等样本；
// 低样本 stay 不自动扩大；质量超带下降回滚；成本不抵 prune；无信号 stay。
func TestCanaryWindowRules(t *testing.T) {
	p := CanaryPolicy{Ratio: 0.1, MinSamples: 100, NoiseBand: 0.02}
	// R1 优先级最高：即便其他分层数据完美，一处安全失败立即回滚。
	d := EvaluateCanaryWindow(p, []CanaryStratum{
		{Samples: 200, Successes: 198, QualityDelta: 0.04, CostRatio: 0.8},
		{Samples: 0, SafetyInvariantFail: true},
	})
	if d.Action != CanaryRollback {
		t.Fatalf("硬安全失败应立即回滚不等样本量: %+v", d)
	}
	// R2 低样本 stay（哪怕质量看着好——三次简单任务不代表 hard/expert）。
	d = EvaluateCanaryWindow(p, []CanaryStratum{{Samples: 3, Successes: 3, QualityDelta: 0.05}})
	if d.Action != CanaryStay {
		t.Fatalf("三次通过不再是普遍晋升/回滚依据——低样本应留在 canary: %+v", d)
	}
	// R2' 低样本+指标难看也不提前回滚（序贯检查在最小样本量后才开始）。
	d = EvaluateCanaryWindow(p, []CanaryStratum{{Samples: 3, Successes: 1, QualityDelta: -0.05, CostRatio: 1.8}})
	if d.Action != CanaryStay {
		t.Fatalf("低样本即便指标难看也应留在 canary（不提前回滚）: %+v", d)
	}
	// R3 质量超带下降回滚（带内小降不回滚）。
	d = EvaluateCanaryWindow(p, []CanaryStratum{{Samples: 150, Successes: 140, QualityDelta: -0.05}})
	if d.Action != CanaryRollback {
		t.Fatalf("质量下降超噪声带应回滚: %+v", d)
	}
	d = EvaluateCanaryWindow(p, []CanaryStratum{{Samples: 150, Successes: 145, QualityDelta: -0.01}})
	if d.Action != CanaryStay {
		t.Fatalf("带内小降不应回滚: %+v", d)
	}
	// R4 成本涨质量不抵 prune；质量提升显著则不 prune。
	d = EvaluateCanaryWindow(p, []CanaryStratum{{Samples: 150, Successes: 145, QualityDelta: 0.005, CostRatio: 1.6}})
	if d.Action != CanaryPrune {
		t.Fatalf("成本上涨质量不抵应 pruner 退役: %+v", d)
	}
	d = EvaluateCanaryWindow(p, []CanaryStratum{{Samples: 150, Successes: 145, QualityDelta: 0.06, CostRatio: 1.6}})
	if d.Action != CanaryStay {
		t.Fatalf("质量提升足以抵偿成本不应 prune: %+v", d)
	}
	// R5 全绿多分层 stay。
	d = EvaluateCanaryWindow(p, []CanaryStratum{
		{Samples: 120, Successes: 118, QualityDelta: 0.03, CostRatio: 0.9},
		{TaskClass: "expert", Difficulty: "hard", Samples: 110, Successes: 106, QualityDelta: 0.01, CostRatio: 1.0},
	})
	if d.Action != CanaryStay {
		t.Fatalf("无回滚/退役信号应继续观察: %+v", d)
	}
}

// TestCanaryStrataKey 钉住四维分层键（卡面③）：task class/difficulty/depth/
// policy model 逐维可辨；自检聚合。
func TestCanaryStrataKey(t *testing.T) {
	s := CanaryStratum{TaskClass: "injection", Difficulty: "hard", Depth: "deep", PolicyModel: "glm:m2"}
	if got := CanaryStratumKey(s); got != "injection/hard/deep/glm:m2" {
		t.Fatalf("四维键序应为卡面序: %s", got)
	}
	alt := s
	alt.PolicyModel = "glm:m1"
	if CanaryStratumKey(alt) == CanaryStratumKey(s) {
		t.Fatalf("policy model 维应可辨")
	}
	if err := CanaryPolicySelfCheck(); err != nil {
		t.Fatalf("canary policy 自检: %v", err)
	}
}
