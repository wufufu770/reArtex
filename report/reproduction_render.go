package report

// REPRO-REPORT-1 / RC-4：结构化复现配方 → 确定性 Markdown 直通渲染。
// 纯函数、零 LLM、零 DB、零出网：findings.report 为空时导出也能完整呈现步骤
// 与逐字报文；已有人工 report 不被覆盖，两个段并列输出。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// ReproductionBindingIDs 按确定性顺序解析每个复现步骤对应的绑定 ID（1 基步骤号）：
// 优先取 reproduction.steps[].binding_ids（引用完整性只读输入），缺省回退
// finding_traffic_bindings[].step_index；同一步骤多个引用只取首个合法正值。
// 返回切片与 reproduction.steps 等长，0 表示该步未绑定流量。
func ReproductionBindingIDs(f *db.DBFinding) []int64 {
	if f == nil {
		return nil
	}
	var doc struct {
		Steps []struct {
			BindingIDs []json.RawMessage `json:"binding_ids"`
		} `json:"steps"`
	}
	if len(bytes.TrimSpace(f.Reproduction)) == 0 || json.Unmarshal(f.Reproduction, &doc) != nil {
		return nil
	}
	out := make([]int64, len(doc.Steps))
	byStep := map[int]int64{}
	for _, b := range f.TrafficBindings {
		if b.StepIndex > 0 && b.StepIndex <= len(out) {
			if _, exists := byStep[b.StepIndex]; !exists {
				byStep[b.StepIndex] = b.ID
			}
		}
	}
	for i, step := range doc.Steps {
		for _, raw := range step.BindingIDs {
			s := strings.TrimSpace(string(raw))
			if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
				s = s[1 : len(s)-1]
			}
			if id, err := strconv.ParseInt(s, 10, 64); err == nil && id > 0 {
				out[i] = id
				break
			}
		}
		if out[i] == 0 {
			out[i] = byStep[i+1]
		}
	}
	return out
}

// ReproductionMarkdown 把结构化复现配方渲染为确定性 Markdown：
// 入口点 / 前置条件 / 步骤 1..N（expected｜proves + 逐字 request/response +
// `evidence/<findingID>/<bindingID>/request.http` 相对路径）。
// stepBindingIDs 与步骤 1:1 对齐（下标 i = 第 i+1 步，0/越界 = 未绑定）。
// 空或非法 reproduction 返回 ""。
func ReproductionMarkdown(findingID int64, repro json.RawMessage, stepBindingIDs []int64) string {
	trimmed := bytes.TrimSpace(repro)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var r db.Reproduction
	if err := json.Unmarshal(trimmed, &r); err != nil {
		return ""
	}
	if r.EntryPoint == "" && len(r.Prerequisites) == 0 && len(r.Steps) == 0 && r.Provenance == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("## 复现过程\n\n")
	if ep := strings.TrimSpace(r.EntryPoint); ep != "" {
		fmt.Fprintf(&b, "**入口点**：%s\n\n", indentReproText(ep))
	}
	if len(r.Prerequisites) > 0 {
		b.WriteString("**前置条件**：\n\n")
		for i, p := range r.Prerequisites {
			if p = strings.TrimSpace(p); p != "" {
				fmt.Fprintf(&b, "%d. %s\n", i+1, indentReproText(p))
			}
		}
		b.WriteString("\n")
	}
	for i, step := range r.Steps {
		fmt.Fprintf(&b, "### 步骤 %d\n\n", i+1)
		if expected := strings.TrimSpace(step.Expected); expected != "" {
			fmt.Fprintf(&b, "**预期**：%s\n\n", indentReproText(expected))
		}
		if proves := strings.TrimSpace(step.Proves); proves != "" {
			fmt.Fprintf(&b, "**证明**：%s\n\n", indentReproText(proves))
		}
		if req := step.Request; strings.TrimSpace(req) != "" {
			b.WriteString("**请求报文**：\n\n")
			b.WriteString(reproCodeBlock(req))
			b.WriteString("\n")
		}
		if resp := step.Response; strings.TrimSpace(resp) != "" {
			b.WriteString("**响应报文**：\n\n")
			b.WriteString(reproCodeBlock(resp))
			b.WriteString("\n")
		}
		if i < len(stepBindingIDs) && stepBindingIDs[i] > 0 && findingID > 0 {
			id := stepBindingIDs[i]
			fmt.Fprintf(&b, "**流量引用**：`evidence/%d/%d/request.http` · [请求报文](evidence/%d/%d/request.http) · [响应报文](evidence/%d/%d/response.http) · [重放模板](evidence/%d/%d/replay.http)\n\n",
				findingID, id, findingID, id, findingID, id, findingID, id)
		}
	}
	if prov := strings.TrimSpace(r.Provenance); prov != "" {
		fmt.Fprintf(&b, "**来源**：%s\n\n", indentReproText(prov))
	}
	return b.String()
}

// FindingReproductionMarkdown 是 DBFinding → ReproductionMarkdown 的单源薄壳。
func FindingReproductionMarkdown(f *db.DBFinding) string {
	if f == nil {
		return ""
	}
	var doc struct {
		Steps []json.RawMessage `json:"steps"`
	}
	if len(bytes.TrimSpace(f.Reproduction)) == 0 || json.Unmarshal(f.Reproduction, &doc) != nil {
		return ""
	}
	return ReproductionMarkdown(f.ID, f.Reproduction, ReproductionBindingIDs(f))
}

// indentReproText 仅换行归一与缩进，保留文案原文（不截断、不改写）。
func indentReproText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n  ")
}

// reproCodeBlock 用足够长的反引号围栏逐字包住请求/响应，避免正文中的 ``` 提前闭合。
func reproCodeBlock(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimRight(s, "\n")
	fenceLen := 3
	for _, line := range strings.Split(s, "\n") {
		run, maxRun := 0, 0
		for _, r := range line {
			if r == '`' {
				run++
				if run > maxRun {
					maxRun = run
				}
			} else {
				run = 0
			}
		}
		if maxRun+1 > fenceLen {
			fenceLen = maxRun + 1
		}
	}
	fence := strings.Repeat("`", fenceLen)
	return fence + "http\n" + s + "\n" + fence + "\n"
}

// ReproductionStepCaption 从 reproduction 第 stepIndex（1 基）步确定性派生单行图注：
// 取 proves（空则 expected）首行，≤120 rune，格式「步骤N：<文案>」；
// 与 server.finding_annotate.deriveStepCaption 保持同一口径（纯函数、零 LLM）。
func ReproductionStepCaption(repro json.RawMessage, stepIndex int) string {
	if stepIndex <= 0 || len(bytes.TrimSpace(repro)) == 0 {
		return ""
	}
	var doc struct {
		Steps []struct {
			Expected string `json:"expected"`
			Proves   string `json:"proves"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(repro, &doc); err != nil || stepIndex > len(doc.Steps) {
		return ""
	}
	text := strings.TrimSpace(doc.Steps[stepIndex-1].Proves)
	if text == "" {
		text = strings.TrimSpace(doc.Steps[stepIndex-1].Expected)
	}
	text = strings.SplitN(strings.ReplaceAll(text, "\r", "\n"), "\n", 2)[0]
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", ""))
	if text == "" {
		return ""
	}
	prefix := fmt.Sprintf("步骤%d：", stepIndex)
	budget := 120 - len([]rune(prefix))
	if runes := []rune(text); len(runes) > budget {
		text = strings.TrimSpace(string(runes[:budget]))
	}
	if text == "" {
		return ""
	}
	return prefix + text
}
