package agent

// PREFLIGHT-FINDING-1：只读 finding 预检。与 report_finding 共用同一组纯判定函数，
// 但不落库、不计数、不触发复核队列；模型可在长 evidence 组装阶段先自检，避免
// 「整段证据写完 → 被拒 → 改道 record_fact」造成的返工与 token 浪费。

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/tool"
)

type findingPreflightCheck struct {
	Name    string `json:"name"`
	Pass    bool   `json:"pass"`
	Code    string `json:"code,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Suggest string `json:"suggest,omitempty"`
	Warning bool   `json:"warning,omitempty"`
}

type findingPreflightOutput struct {
	Pass    bool                    `json:"pass"`
	Checks  []findingPreflightCheck `json:"checks"`
	Warning string                  `json:"warning,omitempty"`
}

func (t *ToolSet) findingPreflight() tool.CoreTool {
	return readTool("finding_preflight",
		"只读预检 report_finding 入参是否满足确定性质量门（不写库、不登记漏洞）。"+
			"在整理长 evidence 前调用可提前发现：severity 非法、证据过短、结论自否、硬编码利用未证明、越权未声明执行身份、命名不符合三段式（告警）。"+
			"返回 pass=true 才调用 report_finding；否则按 checks 的 suggest 补齐，或改道 record_fact。",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"evidence":  map[string]any{"type": "string", "description": "可验证证据全文（含请求/响应/命令输出）"},
				"name":      map[string]any{"type": "string", "description": "漏洞名称（建议 {系统}-{接口}-{漏洞类型}）"},
				"summary":   map[string]any{"type": "string", "description": "危害结论陈述"},
				"vulnclass": map[string]any{"type": "string", "description": "漏洞类别"},
				"severity":  map[string]any{"type": "string", "description": "critical|high|medium|low|info"},
				"reproduction": map[string]any{"type": "object", "description": "可选：分步复现配方（与 report_finding 同源校验，只读不落库）",
					"properties": map[string]any{
						"entry_point":   map[string]any{"type": "string"},
						"prerequisites": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"steps": map[string]any{"type": "array", "items": map[string]any{"type": "object",
							"properties": map[string]any{
								"request":  map[string]any{"type": "string"},
								"response": map[string]any{"type": "string"},
								"expected": map[string]any{"type": "string"},
								"proves":   map[string]any{"type": "string"},
							}, "required": []string{"request"}}},
						"provenance": map[string]any{"type": "string"},
					}},
			},
			"required": []string{"evidence", "name", "summary", "vulnclass", "severity"},
		},
		func(_ context.Context, in json.RawMessage) (tool.Result, error) {
			var a struct {
				Evidence     string          `json:"evidence"`
				Name         string          `json:"name"`
				Summary      string          `json:"summary"`
				VulnClass    string          `json:"vulnclass"`
				Severity     string          `json:"severity"`
				Reproduction json.RawMessage `json:"reproduction"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return tool.Errorf(err.Error()), nil
			}
			out := findingPreflightOutput{Pass: true}
			asCheck := func(name string, r FindingGateResult, warning bool) {
				c := findingPreflightCheck{Name: name, Pass: r.Pass, Code: r.Code, Reason: r.Reason, Suggest: r.Suggest, Warning: warning}
				out.Checks = append(out.Checks, c)
				if !r.Pass && !warning {
					out.Pass = false
				}
				if !r.Pass && warning && out.Warning == "" {
					out.Warning = r.Reason + "。" + r.Suggest
				}
			}
			asCheck("severity", FindingGateResult{
				Pass: db.ValidSeverity(a.Severity), Code: "severity_invalid",
				Reason:  "severity 必须是 critical|high|medium|low|info 之一",
				Suggest: "纯信息泄露/无凭据暴露/侦察线索一律 info；拿不准降一档",
			}, false)
			// 预检一次列全所有阻塞项（report_finding 仍按 R1→R2→R4 短路执行，判定逐条同源）。
			asCheck("evidence_length", evaluateEvidenceLength(a.Evidence), false)
			asCheck("self_negation", evaluateSelfNegation(a.Summary), false)
			asCheck("exploit_proof", evaluateExploitProof(a.Evidence, a.Name, a.VulnClass), false)
			asCheck("authority_identity", evaluateFindingAuthority(a.VulnClass, a.Name, a.Evidence), false)
			asCheck("naming", evaluateFindingName(a.Name), true)
			// reproduction 只做只读结构自检，复用 db.ValidateReproduction；
			// 不计数、不落库、不影响任何闸门指标或等级裁决。
			if r := bytes.TrimSpace(a.Reproduction); len(r) > 0 && !bytes.Equal(r, []byte("null")) {
				if _, err := db.ValidateReproduction(a.Reproduction); err != nil {
					asCheck("reproduction", FindingGateResult{
						Pass:    false,
						Code:    "reproduction_invalid",
						Reason:  err.Error(),
						Suggest: "按 schema 填写 entry_point/prerequisites/steps/provenance，逐字取自真实执行，request 写标准 HTTP 报文而非 curl",
					}, false)
				} else {
					out.Checks = append(out.Checks, findingPreflightCheck{Name: "reproduction", Pass: true})
				}
			}
			raw, _ := json.Marshal(out)
			return tool.Text(string(raw)), nil
		},
	)
}
