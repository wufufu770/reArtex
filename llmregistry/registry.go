// Package llmregistry 是 LLM 厂商预设注册表（K-06，0.15.232）与模型元数据推断。
//
// 定位：**纯数据 + 查表函数**，不含任何网络/IO 逻辑。业务代码只经 PresetFor /
// InferModelMeta 取数——厂商名与模型名不许硬编码进业务逻辑（卡面纪律），改预设
// 只改数据文件。
//
// 落点说明：卡面写的是 llm/presets.go。仓库没有自有的顶层 llm 包——agent/provider.go
// 导入的 llm 是 Tier-0 锁定的 third_party/norma/llm；再建一个同名包会和它在几十个
// 文件的 import 上撞名，所以落在本包（已登记差异）。
package llmregistry

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// 请求形态：现役 provider（agent.ConfigFrom）支持的三种。预设靠它把「厂商」映射到
// 请求形态；AuthHeader 只是给人看的说明——请求头实际怎么发由 provider 的形态决定。
const (
	FormatOpenAI          = "openai"
	FormatOpenAIResponses = "openai-responses"
	FormatAnthropic       = "anthropic"
)

// VendorPreset 是一家厂商的预设。
type VendorPreset struct {
	Vendor        string   `json:"vendor"` // 规范 id（小写英文），业务代码只用它查表
	VendorZH      string   `json:"vendor_zh"`
	BaseURL       string   `json:"base_url"`
	AuthHeader    string   `json:"auth_header"` // 如 Authorization: Bearer
	Format        string   `json:"format"`      // openai | openai-responses | anthropic
	Models        []string `json:"models"`
	DefaultModel  string   `json:"default_model"`
	ContextWindow int      `json:"context_window"` // 厂商对外统一口径的窗口；0 = 未知，不猜
	// ReasoningModels 是文档明确标为推理/思考模型的条目（Models 的子集）。
	ReasoningModels []string `json:"reasoning_models,omitempty"`
	Source          string   `json:"source,omitempty"` // 数据出处（官方文档）
}

var errNoPresets = errors.New("预设表为空")

// ValidatePresets 校验一张预设表：vendor 唯一且非空、base_url 合法（http(s)、有主机、
// 不带凭据/查询串）、形态在枚举内、模型列表非空且无重复、默认模型在列表内、窗口
// 非负。启动期（init）对内置表跑一次，任何一条不合规直接让进程起不来——预设写错
// 应该在测试与启动时暴露，而不是等操作者选到那一家才发现。
func ValidatePresets(presets []VendorPreset) error {
	if len(presets) == 0 {
		return errNoPresets
	}
	seen := make(map[string]bool, len(presets))
	for i, p := range presets {
		vendor := strings.TrimSpace(p.Vendor)
		if vendor == "" || vendor != p.Vendor {
			return fmt.Errorf("第 %d 条：vendor 为空或首尾带空白", i)
		}
		key := strings.ToLower(vendor)
		if seen[key] {
			return fmt.Errorf("第 %d 条：vendor %q 重复", i, p.Vendor)
		}
		seen[key] = true
		if strings.TrimSpace(p.VendorZH) == "" {
			return fmt.Errorf("%s：vendor_zh 为空", p.Vendor)
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%s：base_url %q 不是合法的 http(s) 地址", p.Vendor, p.BaseURL)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("%s：base_url 不得带凭据、查询串或片段", p.Vendor)
		}
		if strings.TrimSpace(p.AuthHeader) == "" {
			return fmt.Errorf("%s：auth_header 为空", p.Vendor)
		}
		switch p.Format {
		case FormatOpenAI, FormatOpenAIResponses, FormatAnthropic:
		default:
			return fmt.Errorf("%s：format %q 不在枚举内", p.Vendor, p.Format)
		}
		if len(p.Models) == 0 {
			return fmt.Errorf("%s：模型列表为空", p.Vendor)
		}
		models := make(map[string]bool, len(p.Models))
		for _, m := range p.Models {
			if m == "" || m != strings.TrimSpace(m) {
				return fmt.Errorf("%s：模型名 %q 为空或首尾带空白", p.Vendor, m)
			}
			if models[m] {
				return fmt.Errorf("%s：模型 %q 重复", p.Vendor, m)
			}
			models[m] = true
		}
		if !models[p.DefaultModel] {
			return fmt.Errorf("%s：默认模型 %q 不在模型列表内", p.Vendor, p.DefaultModel)
		}
		for _, m := range p.ReasoningModels {
			if !models[m] {
				return fmt.Errorf("%s：推理模型 %q 不在模型列表内", p.Vendor, m)
			}
		}
		if p.ContextWindow < 0 {
			return fmt.Errorf("%s：context_window 为负", p.Vendor)
		}
	}
	return nil
}

// PresetFor 按厂商名查预设（不分大小写）。回的是深拷贝——调用方改不动内置表
// （模型列表也克隆：浅拷贝的切片仍共享底层数组）。
func PresetFor(vendor string) (*VendorPreset, bool) {
	return presetIn(VendorPresets, vendor)
}

func presetIn(presets []VendorPreset, vendor string) (*VendorPreset, bool) {
	vendor = strings.ToLower(strings.TrimSpace(vendor))
	for i := range presets {
		if strings.ToLower(presets[i].Vendor) == vendor {
			p := presets[i]
			p.Models = slices.Clone(p.Models)
			p.ReasoningModels = slices.Clone(p.ReasoningModels)
			return &p, true
		}
	}
	return nil, false
}

func init() {
	if err := ValidatePresets(VendorPresets); err != nil {
		panic("llmregistry: 内置厂商预设不合规：" + err.Error())
	}
}
