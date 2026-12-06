package llmregistry

// llmregistry 的单测：预设表校验逐条规则、查表、内置表形状（32 家 + 全部带出处）、
// 元数据推断（窗口三段来路与优先级、推理名称规则、推不出即 unknown）。
// 推断用例用夹具预设表（InferModelMetaIn），不依赖内置的 32 条数据。

import (
	"strings"
	"testing"
)

func k06FixturePreset() VendorPreset {
	return VendorPreset{
		Vendor: "Fixt", VendorZH: "夹具厂商", BaseURL: "https://fixture.invalid/v1",
		AuthHeader: "Authorization: Bearer", Format: FormatOpenAI,
		Models: []string{"alpha", "beta", "gamma-reasoner"}, DefaultModel: "alpha",
		ContextWindow: 111_000, ReasoningModels: []string{"gamma-reasoner"},
	}
}

func TestValidatePresets(t *testing.T) {
	if err := ValidatePresets([]VendorPreset{k06FixturePreset()}); err != nil {
		t.Fatalf("合规预设不应被拒: %v", err)
	}
	if err := ValidatePresets(nil); err == nil {
		t.Fatal("空表应被拒")
	}
	cases := []struct {
		name   string
		mutate func(p *[]VendorPreset)
		want   string
	}{
		{"vendor 为空", func(p *[]VendorPreset) { (*p)[0].Vendor = "" }, "vendor 为空"},
		{"vendor 带空白", func(p *[]VendorPreset) { (*p)[0].Vendor = " fixt " }, "带空白"},
		{"vendor 重复（不分大小写）", func(p *[]VendorPreset) {
			dup := k06FixturePreset()
			dup.Vendor = "FIXT"
			*p = append(*p, dup)
		}, "重复"},
		{"vendor_zh 为空", func(p *[]VendorPreset) { (*p)[0].VendorZH = " " }, "vendor_zh 为空"},
		{"base_url 非 http", func(p *[]VendorPreset) { (*p)[0].BaseURL = "ftp://fixture.invalid/v1" }, "不是合法"},
		{"base_url 无主机", func(p *[]VendorPreset) { (*p)[0].BaseURL = "https://" }, "不是合法"},
		{"base_url 带凭据", func(p *[]VendorPreset) { (*p)[0].BaseURL = "https://user:pw@fixture.invalid/v1" }, "不得带凭据"},
		{"base_url 带查询串", func(p *[]VendorPreset) { (*p)[0].BaseURL = "https://fixture.invalid/v1?x=1" }, "不得带凭据"},
		{"auth_header 为空", func(p *[]VendorPreset) { (*p)[0].AuthHeader = "" }, "auth_header 为空"},
		{"format 不在枚举", func(p *[]VendorPreset) { (*p)[0].Format = "grpc" }, "不在枚举"},
		{"模型列表为空", func(p *[]VendorPreset) { (*p)[0].Models = nil }, "模型列表为空"},
		{"模型名带空白", func(p *[]VendorPreset) { (*p)[0].Models = []string{" alpha", "beta"} }, "首尾带空白"},
		{"模型重复", func(p *[]VendorPreset) { (*p)[0].Models = []string{"alpha", "alpha"} }, "重复"},
		{"默认模型不在列表", func(p *[]VendorPreset) { (*p)[0].DefaultModel = "delta" }, "不在模型列表内"},
		{"推理模型不在列表", func(p *[]VendorPreset) { (*p)[0].ReasoningModels = []string{"delta"} }, "不在模型列表内"},
		{"窗口为负", func(p *[]VendorPreset) { (*p)[0].ContextWindow = -1 }, "为负"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			presets := []VendorPreset{k06FixturePreset()}
			tc.mutate(&presets)
			err := ValidatePresets(presets)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("应被拒且点明原因 %q: %v", tc.want, err)
			}
		})
	}
	// 三种形态都在枚举内。
	for _, f := range []string{FormatOpenAI, FormatOpenAIResponses, FormatAnthropic} {
		presets := []VendorPreset{k06FixturePreset()}
		presets[0].Format = f
		if err := ValidatePresets(presets); err != nil {
			t.Fatalf("形态 %s 应合规: %v", f, err)
		}
	}
	// 本机地址（自托管网关）合法。
	presets := []VendorPreset{k06FixturePreset()}
	presets[0].BaseURL = "http://127.0.0.1:8000/v1"
	if err := ValidatePresets(presets); err != nil {
		t.Fatalf("本机 http 地址应合规: %v", err)
	}
}

func TestPresetFor(t *testing.T) {
	presets := []VendorPreset{k06FixturePreset()}
	p, ok := presetIn(presets, " FIXT ")
	if !ok || p.Vendor != "Fixt" || p.DefaultModel != "alpha" || p.BaseURL != "https://fixture.invalid/v1" {
		t.Fatalf("查表不符: %+v ok=%v", p, ok)
	}
	if _, ok := presetIn(presets, "nope"); ok {
		t.Fatal("不存在的厂商不应命中")
	}
	if _, ok := presetIn(presets, ""); ok {
		t.Fatal("空厂商名不应命中")
	}
	// 回的是深拷贝：改返回值的模型列表不污染原表。
	p.Models[0] = "mutated"
	p.ReasoningModels[0] = "mutated"
	if presets[0].Models[0] != "alpha" || presets[0].ReasoningModels[0] != "gamma-reasoner" {
		t.Fatalf("查表返回值应与原表隔离: %+v", presets[0])
	}
}

// 内置表形状（卡面验收：预设表 32 家，启动校验通过——init 不 panic 即已通过）。
func TestVendorPresetsBuiltin(t *testing.T) {
	if len(VendorPresets) != 32 {
		t.Fatalf("内置预设应恰为 32 家: %d", len(VendorPresets))
	}
	if err := ValidatePresets(VendorPresets); err != nil {
		t.Fatalf("内置预设不合规: %v", err)
	}
	for _, p := range VendorPresets {
		if !strings.HasPrefix(p.Source, "https://") {
			t.Fatalf("%s：预设数据必须带官方文档出处: %q", p.Vendor, p.Source)
		}
		got, ok := PresetFor(p.Vendor)
		if !ok || got.Vendor != p.Vendor || got.DefaultModel != p.DefaultModel || len(got.Models) != len(p.Models) {
			t.Fatalf("%s：按 vendor 查表应回到自身: %+v", p.Vendor, got)
		}
		if _, dup := presetIn(VendorPresets, strings.ToUpper(p.Vendor)); dup == false {
			t.Fatalf("%s：查表应不分大小写", p.Vendor)
		}
	}
	if _, ok := PresetFor("不存在的厂商"); ok {
		t.Fatal("未知厂商不应命中")
	}
}

func TestInferModelMetaWindow(t *testing.T) {
	presets := []VendorPreset{k06FixturePreset()}
	// 只测「厂商统一口径」与「模型名规则」两段：把逐模型文档口径表清空
	// （真实数据回填后 gpt-4o 之类会命中文档条目，让本用例变脆）。
	saved := modelWindows
	modelWindows = nil
	t.Cleanup(func() { modelWindows = saved })
	cases := []struct {
		model      string
		wantWindow int
		wantSource string
	}{
		// 模型名里写明的窗口。
		{"moonshot-v1-128k", 128_000, WindowSourceModelName},
		{"moonshot-v1-8k", 8_000, WindowSourceModelName},
		{"claude-sonnet-4-5[1m]", 1_000_000, WindowSourceModelName},
		{"ernie-4.5-turbo-128k", 128_000, WindowSourceModelName},
		{"step-2-16k", 16_000, WindowSourceModelName},
		// 不是窗口的数字/字母组合：一律 0（不猜）。
		{"qwen3-max", 0, ""},
		{"phi-3-medium", 0, ""},
		{"minimax-m2", 0, ""},
		{"llama-3.1-8b-instruct", 0, ""},
		{"gemini-2.5-pro-preview-05-06", 0, ""},
		{"gpt-4o", 0, ""},
		{"glm-4-9b", 0, ""},
		{"deepseek-v3.2", 0, ""},
		{"text-embedding-3-large", 0, ""},
		{"o3-mini", 0, ""},
		{"abab6.5s-chat", 0, ""},
		{"alpha", 111_000, WindowSourceVendor},
	}
	for _, tc := range cases {
		got := InferModelMetaIn(presets, "Fixt", tc.model)
		if got.ContextWindow != tc.wantWindow || got.ContextWindowSource != tc.wantSource {
			t.Fatalf("%s: window=%d source=%q, want %d %q", tc.model, got.ContextWindow, got.ContextWindowSource, tc.wantWindow, tc.wantSource)
		}
		if got.Model != tc.model {
			t.Fatalf("应原样回模型名: %q", got.Model)
		}
	}

	// 厂商统一口径：只对预设列表内的模型成立，自定义模型名不外推。
	if got := InferModelMetaIn(presets, "Fixt", "alpha"); got.ContextWindow != 111_000 || got.ContextWindowSource != WindowSourceVendor {
		t.Fatalf("预设列表内的模型应取厂商统一口径: %+v", got)
	}
	if got := InferModelMetaIn(presets, "Fixt", "alpha-2"); got.ContextWindow != 0 {
		t.Fatalf("厂商统一口径不应外推到自定义模型: %+v", got)
	}
	if got := InferModelMetaIn(presets, "别的厂商", "alpha"); got.ContextWindow != 0 {
		t.Fatalf("换了厂商就不该沿用别家的口径: %+v", got)
	}
	// 查表不分大小写。
	if got := InferModelMetaIn(presets, "FIXT", "alpha"); got.ContextWindow != 111_000 {
		t.Fatalf("厂商名应不分大小写: %+v", got)
	}
	// 模型名比较是精确的（大小写/空白不同就是另一个模型）。
	if got := InferModelMetaIn(presets, "Fixt", "Alpha"); got.ContextWindow != 0 {
		t.Fatalf("模型名不应被模糊匹配: %+v", got)
	}
}

func TestInferModelMetaPrecedence(t *testing.T) {
	presets := []VendorPreset{k06FixturePreset()}
	saved := modelWindows
	t.Cleanup(func() { modelWindows = saved })
	// 逐模型文档口径：最长前缀优先；压过厂商统一口径。
	modelWindows = []ModelWindow{
		{Prefix: "alpha", Tokens: 222_000, Source: "https://fixture.invalid/alpha"},
		{Prefix: "alpha-pro", Tokens: 333_000, Source: "https://fixture.invalid/alpha-pro"},
	}
	if got := InferModelMetaIn(presets, "Fixt", "alpha"); got.ContextWindow != 222_000 || got.ContextWindowSource != WindowSourceModelDoc {
		t.Fatalf("逐模型文档口径应压过厂商统一口径: %+v", got)
	}
	if got := InferModelMetaIn(presets, "Fixt", "alpha-pro"); got.ContextWindow != 333_000 {
		t.Fatalf("应取最长前缀: %+v", got)
	}
	if got := InferModelMetaIn(presets, "Fixt", "alpha-pro-128k"); got.ContextWindow != 128_000 || got.ContextWindowSource != WindowSourceModelName {
		t.Fatalf("模型名里写明的窗口最具体: %+v", got)
	}
	// 文档口径与厂商无关：别的厂商叫这个名字也命中。
	if got := InferModelMetaIn(presets, "别家", "alpha"); got.ContextWindow != 222_000 {
		t.Fatalf("逐模型口径不依赖厂商: %+v", got)
	}
}

func TestInferModelMetaReasoning(t *testing.T) {
	presets := []VendorPreset{k06FixturePreset()}
	supports := func(vendor, model, wantSource string) {
		t.Helper()
		got := InferModelMetaIn(presets, vendor, model)
		if !got.SupportsReasoning || got.ReasoningUnknown || got.ReasoningSource != wantSource {
			t.Fatalf("%s/%s: 应判定支持推理（%s）: %+v", vendor, model, wantSource, got)
		}
	}
	unknown := func(vendor, model string) {
		t.Helper()
		got := InferModelMetaIn(presets, vendor, model)
		if got.SupportsReasoning || !got.ReasoningUnknown {
			t.Fatalf("%s/%s: 推不出就应是 unknown（既不说支持也不说不支持）: %+v", vendor, model, got)
		}
	}
	// 名称里的推理标识（与厂商无关）。
	for _, m := range []string{"deepseek-reasoner", "deepseek-r1", "deepseek-r1-distill-qwen-32b", "kimi-k2-thinking",
		"qwen3-235b-a22b-thinking-2507", "qwq-32b", "o1-preview", "o1-mini", "o3-mini", "o4-mini", "DeepSeek-Reasoner"} {
		supports("别家", m, ReasoningSourceModelName)
	}
	// 厂商文档标为推理模型。
	supports("Fixt", "gamma-reasoner", ReasoningSourceVendorDoc)
	// 推不出：不猜。
	for _, m := range []string{"deepseek-chat", "llama-3.3-70b-instruct", "gpt-4o", "glm-4.5-air", "r1x", "a-r1f", "claude-sonnet-4-5"} {
		unknown("别家", m)
	}
	unknown("Fixt", "alpha")
	// 名称规则与厂商是否标注无关：名字里有推理标识就按名称判定。
	supports("Fixt", "gamma-reasoner-2", ReasoningSourceModelName)

	// 空模型名：全 unknown。
	got := InferModelMetaIn(presets, "Fixt", "  ")
	if got.Model != "" || got.ContextWindow != 0 || got.SupportsReasoning || !got.ReasoningUnknown {
		t.Fatalf("空模型名应回全 unknown: %+v", got)
	}
	// 纯函数：不改入参。
	before := VendorPreset{Vendor: presets[0].Vendor, Models: append([]string(nil), presets[0].Models...), DefaultModel: presets[0].DefaultModel, ContextWindow: presets[0].ContextWindow}
	InferModelMetaIn(presets, "Fixt", "alpha-128k")
	if len(presets[0].Models) != len(before.Models) || presets[0].Models[0] != before.Models[0] ||
		presets[0].DefaultModel != before.DefaultModel || presets[0].ContextWindow != before.ContextWindow {
		t.Fatalf("推断不应修改入参: %+v", presets[0])
	}
}
