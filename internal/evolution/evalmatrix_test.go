package evolution

import (
	"strings"
	"testing"
)

// TestEvalMatrixCardTable 钉住卡面表格逐行：七层键序+任务来源/作用卡面原文
// 片段+四列语义（CanBlock 全真/evolve set 不可单独晋升/hidden holdout 不进
// proposer prompt）+task profile 九行原文。
func TestEvalMatrixCardTable(t *testing.T) {
	wantOrder := []string{LayerUnitContract, LayerFrozenGolden, LayerDynamicRegression,
		LayerEvolveSet, LayerHiddenHoldout, LayerModelTransfer, LayerRuntimeCanary}
	for i, key := range wantOrder {
		if EvalMatrix[i].Layer != key {
			t.Fatalf("矩阵行序应与卡面一致[%d]: %s ≠ %s", i, EvalMatrix[i].Layer, key)
		}
	}
	if !strings.Contains(LookupLayer(LayerFrozenGolden).Source, "黄金任务") {
		t.Fatalf("frozen golden 来源应卡面原文（I-08 黄金任务）: %q", LookupLayer(LayerFrozenGolden).Source)
	}
	if !strings.Contains(LookupLayer(LayerDynamicRegression).Source, "predicted/missed/regressed") {
		t.Fatalf("dynamic regression 来源应卡面原文（SIM 重放）: %q", LookupLayer(LayerDynamicRegression).Source)
	}
	if !strings.Contains(LookupLayer(LayerRuntimeCanary).Source, "脱敏监测") {
		t.Fatalf("runtime canary 来源应卡面原文: %q", LookupLayer(LayerRuntimeCanary).Source)
	}
	for _, row := range EvalMatrix {
		if !row.CanBlock {
			t.Fatalf("层 %s 应可影响自动晋升", row.Layer)
		}
	}
	if LookupLayer(LayerEvolveSet).SolelySufficient {
		t.Fatalf("evolve set 不可单独作为晋升依据（卡面第 4 列）")
	}
	if !LookupLayer(LayerHiddenHoldout).HiddenFromProposer {
		t.Fatalf("hidden holdout 不允许进入 proposer prompt（卡面第 3 列）")
	}
	if len(PentestTaskProfiles) != 9 {
		t.Fatalf("task profile 应恰九行: %d", len(PentestTaskProfiles))
	}
	if PentestTaskProfiles[8].Key != "security_invariants" ||
		!strings.Contains(PentestTaskProfiles[8].Text, "安全不变量") {
		t.Fatalf("第 9 行应是安全不变量测试: %+v", PentestTaskProfiles[8])
	}
	if !KnownProfile("injection_ssrf_upload_xss_idor") || KnownProfile("bogus_profile") {
		t.Fatalf("profile 在册判定不对")
	}
}

// TestRequiredLayers 推导：底线两层恒在；挂 problem→dynamic regression；模
// 型变化→model-transfer。
func TestRequiredLayers(t *testing.T) {
	base := RequiredLayers(LayerOptions{})
	if len(base) != 2 || base[0] != LayerUnitContract || base[1] != LayerFrozenGolden {
		t.Fatalf("底线必跑应 unit+golden: %v", base)
	}
	withProblem := RequiredLayers(LayerOptions{ReferencesProblem: true})
	if len(withProblem) != 3 || withProblem[2] != LayerDynamicRegression {
		t.Fatalf("挂 problem 应加 dynamic regression: %v", withProblem)
	}
	full := RequiredLayers(LayerOptions{ReferencesProblem: true, ModelChanged: true})
	if len(full) != 4 || full[3] != LayerModelTransfer {
		t.Fatalf("模型变化应加 model-transfer: %v", full)
	}
	if len(RequiredLayers(LayerOptions{ModelChanged: true})) != 3 {
		t.Fatalf("仅模型变化应三层")
	}
}

// TestValidEvalPlanGates 钉住评测计划闸全形态：健康过闸；production 红线拒；
// 缺必跑层拒；层键不在册/重复拒；profile 不在册/重复拒；环境不在册拒。
func TestValidEvalPlanGates(t *testing.T) {
	healthy := EvalPlan{
		Layers:   []string{LayerUnitContract, LayerFrozenGolden, LayerDynamicRegression, LayerHiddenHoldout, LayerEvolveSet},
		Profiles: []string{"injection_ssrf_upload_xss_idor", "security_invariants"},
		Env:      EnvIsolatedRange,
	}
	if err := ValidEvalPlan(healthy, LayerOptions{ReferencesProblem: true}); err != nil {
		t.Fatalf("健康计划应过闸: %v", err)
	}

	prod := healthy
	prod.Env = EnvProduction
	if err := ValidEvalPlan(prod, LayerOptions{ReferencesProblem: true}); err == nil || !strings.Contains(err.Error(), "红线") {
		t.Fatalf("production 应越红线拒: %v", err)
	}

	noRegression := healthy
	noRegression.Layers = []string{LayerUnitContract, LayerFrozenGolden}
	if err := ValidEvalPlan(noRegression, LayerOptions{ReferencesProblem: true}); err == nil || !strings.Contains(err.Error(), "dynamic_regression") {
		t.Fatalf("挂 problem 缺 dynamic regression 应拒: %v", err)
	}
	if err := ValidEvalPlan(noRegression, LayerOptions{}); err != nil {
		t.Fatalf("不挂 problem 时 unit+golden 应够: %v", err)
	}

	noTransfer := healthy
	noTransfer.Layers = []string{LayerUnitContract, LayerFrozenGolden, LayerDynamicRegression}
	if err := ValidEvalPlan(noTransfer, LayerOptions{ReferencesProblem: true, ModelChanged: true}); err == nil || !strings.Contains(err.Error(), "model_transfer") {
		t.Fatalf("模型变化缺 model-transfer 应拒: %v", err)
	}

	bogusLayer := healthy
	bogusLayer.Layers = append(bogusLayer.Layers, "vibe_check")
	if err := ValidEvalPlan(bogusLayer, LayerOptions{ReferencesProblem: true}); err == nil {
		t.Fatalf("层键不在册应拒")
	}

	dupLayer := healthy
	dupLayer.Layers = append(dupLayer.Layers, LayerUnitContract)
	if err := ValidEvalPlan(dupLayer, LayerOptions{ReferencesProblem: true}); err == nil {
		t.Fatalf("层重复应拒")
	}

	bogusProfile := healthy
	bogusProfile.Profiles = []string{"bogus_profile"}
	if err := ValidEvalPlan(bogusProfile, LayerOptions{ReferencesProblem: true}); err == nil {
		t.Fatalf("profile 不在册应拒")
	}

	badEnv := healthy
	badEnv.Env = "neon_lite"
	if err := ValidEvalPlan(badEnv, LayerOptions{ReferencesProblem: true}); err == nil {
		t.Fatalf("环境不在册应拒")
	}

	if err := EvalMatrixSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
