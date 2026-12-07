package evolution

import (
	"errors"
	"strings"
	"testing"
)

// cardExampleJSON 是卡 CRSI-06 的卡面 JSON 示例（设计示例逐字做夹具；卡面
// 原话「字段按 reArtex 任务/工具/验证体系扩展」——本仓按该示例形状承载）。
const cardExampleJSON = `{
  "format": "reartex_sim.v1",
  "lineage": {
    "source_run": "crsi-2026-11-source-001",
    "target_run": "crsi-2026-11-model-transfer-002",
    "source_harness_sha": "<sha>",
    "target_base_sha": "<sha>",
    "contract_version": "reartex-agent-contract.v1"
  },
  "problems": [
    {
      "id": "P-0007",
      "root_cause": "主 agent 在工具失败后把模型推断当成验证结果",
      "category": "premature_completion_without_evidence",
      "component_tags": ["single_agent_loop", "verification", "prompt"],
      "context": {
        "policy_model": "<provider/model/version>",
        "task_classes": ["api_auth", "ssrf", "idor"],
        "harness_sha": "<sha>",
        "tool_contract_version": "tools.v12"
      },
      "attempts": [
        {
          "round": 4,
          "accepted": true,
          "what": "在完成判定前检查真实工具执行记录与证据引用",
          "files": ["agent/prompts/verification.md", "agent/completion.go"],
          "predicted": ["task-a", "task-b"],
          "fixed": ["task-a"],
          "missed": ["task-b"],
          "regressed": [],
          "passed": 18,
          "total": 20,
          "domain": "pentest-api"
        }
      ]
    }
  ]
}`

// TestImportCardExample 钉住卡面示例可原样导入且逐字段对位（format 键/世系
// 头/条目/尝试统计）。
func TestImportCardExample(t *testing.T) {
	sim, err := ImportSIM([]byte(cardExampleJSON))
	if err != nil {
		t.Fatalf("卡面示例应可导入: %v", err)
	}
	if sim.Format != SIMFormatV1 {
		t.Fatalf("format = %q, want %q", sim.Format, SIMFormatV1)
	}
	if sim.Lineage.SourceRun != "crsi-2026-11-source-001" ||
		sim.Lineage.TargetRun != "crsi-2026-11-model-transfer-002" ||
		sim.Lineage.ContractVersion != "reartex-agent-contract.v1" {
		t.Fatalf("lineage 回读漂移: %+v", sim.Lineage)
	}
	if len(sim.Problems) != 1 {
		t.Fatalf("problems 应 1 条: %d", len(sim.Problems))
	}
	p := sim.Problems[0]
	if p.ID != "P-0007" || p.Category != "premature_completion_without_evidence" {
		t.Fatalf("条目回读漂移: %+v", p)
	}
	if len(p.ComponentTags) != 3 || len(p.Attempts) != 1 {
		t.Fatalf("条目内嵌面漂移: tags=%d attempts=%d", len(p.ComponentTags), len(p.Attempts))
	}
	a := p.Attempts[0]
	if a.Round != 4 || !a.Accepted || a.Passed != 18 || a.Total != 20 ||
		len(a.Fixed) != 1 || len(a.Missed) != 1 {
		t.Fatalf("尝试统计回读漂移: %+v", a)
	}
}

// TestExportImportRoundTrip 钉住导出→导入往返稳定（格式键自写不给调用方
// 篡改口；导出文件能原样读回）。
func TestExportImportRoundTrip(t *testing.T) {
	lineage := SIMLineage{SourceRun: "run-a", TargetRun: "run-b",
		SourceHarnessSHA: "sha1", TargetBaseSHA: "sha2", ContractVersion: "cc-v1"}
	problems := []SIMProblemExport{{
		ID: "P-0001", RootCause: "重复枚举", Category: "loop_efficiency",
		ComponentTags: []string{"tool_selection"},
		Context:       map[string]any{"harness_sha": "sha1"},
		Attempts: []SIMAttemptExport{{
			Round: 1, Accepted: true, What: "重排工具组", Passed: 9, Total: 10,
		}},
	}}
	data, err := ExportSIM(lineage, problems)
	if err != nil {
		t.Fatalf("导出: %v", err)
	}
	if !strings.Contains(string(data), `"format": "reartex_sim.v1"`) {
		t.Fatalf("导出应自带 format 键: %s", string(data)[:80])
	}
	back, err := ImportSIM(data)
	if err != nil {
		t.Fatalf("导出文件应能原样读回: %v", err)
	}
	if back.Lineage != lineage || len(back.Problems) != 1 || back.Problems[0].ID != "P-0001" {
		t.Fatalf("往返漂移: %+v", back)
	}

	// 统计坏账导出侧拒绝。
	bad := []SIMProblemExport{problems[0]}
	bad[0].Attempts[0].Passed = 11
	if _, err := ExportSIM(lineage, bad); err == nil {
		t.Fatalf("passed>total 导出侧应拒")
	}
}

// TestImportRejectsFormatKey 钉住导入闸：缺 format 键/它版本键/统计坏账均拒
// （ErrFormatMismatch 哨兵可用 errors.Is 判）。
func TestImportRejectsFormatKey(t *testing.T) {
	if _, err := ImportSIM([]byte(`{"format":"other.v9","problems":[]}`)); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("它版本键应 ErrFormatMismatch: %v", err)
	}
	if _, err := ImportSIM([]byte(`{"problems":[]}`)); !errors.Is(err, ErrFormatMismatch) {
		t.Fatalf("缺 format 键应 ErrFormatMismatch: %v", err)
	}
	badStats := strings.Replace(cardExampleJSON, `"passed": 18,`, `"passed": 99,`, 1)
	sim, err := ImportSIM([]byte(badStats))
	if err == nil || sim != nil {
		t.Fatalf("统计坏账应拒: %v", err)
	}
}
