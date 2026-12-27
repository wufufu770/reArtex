package server

// F-04（0.15.180）报告中心合并导出：POST /api/reports/combine。
//
// 卡面的 MergeIR 在 IR 层合并——repo 报告中心正文是自由 Markdown（无结构 IR，
// F-01 裁决），合并落两个面：
//   mode=single（默认）：统一封面（来源报告清单）→ 执行摘要（各报告首段摘录）
//     → 各报告作为一章（内层标题统一降一级，避免章节冲突）；format=md|docx
//     （docx 走 F-03 docxBuilder pro 版式）。
//   mode=zip：每份报告的 .md（卡面强制）+ 自选 docx 成员（可选）+ 脱敏诊断包
//     （include_diagnostic，F-06 单源 buildDiagnosticsBundle）+ manifest.json
//     （name/sha256/size/format/source_report_ids，逐成员现算 SHA-256）。
//
// F-05 纪律：只有带 reartex:report 系统标签的报告可参与合并（生成端产出），
// 选中未打标签的手工/导入旧报告 → 409 拒绝，不静默混入。

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	// 单次合并导出的输入/输出上界，防超大 ids 列表或报告正文拖垮服务。
	maxCombineReports = 50
	maxCombineBytes   = 64 << 20 // 64 MiB
)

var errCombineTooLarge = errors.New("合并导出超过字节预算")

// ZIP 归档帧头开销（S3NZ-ZIP-BUDGET）：archive/zip 使用 CreateHeader + 固定
// Modified（额外 9 字节扩展字段）+ Store 模式 + data descriptor（16 字节，
// 64 MiB 预算下不会触发 ZIP64）：
//   - local header = 30 + 9 + len(name)
//   - data descriptor = 16
//   - central directory header = 46 + 9 + len(name)
//   - end of central directory = 22
//
// 预算必须预留每成员的帧头与末尾 EOCD，否则成员数据刚好逼近 maxCombineBytes
// 时会先发隐式 200，再由 combineBudgetWriter 中途截断吐半截归档。
const (
	zipMemberFrameOverhead = 30 + 9 + 16 + 46 + 9
	zipEndRecordOverhead   = 22
)

type reportsCombineReq struct {
	IDs               []int64 `json:"ids"`
	Mode              string  `json:"mode"`               // single | zip（空=single）
	Format            string  `json:"format"`             // single: md|docx（空=md）；zip: 成员格式 md|docx（空=md）
	IncludeDiagnostic bool    `json:"include_diagnostic"` // zip 模式附加脱敏诊断包
}

// combineBudgetWriter 限制流式写出的总字节数；触顶后经 onExceed 记审计/日志，
// 返回 errCombineTooLarge 并要求调用方立即中止输出（不得再写中央目录吐坏归档）。
type combineBudgetWriter struct {
	w        io.Writer
	left     int64
	onExceed func(want int64)
	tripped  bool
}

func (bw *combineBudgetWriter) Write(p []byte) (int, error) {
	if bw.tripped {
		return 0, errCombineTooLarge
	}
	if int64(len(p)) > bw.left {
		bw.tripped = true
		bw.left = 0
		if bw.onExceed != nil {
			bw.onExceed(int64(len(p)))
		}
		return 0, errCombineTooLarge
	}
	n, err := bw.w.Write(p)
	bw.left -= int64(n)
	return n, err
}

// auditCombineBudgetExceed 记录流式 ZIP 触顶：日志必留痕，DB 可用时补审计链
// （best-effort，审计失败不改变中止输出的判定）。
func (s *Server) auditCombineBudgetExceed(want, budget int64, members int) {
	log.Printf("[reports-combine] 流式 ZIP 预算触顶（预算 %d，请求写出 %d，成员 %d），记审计并中止输出",
		budget, want, members)
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	payload, merr := json.Marshal(map[string]any{
		"budget": budget, "want": want, "members": members,
	})
	if merr != nil {
		payload = []byte(`{}`)
	}
	if _, aerr := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "reports_combine",
		Action:   "deny",
		Reason:   "流式 ZIP 字节预算触顶，中止输出",
		Payload:  payload,
	}); aerr != nil {
		log.Printf("[reports-combine] 预算触顶审计写入失败: %v", aerr)
	}
}

// combineZipMember 是发头前已备齐并经精确预算核算的 ZIP 成员。
type combineZipMember struct {
	name      string
	data      []byte
	format    string
	sourceIDs []int64
}

// combineZipExactSize 精确计算 Store + CreateHeader(Modified) 归档大小（每成员
// 帧头/data descriptor/中央目录项 + EOCD），用于发头前预算复核。
func combineZipExactSize(members []combineZipMember) int64 {
	total := int64(zipEndRecordOverhead)
	for _, m := range members {
		total += int64(len(m.data)) + int64(zipMemberFrameOverhead+2*len(m.name))
	}
	return total
}

// checkCombineContentBudget 在响应头写出前检查所有来源报告的正文预算。
func checkCombineContentBudget(rps []*db.Report) error {
	var total int64
	for _, rp := range rps {
		if rp == nil {
			continue
		}
		total += int64(len(rp.Title)) + int64(len(rp.Content)) + 1024
		if total > maxCombineBytes {
			return errCombineTooLarge
		}
	}
	return nil
}

// reportsCombineDerivedTime 由输入报告的最大 CreatedAt/UpdatedAt 确定性派生导出时间；
// 空集合返回固定零值，绝不引入墙钟时间。
func reportsCombineDerivedTime(rps []*db.Report) time.Time {
	var at time.Time
	for _, rp := range rps {
		if rp == nil {
			continue
		}
		if rp.CreatedAt.After(at) {
			at = rp.CreatedAt
		}
		if rp.UpdatedAt.After(at) {
			at = rp.UpdatedAt
		}
	}
	return at.UTC()
}

func reportsCombineStamp(at time.Time) string { return at.UTC().Format("20060102-150405") }

func (s *Server) reportsCombine(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req reportsCombineReq
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if len(req.IDs) < 2 {
		writeErr(w, 400, "合并至少需要 2 份报告")
		return
	}
	if len(req.IDs) > maxCombineReports {
		writeErr(w, 400, fmt.Sprintf("合并最多支持 %d 份报告", maxCombineReports))
		return
	}
	rps := make([]*db.Report, 0, len(req.IDs))
	seen := map[int64]bool{}
	for _, id := range req.IDs {
		if id <= 0 || seen[id] {
			writeErr(w, 400, "bad report id")
			return
		}
		seen[id] = true
		rp, err := pg.GetReport(id)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if rp == nil {
			writeErr(w, 404, fmt.Sprintf("报告 %d 不存在", id))
			return
		}
		// F-05 纪律：未带系统标签的旧报告不混入（fail-closed 全单拒绝）。
		if !reportHasSystemTag(rp.Tags) {
			writeErr(w, 409, fmt.Sprintf("报告 %d（%s）未带 %s 系统标签：只有平台生成的报告可合并，手工/导入件不静默混入", id, rp.Title, db.ReportSystemTag))
			return
		}
		rps = append(rps, rp)
	}
	if err := checkCombineContentBudget(rps); err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	now := reportsCombineDerivedTime(rps)
	switch req.Mode {
	case "", "single":
		s.reportsCombineSingle(w, rps, req.Format, now)
	case "zip":
		s.reportsCombineZip(w, r, rps, req, now)
	default:
		writeErr(w, 400, "bad mode: "+req.Mode)
	}
}

func reportHasSystemTag(tags string) bool {
	// 与 db 层 forward-only 守卫同一判定式（db/reports.go：raw 逗号环Containment）。
	return strings.Contains(","+tags+",", ","+db.ReportSystemTag+",")
}

func setDownloadHeaders(w http.ResponseWriter, contentType, filename string, size int) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Content-Length", strconv.Itoa(size))
	w.Header().Set("Cache-Control", "no-store")
}

// setStreamDownloadHeaders 用于流式 ZIP：长度未知，不写 Content-Length。
func setStreamDownloadHeaders(w http.ResponseWriter, contentType, filename string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "no-store")
}

// reportsCombineSingle 单文档合并：md（合并 Markdown）| docx（pro 版式）。
func (s *Server) reportsCombineSingle(w http.ResponseWriter, rps []*db.Report, format string, now time.Time) {
	switch format {
	case "", "md":
		body := mergeReportsMarkdown(rps, now)
		if len(body) > maxCombineBytes {
			writeErr(w, http.StatusRequestEntityTooLarge, errCombineTooLarge.Error())
			return
		}
		setDownloadHeaders(w, "text/markdown; charset=utf-8", "reports-combine-"+reportsCombineStamp(now)+".md", len(body))
		_, _ = w.Write([]byte(body))
	case "docx":
		body, err := mergeReportsDocx(rps, now)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if len(body) > maxCombineBytes {
			writeErr(w, http.StatusRequestEntityTooLarge, errCombineTooLarge.Error())
			return
		}
		setDownloadHeaders(w, "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
			"reports-combine-"+reportsCombineStamp(now)+".docx", len(body))
		_, _ = w.Write(body)
	default:
		writeErr(w, 400, "single 模式 format 支持 md|docx")
	}
}

var reportHeadingRe = regexp.MustCompile(`^(#{1,5})(\s+)`)

// demoteHeadings 把 Markdown ATX 标题整体降 n 级（代码围栏内不动——报告里
// 常见 # 注释行）；第 6 级封顶不再降。
func demoteHeadings(md string, n int) string {
	if n <= 0 {
		return md
	}
	var b strings.Builder
	inFence := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inFence = !inFence
			b.WriteString(line)
			b.WriteString("\n")
			continue
		}
		if !inFence {
			if m := reportHeadingRe.FindStringSubmatch(line); m != nil {
				level := len(m[1]) + n
				if level > 6 {
					level = 6
				}
				b.WriteString(strings.Repeat("#", level) + m[2] + line[len(m[0]):])
				b.WriteString("\n")
				continue
			}
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

func reportExcerpt(content string, maxRunes int) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ">") || strings.HasPrefix(line, "```") {
			continue
		}
		if r := []rune(line); len(r) > maxRunes {
			return string(r[:maxRunes]) + "…"
		}
		return line
	}
	return "（正文为空）"
}

// mergeReportsMarkdown 单文档合并的 Markdown 面。
func mergeReportsMarkdown(rps []*db.Report, now time.Time) string {
	var b strings.Builder
	b.WriteString("# 渗透测试合并报告\n\n")
	b.WriteString("> 生成时间：" + now.Format("2006-01-02 15:04") + "\n")
	b.WriteString("> 来源报告：" + reportTitlesJoined(rps, "、") + "\n\n")
	b.WriteString("## 执行摘要\n\n")
	for _, rp := range rps {
		b.WriteString("- **" + rp.Title + "**：" + reportExcerpt(rp.Content, 120) + "\n")
	}
	b.WriteString("\n---\n\n")
	for i, rp := range rps {
		b.WriteString(fmt.Sprintf("## 第 %d 部分：%s\n\n", i+1, rp.Title))
		b.WriteString(demoteHeadings(rp.Content, 1))
		b.WriteString("\n---\n\n")
	}
	return b.String()
}

func reportTitlesJoined(rps []*db.Report, sep string) string {
	titles := make([]string, 0, len(rps))
	for _, rp := range rps {
		titles = append(titles, rp.Title)
	}
	return strings.Join(titles, sep)
}

// mergeReportsDocx 单文档合并的 pro docx 面：封面（来源报告清单）/目录域/
// 执行摘要/各报告一章（内层标题降一级）。
func mergeReportsDocx(rps []*db.Report, now time.Time) ([]byte, error) {
	b := newDocxBuilder()
	b.headerFooter("reArtex 渗透测试报告")
	meta := [][2]string{
		{"生成时间", now.Format("2006-01-02 15:04")},
		{"来源报告数", strconv.Itoa(len(rps))},
	}
	for i, rp := range rps {
		if i >= 8 {
			meta = append(meta, [][2]string{{"其余来源", fmt.Sprintf("另有 %d 份，见发现清单", len(rps)-i)}}...)
			break
		}
		meta = append(meta, [][2]string{{fmt.Sprintf("来源 %d", i+1), rp.Title}}...)
	}
	b.cover("渗透测试合并报告", meta, nil)
	b.toc()
	b.heading(1, "执行摘要", "")
	b.para(fmt.Sprintf("本报告合并 %d 份平台生成报告；各报告作为独立章节，内层标题已统一降级避免章节冲突。", len(rps)))
	for i, rp := range rps {
		b.heading(2, fmt.Sprintf("第 %d 部分：%s", i+1, rp.Title), "")
		b.para("摘要：" + reportExcerpt(rp.Content, 160))
		b.md(demoteHeadings(rp.Content, 1))
	}
	b.heading(1, "附录", "")
	b.heading(2, "方法说明", "")
	b.para(docxMethodNote)
	b.heading(2, "范围声明", "")
	b.para("本报告仅覆盖授权测试范围内的资产与发现，范围外资产未做任何探测；各来源报告的范围声明见其正文。")
	return b.build()
}

// reportsCombineZip ZIP 打包：每份报告 .md（强制）+ 可选 docx 成员 + 可选
// 脱敏诊断包 + manifest.json（SHA-256 逐成员现算）。
func (s *Server) reportsCombineZip(w http.ResponseWriter, r *http.Request, rps []*db.Report, req reportsCombineReq, now time.Time) {
	format := req.Format
	if format == "" {
		format = "md"
	}
	if format != "md" && format != "docx" {
		writeErr(w, 400, "zip 成员 format 支持 md|docx")
		return
	}
	// docx 成员优先复用单份下载已落盘产物（与 /api/reports/{id}/download 同一身份）；
	// 加载产物元数据仅在需要 docx 成员且 DB 可用时进行。
	var metas map[int64]reportArtifactMeta
	if format == "docx" && s.m != nil && s.m.pg != nil {
		ids := make([]int64, 0, len(rps))
		for _, rp := range rps {
			ids = append(ids, rp.ID)
		}
		var merr error
		metas, merr = loadReportArtifactMetas(s.m.pg, ids)
		if merr != nil {
			writeErr(w, 500, "读取报告产物元数据失败: "+merr.Error())
			return
		}
	}
	// 先按「成员数据 + 确定帧头/manifest 开销」备齐成员，再流式写出：
	// 任何超预算（含帧头/manifest）都在写响应头之前返回 413，绝不先发 200 再吐半截归档。
	members := make([]combineZipMember, 0, len(rps)*2+2)
	entries := make([]exportManifestEntry, 0, len(rps)*2+2)
	budget := int64(maxCombineBytes) - zipEndRecordOverhead
	add := func(name string, data []byte, format string, sourceIDs []int64) error {
		frame := int64(zipMemberFrameOverhead + 2*len(name))
		if int64(len(data)) > budget-frame {
			return errCombineTooLarge
		}
		budget -= int64(len(data)) + frame
		if sourceIDs == nil {
			sourceIDs = []int64{}
		}
		members = append(members, combineZipMember{name: name, data: data, format: format, sourceIDs: sourceIDs})
		entries = append(entries, exportManifestEntry{
			Name: name, SHA256: sha256Hex(data), Size: int64(len(data)),
			Format: format, SourceReportIDs: sourceIDs,
		})
		return nil
	}
	fail := func(err error) {
		if errors.Is(err, errCombineTooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
	}
	for _, rp := range rps {
		// 每份报告的 .md（卡面强制成员）。
		if err := add(fmt.Sprintf("report-%d.md", rp.ID), []byte(rp.Content), "md", []int64{rp.ID}); err != nil {
			fail(err)
			return
		}
		if format == "docx" {
			body, err := s.reportZipDocxMember(rp, metas[rp.ID])
			if err != nil {
				fail(err)
				return
			}
			if err := add(fmt.Sprintf("report-%d.docx", rp.ID), body, "docx", []int64{rp.ID}); err != nil {
				fail(err)
				return
			}
		}
	}
	if req.IncludeDiagnostic {
		diag, err := s.buildDiagnosticsBundle()
		if err != nil {
			fail(fmt.Errorf("诊断包生成失败: %w", err))
			return
		}
		if err := add("artex-diagnostics.zip", diag, "zip", nil); err != nil {
			fail(err)
			return
		}
	}
	if err := add("manifest.json", buildExportManifest(entries), "json", nil); err != nil {
		fail(err)
		return
	}
	// 发头前精确复核：所有成员数据 + 逐成员帧头/data descriptor/中央目录项 + EOCD
	// 均须落在 maxCombineBytes 内（含诊断包与 manifest），任何超预算一律 413。
	if total := combineZipExactSize(members); total > maxCombineBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, errCombineTooLarge.Error())
		return
	}
	s.writeCombineZipStream(w, members, maxCombineBytes, now)
}

// writeCombineZipStream 流式写出已备齐的 ZIP 成员；combineBudgetWriter 触顶即
// 记审计/日志并中止输出，绝不继续调用 zw.Close() 追加中央目录吐坏归档。
func (s *Server) writeCombineZipStream(w http.ResponseWriter, members []combineZipMember, budget int64, now time.Time) {
	setStreamDownloadHeaders(w, "application/zip", "reports-combine-"+reportsCombineStamp(now)+".zip")
	bw := &combineBudgetWriter{
		w:    w,
		left: budget,
		onExceed: func(want int64) {
			s.auditCombineBudgetExceed(want, budget, len(members))
		},
	}
	zw := zip.NewWriter(bw)
	for _, m := range members {
		// 固定合法 DOS 时间戳：逐字节确定且可被 Python zipfile 解析。
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: m.name, Modified: exportZipModified})
		if err != nil {
			log.Printf("[reports-combine] 流式 ZIP 写头失败（中止输出）: %v", err)
			return
		}
		if _, err := fw.Write(m.data); err != nil {
			log.Printf("[reports-combine] 流式 ZIP 写成员失败（中止输出）: %v", err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		log.Printf("[reports-combine] 流式 ZIP 收尾失败（中央目录/manifest 写入，中止输出）: %v", err)
	}
}

// reportZipDocxMember 合并 ZIP 的 docx 成员与单份下载保持同一产物身份：
// 报告已有受控落盘 docx 且体积/SHA-256 均与记录一致时直接复用逐字节产物；
// 无产物或校验失败才回退朴素 renderDocx（fail-visible 记日志）。
func (s *Server) reportZipDocxMember(rp *db.Report, meta reportArtifactMeta) ([]byte, error) {
	if rp != nil && meta.ArtifactPath != "" && meta.Format == "docx" && meta.ArtifactSHA256 != "" &&
		strings.HasSuffix(strings.ToLower(meta.ArtifactPath), ".docx") {
		wantName, ok := reportSafeFilename(rp.ID, "docx", meta.Locale)
		switch {
		case !ok || filepath.Base(meta.ArtifactPath) != wantName:
			log.Printf("[reports-combine] 报告 %d 产物文件名不在白名单，回退渲染", rp.ID)
		default:
			_, real, ok := s.resolveReportControlledPath(meta.ArtifactPath, reportArtifactDirRel)
			if !ok {
				log.Printf("[reports-combine] 报告 %d 产物路径被安全策略拒绝，回退渲染", rp.ID)
			} else if f, err := openReportControlledFile(real, 0); err != nil {
				log.Printf("[reports-combine] 报告 %d 产物读取失败（%v），回退渲染", rp.ID, err)
			} else {
				data, rerr := io.ReadAll(io.LimitReader(f, maxCombineBytes))
				_ = f.Close()
				if rerr != nil {
					log.Printf("[reports-combine] 报告 %d 产物读取失败（%v），回退渲染", rp.ID, rerr)
				} else if (meta.ArtifactSize <= 0 || int64(len(data)) == meta.ArtifactSize) &&
					sha256Hex(data) == meta.ArtifactSHA256 {
					return data, nil
				} else {
					log.Printf("[reports-combine] 报告 %d 产物体积/SHA-256 校验失败，回退渲染", rp.ID)
				}
			}
		}
	}
	return renderDocx(rp.Content)
}
