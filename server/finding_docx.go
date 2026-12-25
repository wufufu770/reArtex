package server

// finding 报告导出（0.15.29 起）：GET /api/exploration/findings/{id}/report.docx。
// F-03（0.15.179）升 pro 版式（docx.go 的 docxBuilder，零依赖不变）：封面/
// 目录域/页眉脚/严重度着色/表格 + 卡面要求的动态内容——复测记录（finding_retests，
// 三态结论+时间）、流量证据引用（finding_traffic_bindings，只写绑定 id 与角色，
// 完整正文留在证据链不塞 Word）、修复路线图（严重度→优先级）、证据状态标注
// （unverified 正文可见警示，fail-visible）。红框标注图随 F-08（0.15.183）落地：
// render_images 里 kind=annotation 的图全部嵌入「证据标注图」节（字节读失败
// 跳过该图并记错误行——单图损坏不炸整份报告）。报告为空时仍 404（0.15.29
// 契约不变）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/report"
)

func (s *Server) findingReportDocx(w http.ResponseWriter, r *http.Request) {
	id := int64(atoiDefault(r.PathValue("id"), 0))
	if id <= 0 {
		writeErr(w, 400, "bad finding id")
		return
	}
	f, err := s.m.pg.GetFinding(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if f == nil {
		writeErr(w, 404, "finding not found")
		return
	}
	if f.Report == "" && !hasDocxReproduction(f.Reproduction) {
		writeErr(w, 404, "该漏洞还没有报告（reporter 未写入或报告为空）")
		return
	}
	body, err := s.buildFindingDocx(f, report.ExportGeneratedAt([]*db.DBFinding{f}))
	if err != nil {
		writeErr(w, 500, "docx 渲染失败: "+err.Error())
		return
	}
	filename := "finding-" + strconv.FormatInt(id, 10) + "-report.docx"
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.wordprocessingml.document")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// buildFindingDocx 单漏洞 pro docx 装配：handler 与 F-04「一漏洞一 docx」批量
// 导出共用这一份（单源）。
func (s *Server) buildFindingDocx(f *db.DBFinding, now time.Time) ([]byte, error) {
	// now 入参保留兼容；导出时间由 finding 的 CreatedAt 派生，避免墙钟时间破坏字节可复现。
	now = report.ExportGeneratedAt([]*db.DBFinding{f})
	id := f.ID
	title := strings.TrimSpace(f.Name)
	if title == "" {
		title = f.VulnClass
	}
	b := newDocxBuilder()
	b.headerFooter("reArtex 渗透测试报告 · finding #" + strconv.FormatInt(id, 10))
	b.cover(title, [][2]string{
		{"严重度", docxSeverityCN(f.Severity)},
		{"状态", docxFindingStatusCN(f.Status)},
		{"证据状态", docxEvidenceStatusCN(f.EvidenceStatus)},
		{"影响层级", docxImpactLevelCN(f.ImpactLevel)},
		{"发现者", f.Worker},
		{"生成时间", now.Format("2006-01-02 15:04")},
	}, map[string]int{f.Severity: 1})
	b.toc()

	// 漏洞详情：标题行按严重度着色（critical/high 红底色块）。
	b.heading(1, "漏洞详情", "")
	b.heading(2, title+"［"+docxSeverityCN(f.Severity)+"］", f.Severity)
	if f.EvidenceStatus == "unverified" {
		b.para("⚠ 证据状态：未验证——本条发现的证据尚未通过独立逐字比对复核，结论请以复测记录为准。")
	}
	if strings.TrimSpace(f.Summary) != "" {
		b.heading(2, "摘要", "")
		b.para(f.Summary)
	}
	if ev := strings.TrimSpace(f.Evidence); ev != "" {
		b.heading(2, "原始证据", "")
		b.code(ev)
	}
	// 详细报告（人工 report 不被复现配方覆盖；两者并列成节）。
	if rep := strings.TrimSpace(f.Report); rep != "" {
		b.heading(1, "详细报告", "")
		b.md(rep)
	}

	// RC-4：确定性直通 reproduction + 按 step_index 插入标注图/附件图。
	tr, err := s.m.pg.GetFindingTraffic(context.Background(), id)
	if err != nil {
		return nil, err
	}
	var bindings []db.FindingTrafficBinding
	if tr != nil {
		bindings = tr.Bindings
	}
	stepBySnapshot := docxStepBySnapshot(bindings)
	images, err := s.m.pg.ListRenderImagesForFinding(id, db.RenderImageAnnotation)
	if err != nil {
		return nil, err
	}
	pages, err := s.m.pg.ListRenderImagesForFinding(id, db.RenderImageAttachmentPage)
	if err != nil {
		return nil, err
	}
	allImages := append(append([]db.RenderImage(nil), images...), pages...)
	loadPNG := func(img db.RenderImage) ([]byte, error) {
		return s.renderStore().ReadAll(img.Hash)
	}
	usedImages := writeDocxReproduction(b, f, bindings, allImages, loadPNG, 1)

	// 复测记录（E-05/E-07 之后复测面已活；无记录时明说，不装样子）。
	b.heading(1, "复测记录", "")
	retests, err := s.m.pg.ListFindingRetests(id)
	if err != nil {
		return nil, err
	}
	if len(retests) == 0 {
		b.para("（暂无复测记录）")
	} else {
		rows := make([][]string, 0, len(retests))
		for _, rt := range retests {
			summary := rt.Summary
			if r := []rune(summary); len(r) > 80 {
				summary = string(r[:80]) + "…"
			}
			rows = append(rows, []string{
				rt.CreatedAt.Format("2006-01-02 15:04"),
				docxRetestVerdictCN(rt.Verdict),
				rt.Status,
				summary,
			})
		}
		b.table([]string{"时间", "结论", "状态", "摘要"}, rows)
	}

	// 流量证据引用：只写绑定 id、步骤号与角色（卡面纪律），完整正文见证据链导出。
	b.heading(1, "流量证据引用", "")
	if len(bindings) == 0 {
		b.para("（未绑定流量证据）")
	} else {
		b.para(fmt.Sprintf("证据版本：%d；绑定数量：%d；报告待更新：%t",
			f.EvidenceVersion, len(bindings), f.Report != "" && f.EvidenceVersion != f.ReportEvidenceVersion))
		rows := make([][]string, 0, len(bindings))
		for _, bd := range bindings {
			step := "—"
			if bd.StepIndex > 0 {
				step = strconv.Itoa(bd.StepIndex)
			}
			rows = append(rows, []string{
				step,
				strconv.FormatInt(bd.ID, 10),
				bd.Role,
				bd.SnapshotID,
				bd.Note,
			})
		}
		b.table([]string{"步骤", "绑定 ID", "角色", "快照", "说明"}, rows)
	}

	// 证据标注图（F-08）：未映射步骤的标注图按 step_index 稳定序嵌入；单图
	// 字节缺失跳过并记错误行（fail-visible，不静默丢内容也不炸整份报告）。
	orderedAnnotations := sortDocxImagesByStep(images, stepBySnapshot)
	hasAnnotations := false
	for _, img := range orderedAnnotations {
		if !usedImages[img.ID] {
			hasAnnotations = true
			break
		}
	}
	if hasAnnotations {
		b.heading(1, "证据标注图", "")
		for _, img := range orderedAnnotations {
			if usedImages[img.ID] {
				continue
			}
			png, err := loadPNG(img)
			if err != nil {
				b.para("⚠ 标注图 #" + strconv.FormatInt(img.ID, 10) + " 字节读取失败（已跳过）：" + err.Error())
				continue
			}
			b.image(png, docxImageCaption(f.Reproduction, img, stepBySnapshot, "标注图 #"+strconv.FormatInt(img.ID, 10)))
		}
	}

	// 附件页图（F-09）：未映射步骤的附件页按附件名分节嵌入（报告可直接看图，
	// 不用下载原文件）；单图字节缺失跳过并记错误行，同标注图口径。
	orderedPages := sortDocxImagesByStep(pages, stepBySnapshot)
	hasPages := false
	for _, img := range orderedPages {
		if !usedImages[img.ID] {
			hasPages = true
			break
		}
	}
	if hasPages {
		b.heading(1, "附件页图", "")
		lastSource := ""
		for _, img := range orderedPages {
			if usedImages[img.ID] {
				continue
			}
			png, err := loadPNG(img)
			if err != nil {
				b.para("⚠ 附件页图 #" + strconv.FormatInt(img.ID, 10) + " 字节读取失败（已跳过）：" + err.Error())
				continue
			}
			if img.SourceName != "" && img.SourceName != lastSource {
				b.heading(2, "附件："+img.SourceName, "")
				lastSource = img.SourceName
			}
			b.image(png, docxImageCaption(f.Reproduction, img, stepBySnapshot, ""))
		}
	}

	// 修复路线图：严重度→优先级（单 finding 一行；多 finding 批量导出的合并
	// 路线图在 F-04 的 docx 导出里按严重度排序成表）。
	b.heading(1, "修复路线图", "")
	b.table([]string{"优先级", "目标", "建议时限"}, [][]string{{
		docxRoadmapPriority(f.Severity), title, docxRoadmapSLA(f.Severity),
	}})
	b.para("具体修复步骤见「详细报告」的修复建议节；修复完成后由验证队列自动发起复测确认（E-05）。")

	// 附录：方法说明 + 范围声明（固定文案）。
	b.heading(1, "附录", "")
	b.heading(2, "方法说明", "")
	b.para(docxMethodNote)
	b.heading(2, "范围声明", "")
	b.para("本报告仅覆盖授权测试范围内的资产与发现，范围外资产未做任何探测；发现与任务范围的锚定由平台强制校验（越界整单拒绝）。")

	body, err := b.build()
	if err != nil {
		return nil, err
	}
	return body, nil
}

// ── RC-4：复现步骤直通与按 step_index 排序的图注助手（纯函数，零 DB）─────────

// hasDocxReproduction 判定 reproduction 是否具备可渲染内容（空/非法均视为无）。
func hasDocxReproduction(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var r db.Reproduction
	return json.Unmarshal(trimmed, &r) == nil &&
		(r.EntryPoint != "" || len(r.Prerequisites) > 0 || len(r.Steps) > 0 || r.Provenance != "")
}

// docxStepBySnapshot 从绑定列表构建 snapshotID → 1 基步骤号映射；
// 同一快照多次绑定取最小正步骤号，保证确定性。
func docxStepBySnapshot(bindings []db.FindingTrafficBinding) map[string]int {
	out := map[string]int{}
	for _, b := range bindings {
		if b.StepIndex <= 0 || b.SnapshotID == "" {
			continue
		}
		if prev, ok := out[b.SnapshotID]; !ok || b.StepIndex < prev {
			out[b.SnapshotID] = b.StepIndex
		}
	}
	return out
}

var docxStepCaptionPrefixRe = regexp.MustCompile(`^步骤(\d+)：`)

// docxImageStep 优先通过快照 ID 关联绑定的 step_index，其次识别由
// deriveStepCaption 派生的「步骤N：」图注前缀；0 表示未映射步骤。
func docxImageStep(img db.RenderImage, stepBySnapshot map[string]int) int {
	if step := stepBySnapshot[img.SnapshotID]; step > 0 {
		return step
	}
	if m := docxStepCaptionPrefixRe.FindStringSubmatch(strings.TrimSpace(img.Summary)); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// sortDocxImagesByStep 稳定排序：有 step_index 的按步骤升序在前，
// 未映射（0）的保持原入库顺序在后。
func sortDocxImagesByStep(images []db.RenderImage, stepBySnapshot map[string]int) []db.RenderImage {
	out := append([]db.RenderImage(nil), images...)
	stepOf := make(map[int64]int, len(out))
	for _, img := range out {
		stepOf[img.ID] = docxImageStep(img, stepBySnapshot)
	}
	const unmapped = 1 << 30
	sort.SliceStable(out, func(i, j int) bool {
		a, b := stepOf[out[i].ID], stepOf[out[j].ID]
		if a <= 0 {
			a = unmapped
		}
		if b <= 0 {
			b = unmapped
		}
		return a < b
	})
	return out
}

// docxImageCaption 图注优先人工 summary；为空时复用 deriveStepCaption
// 从 reproduction 对应步骤确定性派生，仍为空才退回默认标签。
func docxImageCaption(repro json.RawMessage, img db.RenderImage, stepBySnapshot map[string]int, defaultLabel string) string {
	caption := strings.TrimSpace(img.Summary)
	if caption == "" {
		caption = deriveStepCaption(repro, docxImageStep(img, stepBySnapshot))
	}
	if caption == "" {
		caption = defaultLabel
	}
	if img.SnapshotID != "" {
		caption += " · 快照 " + img.SnapshotID
	}
	return caption
}

// writeDocxReproduction 按步写「复现过程」节（b.para/b.code/引用），
// 并把 step_index 命中的标注图/附件图紧随对应步骤插入；返回已插入的图片 ID。
// loadPNG 为 nil 时只写文字（合并报告复用）。
func writeDocxReproduction(b *docxBuilder, f *db.DBFinding, bindings []db.FindingTrafficBinding,
	images []db.RenderImage, loadPNG func(db.RenderImage) ([]byte, error), sectionLevel int) map[int64]bool {
	used := map[int64]bool{}
	if f == nil || !hasDocxReproduction(f.Reproduction) {
		return used
	}
	var r db.Reproduction
	_ = json.Unmarshal(f.Reproduction, &r)
	stepIDs := report.ReproductionBindingIDs(f)
	stepBySnapshot := docxStepBySnapshot(bindings)
	byStep := map[int][]db.RenderImage{}
	for _, img := range sortDocxImagesByStep(images, stepBySnapshot) {
		if step := docxImageStep(img, stepBySnapshot); step > 0 {
			byStep[step] = append(byStep[step], img)
		}
	}
	if sectionLevel < 1 || sectionLevel > 3 {
		sectionLevel = 1
	}
	stepLevel := sectionLevel + 1
	if stepLevel > 3 {
		stepLevel = 3
	}
	b.heading(sectionLevel, "复现过程", "")
	if ep := strings.TrimSpace(r.EntryPoint); ep != "" {
		writeDocxLabeled(b, "入口点", ep)
	}
	if len(r.Prerequisites) > 0 {
		b.para("**前置条件**：")
		n := 0
		for _, p := range r.Prerequisites {
			if p = strings.TrimSpace(p); p != "" {
				n++
				writeDocxMultiLine(b, fmt.Sprintf("%d. %s", n, p))
			}
		}
	}
	for i, step := range r.Steps {
		n := i + 1
		b.heading(stepLevel, fmt.Sprintf("步骤 %d", n), "")
		writeDocxLabeled(b, "预期", step.Expected)
		writeDocxLabeled(b, "证明", step.Proves)
		if req := step.Request; strings.TrimSpace(req) != "" {
			b.para("**请求报文**：")
			b.code(strings.ReplaceAll(strings.TrimRight(req, "\r\n"), "\r\n", "\n"))
		}
		if resp := step.Response; strings.TrimSpace(resp) != "" {
			b.para("**响应报文**：")
			b.code(strings.ReplaceAll(strings.TrimRight(resp, "\r\n"), "\r\n", "\n"))
		}
		if i < len(stepIDs) && stepIDs[i] > 0 && f.ID > 0 {
			id := stepIDs[i]
			b.para(fmt.Sprintf("**流量引用**：`evidence/%d/%d/request.http` · `evidence/%d/%d/response.http` · `evidence/%d/%d/replay.http`",
				f.ID, id, f.ID, id, f.ID, id))
		}
		if loadPNG != nil {
			for _, img := range byStep[n] {
				png, err := loadPNG(img)
				if err != nil {
					b.para(fmt.Sprintf("⚠ 图片 #%d 字节读取失败（已跳过）：%s", img.ID, err.Error()))
					continue
				}
				label := "标注图 #" + strconv.FormatInt(img.ID, 10)
				if img.Kind == db.RenderImageAttachmentPage {
					label = "附件页图 #" + strconv.FormatInt(img.ID, 10)
				}
				b.image(png, docxImageCaption(f.Reproduction, img, stepBySnapshot, label))
				used[img.ID] = true
			}
		}
	}
	writeDocxLabeled(b, "来源", r.Provenance)
	return used
}

func writeDocxLabeled(b *docxBuilder, label, text string) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return
	}
	lines := strings.Split(text, "\n")
	b.para("**" + label + "**：" + strings.TrimSpace(lines[0]))
	for _, line := range lines[1:] {
		if s := strings.TrimSpace(line); s != "" {
			b.para("  " + s)
		}
	}
}

func writeDocxMultiLine(b *docxBuilder, text string) {
	for i, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			if i > 0 {
				s = "  " + s
			}
			b.para(s)
		}
	}
}

// ── 展示层中文标签（docx 面专用，单源小写函数，别处要用直接引）──────────────

func docxFindingStatusCN(status string) string {
	switch status {
	case db.FindingPending:
		return "待处理"
	case db.FindingInProgress:
		return "处理中"
	case db.FindingConfirmed:
		return "已确认"
	case db.FindingResolved:
		return "已处理"
	case db.FindingFixed:
		return "已修复"
	case db.FindingFalsePositive:
		return "误报"
	case db.FindingIgnored:
		return "忽略"
	case db.FindingDuplicate:
		return "重复"
	}
	return status
}

func docxEvidenceStatusCN(s string) string {
	switch s {
	case "verified":
		return "已验证（独立复核通过）"
	case "unverified":
		return "未验证"
	case "na":
		return "不适用"
	}
	return s
}

// docxImpactLevelCN C-04 影响层级（1 信息 / 2 认证·越权 / 3 控制 / 4 数据·资金）。
func docxImpactLevelCN(l int) string {
	switch l {
	case 1:
		return "1（信息）"
	case 2:
		return "2（认证·越权）"
	case 3:
		return "3（控制）"
	case 4:
		return "4（数据·资金）"
	}
	return strconv.Itoa(l)
}

func docxRetestVerdictCN(v string) string {
	switch v {
	case "reproduced":
		return "复现"
	case "fixed":
		return "已修复"
	case "inconclusive":
		return "无法定论"
	}
	return v
}

// docxRoadmapPriority / docxRoadmapSLA：严重度→修复优先级与时限（路线图口径）。
func docxRoadmapPriority(sev string) string {
	switch sev {
	case "critical", "high":
		return "P0"
	case "medium":
		return "P1"
	default:
		return "P2"
	}
}

func docxRoadmapSLA(sev string) string {
	switch sev {
	case "critical", "high":
		return "24 小时内启动修复"
	case "medium":
		return "本迭代内修复"
	default:
		return "择期加固"
	}
}

const docxMethodNote = "本报告由 reArtex 自动化渗透测试平台生成：发现经确定性质量门（finding_gate）、证据逐字比对（evidence_status）、程序化验证 oracle 与复测三态结论多重把关；严重度与影响层级分离标注（C-04 三维分级），复测结论由独立验证者给出（SoD）。"
