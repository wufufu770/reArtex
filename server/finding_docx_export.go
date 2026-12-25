package server

// F-04（0.15.180）：findings 面的 pro docx 导出——
//   format=docx      合并单文档：封面（任务列表+严重度矩阵）/目录域/执行摘要/
//                    逐 finding 章（严重度序、同根因折叠带来源徽章）/合并修复
//                    路线图/附录。
//   format=docx-zip  一漏洞一 docx：父 finding（非 duplicate）各一份单漏洞
//                    pro docx（finding-<id>-<root_cause_key 前 8 位>.docx），
//                    同打 ZIP + manifest.json（name/sha256/size/format/
//                    source_report_ids，逐成员现算 SHA-256，接收方重算比对）。
//
// 卡面的 MergeIR/Export 注册表不另起包：repo 的 IR 就是 []*DBFinding（F-01
// 裁决），合并/折叠在导出层做，字节流由 F-03 的 docxBuilder 单源产出；正文
// 折叠只影响导出物，不改库内任何状态（E-04：标记是提议，合并是人权）。

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/report"
)

// exportManifestEntry manifest.json 成员行（卡面五键）。findings 模式下
// source_report_ids 语义 = 产生该文件的来源任务 id（报告中心合并模式 =
// 来源报告 id）。
type exportManifestEntry struct {
	Name            string  `json:"name"`
	SHA256          string  `json:"sha256"`
	Size            int64   `json:"size"`
	Format          string  `json:"format"`
	SourceReportIDs []int64 `json:"source_report_ids"`
}

func buildExportManifest(entries []exportManifestEntry) []byte {
	out, _ := json.MarshalIndent(map[string]any{
		"schema":  "artex.export-manifest.v1",
		"algo":    "sha256",
		"members": entries,
		"note":    "校验方法：对每个成员文件重算 SHA-256 并与 sha256 字段比对。",
	}, "", "  ")
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// docxKeep 折叠后进正文的 finding + 折进来的同根因行（来源徽章素材）。
type docxKeep struct {
	f       *db.DBFinding
	sameKey []*db.DBFinding
}

// collapseForDocx 折叠规则：duplicate 状态行不单独成章；root_cause_key 非空
// 且重复的只留首条（入参已是严重度序，首条=最严重），后续折进首条徽章。
// 折叠仅作用于导出物。
func collapseForDocx(fs []*db.DBFinding) ([]docxKeep, int) {
	var kept []docxKeep
	byKey := map[string]int{}
	collapsed := 0
	for _, f := range fs {
		if f.Status == db.FindingDuplicate {
			if f.RootCauseKey != "" {
				if i, ok := byKey[f.RootCauseKey]; ok {
					kept[i].sameKey = append(kept[i].sameKey, f)
				}
			}
			collapsed++
			continue
		}
		if f.RootCauseKey != "" {
			if i, ok := byKey[f.RootCauseKey]; ok {
				kept[i].sameKey = append(kept[i].sameKey, f)
				collapsed++
				continue
			}
			byKey[f.RootCauseKey] = len(kept)
		}
		kept = append(kept, docxKeep{f: f})
	}
	return kept, collapsed
}

// renderFindingsDocx 合并单文档 pro docx（format=docx）。
func (s *Server) renderFindingsDocx(fs []*db.DBFinding, now time.Time) ([]byte, error) {
	now = report.ExportGeneratedAt(fs)
	kept, collapsed := collapseForDocx(fs)

	// 封面素材：严重度计数 + 任务列表。
	counts := map[string]int{}
	taskNames := map[int64]string{}
	for _, f := range fs {
		counts[f.Severity]++
		if f.TaskID != nil {
			if _, ok := taskNames[*f.TaskID]; ok {
				continue
			}
			name := strings.TrimSpace(f.TaskDescription)
			if name == "" {
				name = "任务 " + strconv.FormatInt(*f.TaskID, 10)
			}
			if r := []rune(name); len(r) > 40 {
				name = string(r[:40]) + "…"
			}
			taskNames[*f.TaskID] = name
		}
	}
	var taskIDs []int64
	for id := range taskNames {
		taskIDs = append(taskIDs, id)
	}
	sort.Slice(taskIDs, func(i, j int) bool { return taskIDs[i] < taskIDs[j] })
	meta := [][2]string{
		{"生成时间", now.Format("2006-01-02 15:04")},
		{"发现总数", strconv.Itoa(len(fs))},
		{"覆盖任务", strconv.Itoa(len(taskIDs))},
	}
	if collapsed > 0 {
		meta = append(meta, [][2]string{{"折叠的同根因/重复标记", strconv.Itoa(collapsed)}}...)
	}

	b := newDocxBuilder()
	b.headerFooter("reArtex 渗透测试报告")
	b.cover("渗透测试合并报告", meta, counts)
	b.toc()

	b.heading(1, "执行摘要", "")
	if collapsed > 0 {
		b.para(fmt.Sprintf("本报告整合 %d 条发现（另有 %d 条同根因/重复标记折叠进对应章节，不重复计数——合并仍以系统内人工裁定为准）。", len(fs), collapsed))
	} else {
		b.para(fmt.Sprintf("本报告整合 %d 条发现。", len(fs)))
	}
	b.heading(2, "严重度矩阵", "")
	b.table([]string{"严重度", "数量"}, severityMatrixRows(counts))
	b.heading(2, "发现清单", "")
	listRows := make([][]string, 0, len(kept))
	for i, k := range kept {
		listRows = append(listRows, []string{
			strconv.Itoa(i + 1),
			docxSeverityCN(k.f.Severity),
			findingDocxTitle(k.f),
			taskNamesOf(k.f, taskNames),
		})
	}
	b.table([]string{"#", "严重度", "标题", "任务"}, listRows)

	b.heading(1, "发现明细", "")
	for i, k := range kept {
		if err := s.writeFindingChapter(b, k, i+1); err != nil {
			return nil, err
		}
	}

	b.heading(1, "修复路线图", "")
	roadRows := make([][]string, 0, len(kept))
	for _, k := range kept {
		roadRows = append(roadRows, []string{
			docxRoadmapPriority(k.f.Severity),
			findingDocxTitle(k.f),
			docxRoadmapSLA(k.f.Severity),
		})
	}
	b.table([]string{"优先级", "目标", "建议时限"}, roadRows)
	b.para("具体修复步骤见各章「详细报告」的修复建议节；修复完成后由验证队列自动发起复测确认（E-05）。")

	b.heading(1, "附录", "")
	b.heading(2, "方法说明", "")
	b.para(docxMethodNote)
	b.heading(2, "范围声明", "")
	b.para("本报告仅覆盖授权测试范围内的资产与发现，范围外资产未做任何探测；发现与任务范围的锚定由平台强制校验（越界整单拒绝）。")

	return b.build()
}

// severityMatrixRows 固定档序输出矩阵行（只带非零档）。
func severityMatrixRows(counts map[string]int) [][]string {
	rows := make([][]string, 0, 5)
	for _, sev := range []string{"critical", "high", "medium", "low", "info"} {
		if n, ok := counts[sev]; ok && n > 0 {
			rows = append(rows, []string{docxSeverityCN(sev), strconv.Itoa(n)})
		}
	}
	return rows
}

func findingDocxTitle(f *db.DBFinding) string {
	title := strings.TrimSpace(f.Name)
	if title == "" {
		title = f.VulnClass
	}
	if title == "" {
		title = "finding #" + strconv.FormatInt(f.ID, 10)
	}
	return title
}

func taskNamesOf(f *db.DBFinding, taskNames map[int64]string) string {
	if f.TaskID == nil {
		return "—"
	}
	if name, ok := taskNames[*f.TaskID]; ok && name != "" {
		return name
	}
	return "任务 " + strconv.FormatInt(*f.TaskID, 10)
}

// writeFindingChapter 合并文档里的单 finding 章：标题（严重度着色）/来源徽章/
// 证据状态标注/摘要/证据/详细报告/复测摘要。
func (s *Server) writeFindingChapter(b *docxBuilder, k docxKeep, num int) error {
	f := k.f
	title := findingDocxTitle(f)
	b.heading(2, fmt.Sprintf("%d. %s［%s］", num, title, docxSeverityCN(f.Severity)), f.Severity)
	if len(k.sameKey) > 0 {
		srcs := make([]string, 0, len(k.sameKey))
		for _, d := range k.sameKey {
			if d.TaskID != nil {
				srcs = append(srcs, "任务 "+strconv.FormatInt(*d.TaskID, 10))
			} else {
				srcs = append(srcs, "finding #"+strconv.FormatInt(d.ID, 10))
			}
		}
		keyHint := ""
		if r := []rune(f.RootCauseKey); len(r) > 8 {
			keyHint = string(r[:8])
		} else {
			keyHint = f.RootCauseKey
		}
		b.para("📌 同根因折叠（root_cause_key 前 8 位：" + keyHint + "）来源：" + strings.Join(srcs, "、"))
	}
	if f.EvidenceStatus == "unverified" {
		b.para("⚠ 证据状态：未验证——本条发现的证据尚未通过独立逐字比对复核，结论请以复测记录为准。")
	}
	meta := [][2]string{
		{"严重度", docxSeverityCN(f.Severity)},
		{"状态", docxFindingStatusCN(f.Status)},
		{"证据状态", docxEvidenceStatusCN(f.EvidenceStatus)},
		{"影响层级", docxImpactLevelCN(f.ImpactLevel)},
	}
	var metaParts []string
	for _, kv := range meta {
		metaParts = append(metaParts, kv[0]+"："+kv[1])
	}
	b.para(strings.Join(metaParts, "　"))
	if strings.TrimSpace(f.Summary) != "" {
		b.heading(3, "摘要", "")
		b.para(f.Summary)
	}
	if ev := strings.TrimSpace(f.Evidence); ev != "" {
		b.heading(3, "原始证据", "")
		b.code(ev)
	}
	if strings.TrimSpace(f.Report) != "" {
		b.heading(3, "详细报告", "")
		b.md(f.Report)
	}
	// RC-4：合并报告章内同样直通 reproduction，且不覆盖已有手工 report。
	// 三级标题承接复现过程，不打乱合并文档的章级目录层级。
	writeDocxReproduction(b, f, nil, nil, nil, 3)
	// 复测摘要（合并文档取轻量口径：只记条数与最近结论，全文在单漏洞 docx）。
	retests, err := s.m.pg.ListFindingRetests(f.ID)
	if err != nil {
		return err
	}
	if len(retests) > 0 {
		latest := retests[0] // ListFindingRetests 最新在前
		b.heading(3, "复测摘要", "")
		b.para(fmt.Sprintf("共复测 %d 次，最近结论：%s（%s）。", len(retests),
			docxRetestVerdictCN(latest.Verdict), latest.CreatedAt.Format("2006-01-02 15:04")))
	}
	return nil
}

// findingDocxBasename 一漏洞一 docx 的文件名：finding-<id>-<key 前 8 位>.docx
// （key 只保留文件名安全字符，清空后缀退回 finding-<id>.docx）。
func findingDocxBasename(f *db.DBFinding) string {
	name := "finding-" + strconv.FormatInt(f.ID, 10)
	if f.RootCauseKey != "" {
		var sb strings.Builder
		n := 0
		for _, r := range f.RootCauseKey {
			if n >= 8 {
				break
			}
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
				sb.WriteRune(r)
				n++
			}
		}
		if key := strings.Trim(sb.String(), "-_"); key != "" {
			name += "-" + key
		}
	}
	return name + ".docx"
}

// buildFindingsDocxZip 一漏洞一 docx 批量（format=docx-zip）：duplicate 状态
// 行不出单独文件（已折进父章/父文件），其余每条一份单漏洞 pro docx + manifest。
func (s *Server) buildFindingsDocxZip(fs []*db.DBFinding, now time.Time) ([]byte, error) {
	now = report.ExportGeneratedAt(fs)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := make([]exportManifestEntry, 0, len(fs)+1)
	add := func(name string, data []byte, format string, sourceIDs []int64) error {
		// ZIP 成员修改时间固定零值，避免导出时刻污染字节流。
		h := &zip.FileHeader{Name: name, Modified: exportZipModified}
		fw, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		if _, err := fw.Write(data); err != nil {
			return err
		}
		if sourceIDs == nil {
			sourceIDs = []int64{}
		}
		entries = append(entries, exportManifestEntry{
			Name: name, SHA256: sha256Hex(data), Size: int64(len(data)),
			Format: format, SourceReportIDs: sourceIDs,
		})
		return nil
	}
	for _, f := range fs {
		if f.Status == db.FindingDuplicate {
			continue
		}
		body, err := s.buildFindingDocx(f, now)
		if err != nil {
			return nil, err
		}
		var src []int64
		if f.TaskID != nil {
			src = []int64{*f.TaskID}
		}
		if err := add(findingDocxBasename(f), body, "docx", src); err != nil {
			return nil, err
		}
	}
	if len(entries) == 0 {
		_ = zw.Close()
		return nil, fmt.Errorf("导出范围内没有可导出的 finding（duplicate 不出单独文件）")
	}
	if err := add("manifest.json", buildExportManifest(entries), "json", nil); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
