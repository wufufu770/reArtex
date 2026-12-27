package report

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

// 发现页「导出」用的渲染:把一批 findings 表行渲染成汇总 Markdown、单条 Markdown、
// 或 CSV。JSON 由 server 层直接用 DTO 序列化,不在此处。

// ExportGeneratedAt 由一批 findings 的最大 CreatedAt 确定性派生导出时间（UTC）。
// 同批 findings 无论何时触发导出都得到同一时间；空集合返回固定零值。
// 导出链的 generatedAt/now 入参保留以兼容既有调用方，但不再采用外部墙钟时间。
func ExportGeneratedAt(fs []*db.DBFinding) time.Time {
	var maxAt time.Time
	for _, f := range fs {
		if f == nil {
			continue
		}
		if f.CreatedAt.After(maxAt) {
			maxAt = f.CreatedAt
		}
	}
	return maxAt.UTC()
}

// sortFindingsForExport 按严重等级降序、再按时间倒序排,与汇总报告的分组一致；
// 同等级同 created_at（同事务批量写入）时用 ID 倒序兜底，保证字节可复现。
func sortFindingsForExport(fs []*db.DBFinding) {
	sort.SliceStable(fs, func(i, j int) bool {
		ri, rj := sevRank[fs[i].Severity], sevRank[fs[j].Severity]
		if ri != rj {
			return ri < rj // sevRank 越小越严重
		}
		if !fs[i].CreatedAt.Equal(fs[j].CreatedAt) {
			return fs[i].CreatedAt.After(fs[j].CreatedAt)
		}
		return fs[i].ID > fs[j].ID
	})
}

// findingTitle 取漏洞可读标题:名称 → 类别 → 「未分类」。
func findingTitle(f *db.DBFinding) string {
	return nz(f.Name, nz(f.VulnClass, "未分类"))
}

// FindingsMarkdown 把一批 findings 整合成一份汇总报告(摘要 + 按严重等级分组,
// 每条含类别/状态/所属任务/证据/详细报告)。
func FindingsMarkdown(fs []*db.DBFinding, generatedAt time.Time) string {
	generatedAt = ExportGeneratedAt(fs)
	items := append([]*db.DBFinding(nil), fs...)
	sortFindingsForExport(items)

	var b strings.Builder
	b.WriteString("# 漏洞发现汇总报告\n\n")
	fmt.Fprintf(&b, "- **生成时间**：%s\n", generatedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- **发现总数**：%d 个\n\n", len(items))

	// 摘要:各严重等级计数。
	counts := map[string]int{}
	for _, f := range items {
		counts[f.Severity]++
	}
	b.WriteString("## 摘要\n\n")
	b.WriteString("| 严重等级 | 数量 |\n| --- | --- |\n")
	for _, s := range []struct{ key, label string }{
		{"critical", "严重"}, {"high", "高危"}, {"medium", "中危"}, {"low", "低危"},
	} {
		fmt.Fprintf(&b, "| %s | %d |\n", s.label, counts[s.key])
	}
	b.WriteString("\n")

	if len(items) == 0 {
		b.WriteString("_无匹配的漏洞。_\n")
		return b.String()
	}

	b.WriteString("## 漏洞明细\n\n")
	for i, f := range items {
		fmt.Fprintf(&b, "### %d. [%s] %s\n\n", i+1, strings.ToUpper(nz(f.Severity, "info")), findingTitle(f))
		if f.VulnClass != "" {
			fmt.Fprintf(&b, "- **类别**：%s\n", f.VulnClass)
		}
		fmt.Fprintf(&b, "- **状态**：%s\n", nz(f.Status, "pending"))
		if label := findingDimensionLabel(f); label != "" {
			fmt.Fprintf(&b, "- **分级**：%s\n", label)
		}
		if desc := strings.TrimSpace(f.TaskDescription); desc != "" {
			fmt.Fprintf(&b, "- **所属任务**：%s\n", desc)
		}
		fmt.Fprintf(&b, "- **发现时间**：%s\n\n", f.CreatedAt.Format("2006-01-02 15:04:05"))
		if s := strings.TrimSpace(f.Summary); s != "" {
			fmt.Fprintf(&b, "%s\n\n", s)
		}
		if e := strings.TrimSpace(f.Evidence); e != "" {
			fmt.Fprintf(&b, "**证据：**\n\n```\n%s\n```\n\n", e)
		}
		if repro := FindingReproductionMarkdown(f); repro != "" {
			b.WriteString(repro)
			b.WriteString("\n")
		}
		if rep := strings.TrimSpace(f.Report); rep != "" {
			b.WriteString("**详细报告：**\n\n")
			b.WriteString(rep)
			b.WriteString("\n\n")
		}
		b.WriteString(findingTrafficMarkdown(f, false))
		b.WriteString("---\n\n")
	}
	return b.String()
}

// SingleFindingMarkdown 渲染单条漏洞为一份独立 Markdown(用于「一漏洞一文件」打包)。
func SingleFindingMarkdown(f *db.DBFinding, generatedAt time.Time) string {
	generatedAt = ExportGeneratedAt([]*db.DBFinding{f})
	var b strings.Builder
	fmt.Fprintf(&b, "# [%s] %s\n\n", strings.ToUpper(nz(f.Severity, "info")), findingTitle(f))
	if f.VulnClass != "" {
		fmt.Fprintf(&b, "- **类别**：%s\n", f.VulnClass)
	}
	fmt.Fprintf(&b, "- **严重等级**：%s\n", nz(f.Severity, "info"))
	if label := findingDimensionLabel(f); label != "" {
		fmt.Fprintf(&b, "- **分级**：%s\n", label)
	}
	fmt.Fprintf(&b, "- **状态**：%s\n", nz(f.Status, "pending"))
	if desc := strings.TrimSpace(f.TaskDescription); desc != "" {
		fmt.Fprintf(&b, "- **所属任务**：%s\n", desc)
	}
	fmt.Fprintf(&b, "- **发现时间**：%s\n", f.CreatedAt.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- **生成时间**：%s\n\n", generatedAt.Format("2006-01-02 15:04:05"))
	if s := strings.TrimSpace(f.Summary); s != "" {
		fmt.Fprintf(&b, "## 概述\n\n%s\n\n", s)
	}
	if e := strings.TrimSpace(f.Evidence); e != "" {
		fmt.Fprintf(&b, "## 证据\n\n```\n%s\n```\n\n", e)
	}
	if repro := FindingReproductionMarkdown(f); repro != "" {
		b.WriteString(repro)
		b.WriteString("\n")
	}
	if rep := strings.TrimSpace(f.Report); rep != "" {
		b.WriteString("## 详细报告\n\n")
		b.WriteString(rep)
		b.WriteString("\n")
	}
	b.WriteString(findingTrafficMarkdown(f, true))
	return b.String()
}

var unsafeFilenameChars = regexp.MustCompile(`[^\p{Han}\p{L}\p{N}._-]+`)

// FindingFilename 为「一漏洞一文件」生成安全的 .md 文件名,形如
// `critical_SQL注入_#123.md`。去掉路径分隔符与控制字符,避免 zip 内非法路径；
// 长度超限按 UTF-8 rune 边界截断前缀并保留 `_#<id>` 唯一后缀,避免切坏汉字或
// 丢失唯一后缀导致同批次文件互相覆盖。
func FindingFilename(f *db.DBFinding) string {
	sev := nz(f.Severity, "info")
	title := findingTitle(f)
	suffix := fmt.Sprintf("_#%d", f.ID)
	prefix := fmt.Sprintf("%s_%s", sev, title)
	prefix = unsafeFilenameChars.ReplaceAllString(prefix, "_")
	prefix = strings.Trim(prefix, "._")
	// 防御性:再剥一层路径,杜绝 zip slip。
	if prefix != "" {
		prefix = path.Base(prefix)
	}
	const maxNameBytes = 120
	if limit := maxNameBytes - len(suffix); limit <= 0 {
		prefix = ""
	} else if len(prefix) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(prefix[cut]) {
			cut--
		}
		prefix = prefix[:cut]
	}
	prefix = strings.TrimRight(prefix, "._")
	if prefix == "" {
		prefix = "finding"
	}
	return prefix + suffix + ".md"
}

// FindingsCSV 把一批 findings 渲染成 CSV(带 UTF-8 BOM,便于 Excel 正确识别中文)。
// 不含大段 report/evidence 全文,只放摘要类字段;需要全文用 Markdown/JSON 导出。
func FindingsCSV(fs []*db.DBFinding) []byte {
	items := append([]*db.DBFinding(nil), fs...)
	sortFindingsForExport(items)

	var buf bytes.Buffer
	buf.WriteString("\xEF\xBB\xBF") // UTF-8 BOM
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"ID", "名称", "类别", "严重等级", "状态", "所属任务", "发现时间", "概述", "流量证据数量", "流量证据ID", "影响层级", "证据等级", "证据不足"})
	for _, f := range items {
		impact, evidence, insuff := findingExportLevels(f)
		_ = w.Write([]string{
			fmt.Sprintf("%d", f.ID),
			findingTitle(f),
			f.VulnClass,
			nz(f.Severity, "info"),
			nz(f.Status, "pending"),
			f.TaskDescription,
			f.CreatedAt.Format("2006-01-02 15:04:05"),
			strings.TrimSpace(f.Summary),
			fmt.Sprint(len(f.TrafficBindings)),
			findingTrafficIDs(f),
			impact,
			evidence,
			insuff,
		})
	}
	w.Flush()
	return buf.Bytes()
}

func findingTrafficIDs(f *db.DBFinding) string {
	ids := make([]string, 0, len(f.TrafficBindings))
	for _, b := range f.TrafficBindings {
		ids = append(ids, fmt.Sprint(b.ID))
	}
	return strings.Join(ids, ",")
}

func findingTrafficMarkdown(f *db.DBFinding, attachments bool) string {
	stale := f.Report != "" && f.EvidenceVersion != f.ReportEvidenceVersion
	if len(f.TrafficBindings) == 0 && !stale {
		return ""
	}
	var out strings.Builder
	out.WriteString("\n## 关联流量证据\n\n")
	fmt.Fprintf(&out, "证据版本：%d；绑定数量：%d。\n\n", f.EvidenceVersion, len(f.TrafficBindings))
	if stale {
		out.WriteString("证据已变更，详细报告待更新。\n\n")
	}
	for i, b := range f.TrafficBindings {
		step := ""
		if b.StepIndex > 0 {
			step = fmt.Sprintf("步骤 %d · ", b.StepIndex)
		}
		fmt.Fprintf(&out, "%d. **%s证据 #%d · %s** — `%s %s`，状态码 %d\n", i+1, step, b.ID, b.Role, b.Snapshot.Method, strings.ReplaceAll(b.Snapshot.URL, "`", "%60"), b.Snapshot.Status)
		note := strings.TrimSpace(b.Note)
		if caption := ReproductionStepCaption(f.Reproduction, b.StepIndex); caption != "" && (note == "" || !strings.Contains(note, caption)) {
			if note != "" {
				note += " · " + caption
			} else {
				note = caption
			}
		}
		if note != "" {
			fmt.Fprintf(&out, "   %s\n", strings.ReplaceAll(note, "\n", "\n   "))
		}
		fmt.Fprintf(&out, "   [请求报文](evidence/%d/%d/request.http) · [响应报文](evidence/%d/%d/response.http) · [重放模板](evidence/%d/%d/replay.http)\n",
			f.ID, b.ID, f.ID, b.ID, f.ID, b.ID)
		if attachments {
			fmt.Fprintf(&out, "   相对路径：`evidence/%d/%d/request.http`\n", f.ID, b.ID)
		}
	}
	out.WriteString("\n")
	return out.String()
}

// findingExportLevels 把三维分级收成导出用的三列。两级都还是 0（未扫描的旧结构）时留空，
// 避免把零值写成 L0。库里的行默认至少是 1。
func findingExportLevels(f *db.DBFinding) (impact, evidence, insuff string) {
	if f == nil || (f.ImpactLevel < 1 && f.EvidenceLevel < 1) {
		return "", "", ""
	}
	impactN, evidenceN := f.ImpactLevel, f.EvidenceLevel
	if impactN < 1 {
		impactN = 1
	}
	if evidenceN < 1 {
		evidenceN = 1
	}
	insuff = "否"
	if !db.EvidenceSufficient(f.Severity, evidenceN) {
		insuff = "是"
	}
	return fmt.Sprintf("%d", impactN), fmt.Sprintf("%d", evidenceN), insuff
}

// findingDimensionLabel 是给人读的一行分级。未分级时返回空串。
func findingDimensionLabel(f *db.DBFinding) string {
	impact, evidence, insuff := findingExportLevels(f)
	if impact == "" {
		return ""
	}
	label := fmt.Sprintf("影响 L%s；证据 L%s", impact, evidence)
	if insuff == "是" {
		label += "（证据不足）"
	}
	return label
}
