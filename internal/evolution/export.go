package evolution

import (
	"encoding/json"
	"errors"
	"fmt"
)

// export（卡 CRSI-06：4.3 SIM 规范 JSON 导出格式）。
//
// SIM 主账本的关系表是权威存储（CRSI-05）；本文件是规范 JSON 导出/导入合同
// ——卡面原话「另提供规范 JSON 导出/导入用于版本迁移」。格式键
// reartex_sim.v1 冻结；导入侧强制校验 format 键（版本迁移丢格式键=整个文件
// 不可信，宁可拒绝）。

// SIMFormatV1 是规范导出格式键（卡面示例原文）。
const SIMFormatV1 = "reartex_sim.v1"

// ErrFormatMismatch 是导入文件格式键不符（缺键/它版本）。
var ErrFormatMismatch = errors.New("SIM 导出格式键不符（应为 " + SIMFormatV1 + "）")

// SIMLineage 是跨 run 迁移的世系头（卡面 lineage 四字段 + contract 版本）。
type SIMLineage struct {
	SourceRun        string `json:"source_run"`
	TargetRun        string `json:"target_run"`
	SourceHarnessSHA string `json:"source_harness_sha"`
	TargetBaseSHA    string `json:"target_base_sha"`
	ContractVersion  string `json:"contract_version"`
}

// SIMProblemExport 是导出文件里的单个根因条目（卡面 problems[] 形状：内嵌
// context 与 attempts，不同于关系表的正交三表）。
type SIMProblemExport struct {
	ID            string             `json:"id"`
	RootCause     string             `json:"root_cause"`
	Category      string             `json:"category"`
	ComponentTags []string           `json:"component_tags"`
	Context       map[string]any     `json:"context"`
	Attempts      []SIMAttemptExport `json:"attempts"`
}

// SIMAttemptExport 是导出条目里的单次尝试（卡面 attempts[] 形状）。
type SIMAttemptExport struct {
	Round     int      `json:"round"`
	Accepted  bool     `json:"accepted"`
	What      string   `json:"what"`
	Files     []string `json:"files"`
	Predicted []string `json:"predicted"`
	Fixed     []string `json:"fixed"`
	Missed    []string `json:"missed"`
	Regressed []string `json:"regressed"`
	Passed    int      `json:"passed"`
	Total     int      `json:"total"`
	Domain    string   `json:"domain"`
}

// SIMExportV1 是规范导出文件顶层形状（format 键 + lineage + problems[]）。
type SIMExportV1 struct {
	Format   string             `json:"format"`
	Lineage  SIMLineage         `json:"lineage"`
	Problems []SIMProblemExport `json:"problems"`
}

// ExportSIM 把条目集收成规范 JSON（format 键由本函数写入，不由调用方传——
// 版本迁移文件的自描述键不给篡改口）。
func ExportSIM(lineage SIMLineage, problems []SIMProblemExport) ([]byte, error) {
	out := SIMExportV1{Format: SIMFormatV1, Lineage: lineage, Problems: problems}
	for i, p := range problems {
		if err := validateExportProblem(p); err != nil {
			return nil, fmt.Errorf("problems[%d]: %w", i, err)
		}
	}
	return json.MarshalIndent(out, "", "  ")
}

// ImportSIM 读规范 JSON：format 键不符直接拒绝（ErrFormatMismatch）；条目
// 校验与导出同闸（导出的文件必须能原样读回）。
func ImportSIM(data []byte) (*SIMExportV1, error) {
	var out SIMExportV1
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("SIM 导出解析失败: %w", err)
	}
	if out.Format != SIMFormatV1 {
		return nil, ErrFormatMismatch
	}
	for i, p := range out.Problems {
		if err := validateExportProblem(p); err != nil {
			return nil, fmt.Errorf("problems[%d]: %w", i, err)
		}
	}
	return &out, nil
}

// validateExportProblem 是条目级校验（导入/导出同闸）：id/根因/类别非空、
// attempt 统计不越界（passed > total = 坏账拒收）。
func validateExportProblem(p SIMProblemExport) error {
	if p.ID == "" || p.RootCause == "" || p.Category == "" {
		return errors.New("缺 id/root_cause/category")
	}
	for j, a := range p.Attempts {
		if a.Passed > a.Total {
			return fmt.Errorf("attempts[%d]: passed %d > total %d（统计坏账）", j, a.Passed, a.Total)
		}
	}
	return nil
}
