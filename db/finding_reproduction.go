package db

// REPRO-SCHEMA-1：结构化复现配方类型、幂等 DDL 与确定性有界校验。
// reproduction 只是证据的「形状」，不是放行凭证：不参与 finding_gate、SoD、
// evidence_status、evidence_level 或验证队列的任何裁决。

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
)

const (
	MaxReproductionBytes    = 512 << 10 // 整段 JSON 上限
	MaxReproSteps           = 50
	MaxReproPrerequisites   = 20
	MaxReproEntryPointRunes = 2048
	MaxReproProvenanceRunes = 2048
	MaxReproPrerequisiteLen = 1024
	MaxReproRequestBytes    = 64 << 10
	MaxReproResponseBytes   = 64 << 10
	MaxReproExpectedRunes   = 4096
	MaxReproProvesRunes     = 4096
)

// ErrReproductionInvalid 表示 reproduction 结构/长度不合规，不得落库。
var ErrReproductionInvalid = errors.New("reproduction 结构或长度不合规")

type Reproduction struct {
	EntryPoint    string      `json:"entry_point,omitempty"`
	Prerequisites []string    `json:"prerequisites,omitempty"`
	Steps         []ReproStep `json:"steps"`
	Provenance    string      `json:"provenance,omitempty"`
}

type ReproStep struct {
	Request  string `json:"request"`
	Response string `json:"response,omitempty"`
	Expected string `json:"expected,omitempty"`
	Proves   string `json:"proves,omitempty"`
}

//go:embed schema_reproduction.sql
var reproductionSchemaSQL string

var reproductionSchemaReady sync.Map

// EnsureFindingReproductionSchema 幂等补上 findings.reproduction 列。
func (d *DB) EnsureFindingReproductionSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := reproductionSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(reproductionSchemaSQL); err != nil {
		return fmt.Errorf("应用 finding reproduction schema 失败: %w", err)
	}
	reproductionSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ValidateReproduction 校验并返回规范化 JSON（nil 表示缺省/空，等价不落列）。
// 拒绝未知字段，避免模型随手塞入垃圾键；长度按字节（报文）或 rune（文案）分别限界。
func ValidateReproduction(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) > MaxReproductionBytes {
		return nil, fmt.Errorf("%w: 超过 %d 字节上限", ErrReproductionInvalid, MaxReproductionBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var r Reproduction
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrReproductionInvalid, err)
	}
	if len(r.Steps) > MaxReproSteps {
		return nil, fmt.Errorf("%w: 复现步骤超过 %d 步", ErrReproductionInvalid, MaxReproSteps)
	}
	if len(r.Prerequisites) > MaxReproPrerequisites {
		return nil, fmt.Errorf("%w: 前置条件超过 %d 条", ErrReproductionInvalid, MaxReproPrerequisites)
	}
	for _, p := range r.Prerequisites {
		if len([]rune(p)) > MaxReproPrerequisiteLen {
			return nil, fmt.Errorf("%w: 单条前置条件超过 %d 字", ErrReproductionInvalid, MaxReproPrerequisiteLen)
		}
	}
	if len([]rune(r.EntryPoint)) > MaxReproEntryPointRunes || len([]rune(r.Provenance)) > MaxReproProvenanceRunes {
		return nil, fmt.Errorf("%w: 入口点或来源说明超长", ErrReproductionInvalid)
	}
	for i, s := range r.Steps {
		if len(s.Request) > MaxReproRequestBytes || len(s.Response) > MaxReproResponseBytes {
			return nil, fmt.Errorf("%w: 步骤 %d 的请求或响应超过 %d 字节", ErrReproductionInvalid, i+1, MaxReproRequestBytes)
		}
		if len([]rune(s.Expected)) > MaxReproExpectedRunes || len([]rune(s.Proves)) > MaxReproProvesRunes {
			return nil, fmt.Errorf("%w: 步骤 %d 的预期或证明说明超长", ErrReproductionInvalid, i+1)
		}
	}
	out, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrReproductionInvalid, err)
	}
	return out, nil
}

// SetFindingReproduction 单独更新 reproduction（供后续人工/只读校验链路使用）。
func (d *DB) SetFindingReproduction(id int64, raw json.RawMessage) error {
	norm, err := ValidateReproduction(raw)
	if err != nil {
		return err
	}
	if err := d.EnsureFindingReproductionSchema(); err != nil {
		return err
	}
	_, err = d.Exec(`UPDATE findings SET reproduction=$1 WHERE id=$2`, norm, id)
	return err
}
