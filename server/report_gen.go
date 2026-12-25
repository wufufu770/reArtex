package server

// 报告生成器（0.14.5，批次四 D1）：任务维度报告初稿的【确定性拼装】——
// findings / biz 差异 / 覆盖缺口 / 偏锋概况 / 审计摘要全量来自库内事实，
// 不引入模型判断（LLM 润色是后续可选项，终审永远人工）。生成稿以
// created_by='report-gen' 标记初稿来源，报告中心可见、可编辑、可导出。
//
// RC-2：出具方元数据优先级「模板 > 单例设置」；选模板自动预填 locale。
// RC-3：按 format=md|docx 与 locale 落产物到受控目录并持久化格式/语言/大小/SHA-256；
// 只翻译确定性标签与骨架（report 包三语辞典），findings.report 中文正文不机翻。
// REPRO-TOKEN-1 / RC-5：确定性消费 findings.reproduction 结构化步骤（不因字段
// 增加追加模型调用）；复现步骤以结构化字段为准，模型只补描述/影响/修复；
// 有界预览常量不按模型名区分，截断保留首段证明片段；可编辑报告骨架按 locale 读取，
// 读取失败回退 Go 默认拼装。零 LLM、5 路事实读取失败即 500、同 fixture 字节可复现不变。

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/report"
	"github.com/Autumn-27/artex/traffic"
)

const (
	// reportStepResponsePreviewMaxBytes 是单步请求/响应预览的有界上限（字节）；
	// 截断保留首段证明片段（HTTP 状态行 + 首段响应体）。不按模型名区分。
	reportStepResponsePreviewMaxBytes = traffic.StepResponsePreviewMaxBytes // 2000B
	// reportTranscriptMaxBytes 是全报告复现 transcript 的总预算（字节）。
	// 不按模型名区分；达到上限即停止追加并显式标注省略，不追加任何模型调用。
	reportTranscriptMaxBytes = traffic.TranscriptMaxBytes // 22000B
	// reportSkeletonMaxBytes 是单个可编辑骨架文件的读取上限（字节）。
	reportSkeletonMaxBytes = 8 << 10
)

func (s *Server) registerReportGenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/reports/generate", s.reportGenerate)
}

// reportGenerate POST /api/reports/generate
// {"task_id":N, "title"?, "template_id"?, "finding_ids"?, "confirmed_only"?,
// "locale"?, "format"?, "client"?}。
// F-07（0.15.182）：template_id 指定 Markdown 模板（{{title}} {{goal}}
// {{generated_at}} {{task_status}} {{severity_counts}} {{findings}}
// {{findings_count}} {{diffs_count}} {{gaps_count}} 占位）时按模板渲染正文；
// 模板读不到/正文为空 = 渲染失败，回退默认确定性拼装并记错误——不出半份报告。
// RC-1：finding_ids 必须全部属于本任务（跨任务一律 400）；confirmed_only=true 只收
// status=confirmed。
func (s *Server) reportGenerate(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		TaskID        int64   `json:"task_id"`
		Title         string  `json:"title"`
		TemplateID    int64   `json:"template_id"`
		FindingIDs    []int64 `json:"finding_ids"`
		ConfirmedOnly bool    `json:"confirmed_only"`
		Locale        *string `json:"locale"`
		Format        *string `json:"format"`
		Client        string  `json:"client"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if req.TaskID <= 0 {
		writeErr(w, 400, "task_id 必填")
		return
	}
	format := "md"
	if req.Format != nil && strings.TrimSpace(*req.Format) != "" {
		format = strings.ToLower(strings.TrimSpace(*req.Format))
	}
	if format != "md" && format != "docx" {
		writeErr(w, 400, "format 仅支持 md / docx")
		return
	}

	var name, goal, desc, status string
	var completedAt *time.Time
	var createdAt time.Time
	err := pg.QueryRow(`SELECT name, goal, description, status, completed_at, created_at FROM tasks WHERE id=$1 AND deleted_at IS NULL`,
		req.TaskID).Scan(&name, &goal, &desc, &status, &completedAt, &createdAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, 404, "任务不存在")
			return
		}
		writeErr(w, 500, "读取生成任务失败: "+err.Error())
		return
	}
	done := ""
	generatedAt := createdAt.Format("2006-01-02 15:04")
	if completedAt != nil {
		done = completedAt.Format("2006-01-02 15:04")
		generatedAt = done
	}

	// ---- 模板元数据与单例出具方设置（优先级：模板 > 单例设置）----
	var tpl *reportTemplateFull
	if req.TemplateID > 0 {
		tpl, err = getReportTemplateFull(pg, req.TemplateID)
		if err != nil {
			log.Printf("[report-gen] task=%d 模板 %d 读取失败（%v），回退默认拼装", req.TaskID, req.TemplateID, err)
			tpl = nil
		}
	}
	settings, err := loadReportSettings(pg)
	if err != nil {
		writeErr(w, 500, "读取出具方设置失败: "+err.Error())
		return
	}
	meta := reportIssuerMeta{
		CompanyName:   settings.CompanyName,
		CompanyNameEN: settings.CompanyNameEN,
		LogoPath:      settings.LogoPath,
		PersonnelJSON: string(settings.Personnel),
		CVSSVersion:   settings.CVSSVersion,
	}
	if tpl != nil {
		if tpl.CompanyName != nil && strings.TrimSpace(*tpl.CompanyName) != "" {
			meta.CompanyName = strings.TrimSpace(*tpl.CompanyName)
		}
		if tpl.CompanyNameEN != nil && strings.TrimSpace(*tpl.CompanyNameEN) != "" {
			meta.CompanyNameEN = strings.TrimSpace(*tpl.CompanyNameEN)
		}
		if tpl.LogoPath != nil && strings.TrimSpace(*tpl.LogoPath) != "" {
			meta.LogoPath = strings.TrimSpace(*tpl.LogoPath)
		}
		if tpl.PersonnelJSON != nil && strings.TrimSpace(*tpl.PersonnelJSON) != "" {
			meta.PersonnelJSON = strings.TrimSpace(*tpl.PersonnelJSON)
		}
		if tpl.CVSSVersion != nil && strings.TrimSpace(*tpl.CVSSVersion) != "" {
			meta.CVSSVersion = strings.TrimSpace(*tpl.CVSSVersion)
		}
	}
	// 选模板自动预填 locale（显式入参 > 模板 locale > 默认简体）。
	locale := report.LocaleZHCN
	if tpl != nil && tpl.Locale != nil && strings.TrimSpace(*tpl.Locale) != "" {
		locale = normalizeReportLocale(*tpl.Locale)
	}
	if req.Locale != nil && strings.TrimSpace(*req.Locale) != "" {
		locale = normalizeReportLocale(*req.Locale)
	}

	// ---- findings（severity 分组 + 清单 + 结构化复现）----
	fRows := []reportFindingRow{}
	// REPRO-TOKEN-1 / RC-5：reproduction 是事实列，随发现清单一次确定性读取；
	// 不因字段增加追加任何模型调用。存量库补列失败仅记日志，让下方 findings 查询
	// 按既有 5 路事实纪律报错（例如表不可读仍回「读取报告发现清单失败」）。
	if serr := pg.EnsureFindingReproductionSchema(); serr != nil {
		log.Printf("[report-gen] task=%d 复现列补列失败（%v），继续按现有列读取", req.TaskID, serr)
	}
	// REPORT-GEN-ERR-1：报告正文的 5 路事实数据任一读失败即中止（500，不落半残报告），
	// 绝不把「库坏了」写成「发现 0 条 / 差异 0 条 / 缺口 0 条」并谎报 ok:true。
	fr, err := pg.Query(`SELECT id, vulnclass, severity, status, COALESCE(NULLIF(summary,''), NULLIF(name,'')), asset_ids,
COALESCE(reproduction::text, '')
FROM findings WHERE task_id=$1 ORDER BY severity, id`, req.TaskID)
	if err != nil {
		writeErr(w, 500, "读取报告发现清单失败: "+err.Error())
		return
	}
	for fr.Next() {
		var f reportFindingRow
		var repro []byte
		if err := fr.Scan(&f.id, &f.class, &f.sev, &f.status, &f.summary, &f.assetIDs, &repro); err != nil {
			fr.Close()
			writeErr(w, 500, "扫描报告发现清单失败: "+err.Error())
			return
		}
		f.reproduction = json.RawMessage(repro)
		fRows = append(fRows, f)
	}
	if err := fr.Err(); err != nil {
		fr.Close()
		writeErr(w, 500, "遍历报告发现清单失败: "+err.Error())
		return
	}
	fr.Close()

	// RC-1：按任务内 findings 全集做严格子集校验（跨任务/不存在 ID 一律 400），
	// 再按勾选与已确认过滤。校验发生在其余 4 路事实读取之前，拒绝越权不落库。
	fRows, err = filterReportFindings(fRows, req.FindingIDs, req.ConfirmedOnly)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sevCount := map[string]int{}
	for _, f := range fRows {
		sevCount[f.sev]++
	}

	// ---- biz 差异 ----
	diffs, err := pg.ListBizDiffsP(db.ListBizDiffsOpts{TaskID: req.TaskID, Limit: 500})
	if err != nil {
		writeErr(w, 500, "读取报告业务差异失败: "+err.Error())
		return
	}
	diffByStatus := map[string]int{}
	for _, d := range diffs {
		diffByStatus[d.Status]++
	}

	// ---- 覆盖缺口 ----
	gaps, err := pg.ListCoverageGaps(req.TaskID, "", 0)
	if err != nil {
		writeErr(w, 500, "读取报告覆盖缺口失败: "+err.Error())
		return
	}
	gapOpen := 0
	for _, g := range gaps {
		if g.State == "open" {
			gapOpen++
		}
	}

	// ---- 偏锋概况（stop_reason 分布）----
	edgeRuns := map[string]int{}
	er, err := pg.Query(`SELECT COALESCE(NULLIF(stop_reason,''),'运行中'), count(*) FROM edge_runs WHERE task_id=$1 GROUP BY 1`, req.TaskID)
	if err != nil {
		writeErr(w, 500, "读取报告偏锋概况失败: "+err.Error())
		return
	}
	for er.Next() {
		var k string
		var v int
		if err := er.Scan(&k, &v); err != nil {
			er.Close()
			writeErr(w, 500, "扫描报告偏锋概况失败: "+err.Error())
			return
		}
		edgeRuns[k] = v
	}
	if err := er.Err(); err != nil {
		er.Close()
		writeErr(w, 500, "遍历报告偏锋概况失败: "+err.Error())
		return
	}
	er.Close()

	// ---- 审计摘要（本任务相关动作尾部 10 条）----
	auditLines := []string{}
	// 传文本形态的 task id：PG 把 $1 推断为 TEXT（OID 25），pgx 不能把 int64 编成文本。
	ar, err := pg.Query(`SELECT action, reason, created_at FROM audit_events WHERE payload::text LIKE '%"task_id":' || $1 || ',%' OR reason LIKE 'task=' || $1 || ' %' ORDER BY seq DESC LIMIT 10`,
		strconv.FormatInt(req.TaskID, 10))
	if err != nil {
		writeErr(w, 500, "读取报告审计摘要失败: "+err.Error())
		return
	}
	for ar.Next() {
		var action, reason string
		var ts time.Time
		if err := ar.Scan(&action, &reason, &ts); err != nil {
			ar.Close()
			writeErr(w, 500, "扫描报告审计摘要失败: "+err.Error())
			return
		}
		auditLines = append(auditLines, fmt.Sprintf("- `%s` %s（%s）", action, reason, ts.Format("01-02 15:04")))
	}
	if err := ar.Err(); err != nil {
		ar.Close()
		writeErr(w, 500, "遍历报告审计摘要失败: "+err.Error())
		return
	}
	ar.Close()

	// ---- 拼装 markdown（确定性模板；时间戳取自任务事实，保证同 fixture 可复现）----
	var b strings.Builder
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("%s · 渗透测试报告初稿", name)
	}
	b.WriteString(fmt.Sprintf("# %s\n\n", title))
	b.WriteString(fmt.Sprintf("> 生成时间：%s ｜ 生成方式：确定性拼装（created_by=report-gen，终审人工）｜ 任务状态：%s%s\n\n",
		generatedAt, status, doneSuffix(done)))

	b.WriteString("## 一、执行概览\n\n")
	b.WriteString(fmt.Sprintf("- 目标：%s\n", oneLine(goal)))
	b.WriteString(fmt.Sprintf("- 范围说明：%s\n", oneLine(desc)))
	b.WriteString(fmt.Sprintf("- 发现：%d 条（critical %d / high %d / medium %d / low %d）\n",
		len(fRows), sevCount["critical"], sevCount["high"], sevCount["medium"], sevCount["low"]))
	b.WriteString(fmt.Sprintf("- 业务差异：%d 条（open %d / pushed %d / confirmed %d / 误报 %d）\n",
		len(diffs), diffByStatus["open"], diffByStatus["pushed"], diffByStatus["confirmed"], diffByStatus["false_positive"]))
	b.WriteString(fmt.Sprintf("- 覆盖缺口：%d 条（open %d）\n", len(gaps), gapOpen))

	// 未达成目标固定成一节。没有时也写「无」，不能只留「已完成」。
	unmet, unmetErr := pg.UnmetGoalsByTask(req.TaskID)
	b.WriteString("\n## 未达成目标\n\n")
	switch {
	case unmetErr != nil:
		b.WriteString("（未达成目标读取失败。不能据此把任务写成已全部完成。）\n")
	case len(unmet) == 0:
		b.WriteString("（无未达成目标）\n")
	default:
		for _, g := range unmet {
			text := oneLine(g.Text)
			if text == "" {
				text = fmt.Sprintf("目标 #%d", g.NodeID)
			}
			criteria := oneLine(g.Criteria)
			if criteria == "" {
				criteria = "（无判定标准）"
			}
			b.WriteString(fmt.Sprintf("- %s\n  - 判定标准：%s\n  - 未达成原因：%s\n", text, criteria, oneLine(g.Reason)))
		}
	}
	if len(edgeRuns) > 0 {
		keys := make([]string, 0, len(edgeRuns))
		for k := range edgeRuns {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s×%d", k, edgeRuns[k]))
		}
		b.WriteString(fmt.Sprintf("- 偏锋运行：%s\n", strings.Join(parts, "、")))
	}

	// 发现清单（默认拼装与 {{findings}} 模板变量共用同一张表——单源）。
	findingsTable := func() string {
		if len(fRows) == 0 {
			return "（无登记发现）\n"
		}
		var tb strings.Builder
		tb.WriteString("| # | 类别 | 严重度 | 状态 | 摘要 |\n|---|---|---|---|---|\n")
		for _, f := range fRows {
			summary := oneLine(f.summary)
			if summary == "" {
				summary = fmt.Sprintf("finding #%d", f.id)
			}
			tb.WriteString(fmt.Sprintf("| #%d | %s | %s | %s | %s |\n", f.id, f.class, f.sev, f.status, summary))
		}
		return tb.String()
	}
	b.WriteString("\n## 二、发现清单\n\n")
	b.WriteString(findingsTable())

	b.WriteString("\n## 三、业务差异\n\n")
	if len(diffs) == 0 {
		b.WriteString("（无登记差异）\n")
	} else {
		b.WriteString("| # | 类型 | 严重度 | 状态 | WSTG | 说明 |\n|---|---|---|---|---|---|\n")
		for _, d := range diffs {
			b.WriteString(fmt.Sprintf("| #%d | %s | %s | %s | %s | %s |\n",
				d.ID, d.DiffType, d.Severity, d.Status, d.WSTGRef, oneLine(d.Description)))
		}
	}

	if len(gaps) > 0 {
		b.WriteString("\n## 四、覆盖缺口（未闭合）\n\n")
		for _, g := range gaps {
			if g.State != "closed" {
				b.WriteString(fmt.Sprintf("- 资产 #%d（%s，%s）\n", g.AssetID, g.State, g.Reason))
			}
		}
	}

	if len(auditLines) > 0 {
		b.WriteString("\n## 五、治理与审计摘要（尾部 10 条）\n\n")
		for _, l := range auditLines {
			b.WriteString(l + "\n")
		}
	}
	// REPRO-TOKEN-1 / RC-5：结构化复现确定性消费；骨架按 locale 读取，失败回退 Go 默认拼装。
	reproSection, reproTranscript := s.reportReproductionSection(locale, title, generatedAt, fRows)
	if reproSection != "" {
		b.WriteString("\n")
		b.WriteString(reproSection)
	}
	b.WriteString("\n---\n\n*本初稿由平台确定性拼装生成（数据截至生成时刻）；复现步骤以 `findings.reproduction` 结构化字段为准，模型只补描述/影响/修复建议、不重建复现；报告中心零 LLM 调用，结论与定稿以人工复核为准。*\n")

	body := b.String()
	templateRendered := false
	if tpl != nil && strings.TrimSpace(tpl.Body) != "" {
		body = renderReportTemplate(tpl.Body, map[string]string{
			"title":        title,
			"goal":         oneLine(goal),
			"generated_at": generatedAt,
			"task_status":  status + doneSuffix(done),
			"severity_counts": fmt.Sprintf("critical %d / high %d / medium %d / low %d",
				sevCount["critical"], sevCount["high"], sevCount["medium"], sevCount["low"]),
			"findings":       findingsTable(),
			"findings_count": strconv.Itoa(len(fRows)),
			"diffs_count":    strconv.Itoa(len(diffs)),
			"gaps_count":     strconv.Itoa(len(gaps)),
			"reproduction":   reproSection,
		})
		templateRendered = true
	} else if req.TemplateID > 0 {
		if tpl == nil {
			log.Printf("[report-gen] task=%d 模板 %d 不存在，回退默认拼装", req.TaskID, req.TemplateID)
		} else {
			log.Printf("[report-gen] task=%d 模板 %d 正文为空，回退默认拼装", req.TaskID, req.TemplateID)
		}
	}

	// RC-3：产物落库原子性——先确定产物字节，再在单事务内分配 ID 并「一条带产物元数据
	// 的 INSERT」落报告行，写临时文件后 os.Rename 原子替换受控产物；任一步失败显式
	// os.Remove 临时文件，提交后 rename 失败则补偿 DELETE 并核对错误（fail-visible 记日志）。
	var taskPtr = &req.TaskID
	if err := pg.EnsureReportsSchema(); err != nil {
		writeErr(w, 500, "报告表不可用: "+err.Error())
		return
	}
	var artifactBytes []byte
	if format == "docx" {
		artifactBytes, err = buildReportDocx(s, reportDocxInput{
			Locale:            locale,
			Title:             title,
			GeneratedAt:       generatedAt,
			TaskID:            req.TaskID,
			TaskStatus:        status + doneSuffix(done),
			Goal:              oneLine(goal),
			Description:       oneLine(desc),
			Client:            strings.TrimSpace(req.Client),
			Meta:              meta,
			Findings:          fRows,
			Diffs:             diffs,
			Gaps:              gaps,
			Unmet:             unmet,
			UnmetErr:          unmetErr,
			EdgeRuns:          edgeRuns,
			AuditLines:        auditLines,
			ReproductionLines: reproLinesFromTranscript(reproTranscript.Text),
		})
		if err != nil {
			writeErr(w, 500, "生成 DOCX 失败: "+err.Error())
			return
		}
	} else {
		artifactBytes = []byte(body)
	}
	sum := sha256.Sum256(artifactBytes)
	sha := hex.EncodeToString(sum[:])

	tx, err := pg.Begin()
	if err != nil {
		writeErr(w, 500, "开启报告落库事务失败: "+err.Error())
		return
	}
	committed := false
	var tmpPath string
	rollbackAndCleanup := func() {
		if tmpPath != "" {
			if rerr := os.Remove(tmpPath); rerr != nil && !os.IsNotExist(rerr) {
				log.Printf("[report-gen] task=%d 清理临时产物 %s 失败: %v", req.TaskID, tmpPath, rerr)
			}
			tmpPath = ""
		}
		if !committed {
			if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
				log.Printf("[report-gen] task=%d 回滚报告落库事务失败: %v", req.TaskID, rerr)
			}
		}
	}
	var id int64
	if err := tx.QueryRow(`SELECT nextval(pg_get_serial_sequence('reports','id'))::bigint`).Scan(&id); err != nil {
		rollbackAndCleanup()
		writeErr(w, 500, "分配报告 ID 失败: "+err.Error())
		return
	}
	name, ok := reportSafeFilename(id, format, locale)
	if !ok {
		rollbackAndCleanup()
		writeErr(w, 500, "报告产物文件名不合法")
		return
	}
	rel := reportArtifactDirRel + "/" + name
	abs, _, ok := s.resolveReportControlledPath(rel, reportArtifactDirRel)
	if !ok {
		rollbackAndCleanup()
		writeErr(w, 500, "报告产物路径被安全策略拒绝")
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		rollbackAndCleanup()
		writeErr(w, 500, "建报告产物目录失败: "+err.Error())
		return
	}
	tmpPath, err = writeReportArtifactTemp(filepath.Dir(abs), artifactBytes)
	if err != nil {
		tmpPath = ""
		rollbackAndCleanup()
		writeErr(w, 500, "写报告产物失败: "+err.Error())
		return
	}
	// 0.15.43 #8：任务生成初稿自动打系统标签 reartex:report（forward-only，
	// 人工更新不可移除——db 层强制保留）。
	_, err = tx.Exec(`INSERT INTO reports
(id, title, task_id, source_path, content, created_by, tags, format, locale, artifact_path, artifact_size, artifact_sha256)
VALUES ($1, $2, $3, NULL, $4, 'report-gen', $5, $6, $7, $8, $9, $10)`,
		id, title, taskPtr, body, db.ReportSystemTag, format, locale, rel, len(artifactBytes), sha)
	if err != nil {
		rollbackAndCleanup()
		writeErr(w, 500, err.Error())
		return
	}
	if err := tx.Commit(); err != nil {
		rollbackAndCleanup()
		writeErr(w, 500, "提交报告落库事务失败: "+err.Error())
		return
	}
	committed = true
	if err := os.Rename(tmpPath, abs); err != nil {
		rollbackAndCleanup()
		if _, derr := pg.Exec(`DELETE FROM reports WHERE id=$1`, id); derr != nil {
			log.Printf("[report-gen] task=%d 产物 rename 失败且补偿删除报告 %d 失败: %v (rename: %v)",
				req.TaskID, id, derr, err)
		}
		writeErr(w, 500, "原子替换报告产物失败: "+err.Error())
		return
	}
	tmpPath = ""
	log.Printf("[report-gen] task=%d 生成初稿 report=%d（findings=%d diffs=%d template_rendered=%t locale=%q format=%q sha256=%s）",
		req.TaskID, id, len(fRows), len(diffs), templateRendered, locale, format, sha)
	writeJSON(w, 200, map[string]any{"ok": true, "report_id": id, "title": title,
		"findings": len(fRows), "diffs": len(diffs), "template_rendered": templateRendered,
		"format": format, "locale": locale, "artifact_sha256": sha})
}

// writeReportArtifactTemp 在同目录以 O_EXCL 建唯一临时产物（避免符号链接跟随），
// 供后续 os.Rename 原子替换目标产物；失败时自行清理临时文件。
func writeReportArtifactTemp(dir string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, ".report-artifact-*.tmp")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	cleanup := func(ferr error) (string, error) {
		_ = f.Close()
		if rerr := os.Remove(tmp); rerr != nil && !os.IsNotExist(rerr) {
			log.Printf("[report-gen] 清理临时产物 %s 失败: %v", tmp, rerr)
		}
		return "", ferr
	}
	if err := f.Chmod(0o640); err != nil {
		return cleanup(err)
	}
	if _, err := f.Write(data); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		if rerr := os.Remove(tmp); rerr != nil && !os.IsNotExist(rerr) {
			log.Printf("[report-gen] 清理临时产物 %s 失败: %v", tmp, rerr)
		}
		return "", err
	}
	return tmp, nil
}

// reportIssuerMeta 是按「模板 > 单例设置」解析出的出具方元数据。
type reportIssuerMeta struct {
	CompanyName   string
	CompanyNameEN string
	LogoPath      string
	PersonnelJSON string
	CVSSVersion   string
}

func (m reportIssuerMeta) company(locale string) string {
	if locale == report.LocaleENUS && strings.TrimSpace(m.CompanyNameEN) != "" {
		return strings.TrimSpace(m.CompanyNameEN)
	}
	return strings.TrimSpace(m.CompanyName)
}

func (m reportIssuerMeta) personnel(locale string) []string {
	var people []struct {
		Name    string `json:"name"`
		Role    string `json:"role"`
		Contact string `json:"contact"`
	}
	if err := json.Unmarshal([]byte(m.PersonnelJSON), &people); err != nil {
		return nil
	}
	// 职务括号按 locale 取辞典（中文全角「（职务）」，英文半角 " (Role)"）。
	roleFmt := report.DocxLabel(locale, "format.personnel_role")
	out := make([]string, 0, len(people))
	for _, p := range people {
		s := strings.TrimSpace(p.Name)
		if r := strings.TrimSpace(p.Role); r != "" {
			s += fmt.Sprintf(roleFmt, r)
		}
		if c := strings.TrimSpace(p.Contact); c != "" {
			s += " " + c
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// reportDocxInput 是构建确定性 DOCX 的全部事实（无时钟、无 LLM）。
type reportDocxInput struct {
	Locale            string
	Title             string
	GeneratedAt       string
	TaskID            int64
	TaskStatus        string
	Goal              string
	Description       string
	Client            string
	Meta              reportIssuerMeta
	Findings          []reportFindingRow
	Diffs             []*db.BizLayerDiff
	Gaps              []*db.CoverageGap
	Unmet             []db.UnmetGoal
	UnmetErr          error
	EdgeRuns          map[string]int
	AuditLines        []string
	ReproductionLines []string // 结构化复现 transcript 的有界纯文本行（零 LLM）
}

// buildReportDocx 只把确定性骨架与标签本地化，中文 findings.report / 摘要原文保留。
func buildReportDocx(s *Server, in reportDocxInput) ([]byte, error) {
	loc := normalizeReportLocale(in.Locale)
	L := func(key string) string { return report.DocxLabel(loc, key) }
	b := newDocxBuilder().withLocale(loc)
	company := in.Meta.company(loc)

	// 安全 Logo 仅在为受控 PNG 且尺寸合法时嵌入封面（非 PNG 不引入转换依赖）；
	// 已配置却无法嵌入时显式记日志，避免静默丢图。
	if png, ok := s.reportLogoPNGForDocx(in.Meta.LogoPath); ok {
		b.image(png, "")
	} else if strings.TrimSpace(in.Meta.LogoPath) != "" {
		log.Printf("[report-gen] task=%d Logo %q 非有效 PNG，DOCX 封面未嵌入（请重新上传 PNG）", in.TaskID, in.Meta.LogoPath)
	}
	sep := L("meta.separator")
	metaRows := [][2]string{
		{L("meta.issuer"), company},
		{L("meta.task"), fmt.Sprintf("#%d · %s", in.TaskID, in.TaskStatus)},
		{L("meta.generated_at"), in.GeneratedAt},
		{L("meta.generated_by"), L("meta.deterministic")},
		{L("cvss.version"), strings.TrimSpace(in.Meta.CVSSVersion)},
	}
	if in.Client != "" {
		metaRows = append(metaRows, [2]string{L("meta.client"), in.Client})
	}
	if people := in.Meta.personnel(loc); len(people) > 0 {
		metaRows = append(metaRows, [2]string{L("meta.personnel"), strings.Join(people, ", ")})
	}
	sevCount := map[string]int{}
	for _, f := range in.Findings {
		sevCount[f.sev]++
	}
	b.cover(in.Title, metaRows, sevCount)
	b.toc()
	b.headerFooter(company + " · " + L("header.report"))

	// 章节一：执行概览
	b.heading(1, L("chapter.overview"), "")
	b.para(L("meta.task") + sep + fmt.Sprintf("#%d", in.TaskID))
	b.para(L("meta.task_status") + sep + in.TaskStatus)
	b.para(L("meta.goal") + sep + oneLine(in.Goal))
	b.para(L("meta.scope") + sep + oneLine(in.Description))
	b.para(fmt.Sprintf("%s: %d (critical %d / high %d / medium %d / low %d)",
		L("chapter.findings"), len(in.Findings), sevCount["critical"], sevCount["high"], sevCount["medium"], sevCount["low"]))

	if in.UnmetErr != nil {
		b.heading(2, L("chapter.unmet_goals"), "")
		b.para(L("note.unmet_read_failed"))
	} else if len(in.Unmet) > 0 {
		b.heading(2, L("chapter.unmet_goals"), "")
		for _, g := range in.Unmet {
			text := oneLine(g.Text)
			if text == "" {
				text = fmt.Sprintf("%s #%d", L("meta.goal"), g.NodeID)
			}
			criteria := oneLine(g.Criteria)
			if criteria == "" {
				criteria = L("note.no_criteria")
			}
			b.para("- " + text)
			b.para("  " + L("table.value") + sep + criteria)
			b.para("  " + L("table.reason") + sep + oneLine(g.Reason))
		}
	} else {
		b.para(L("note.no_unmet"))
	}
	if len(in.EdgeRuns) > 0 {
		keys := make([]string, 0, len(in.EdgeRuns))
		for k := range in.EdgeRuns {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s×%d", k, in.EdgeRuns[k]))
		}
		b.para(L("meta.edge_runs") + sep + strings.Join(parts, ", "))
	}

	// 章节二：发现清单（严重度标签本地化，摘要保留源语言）
	b.heading(1, L("chapter.findings"), "")
	if len(in.Findings) == 0 {
		b.para(L("note.no_findings"))
	} else {
		rows := make([][]string, 0, len(in.Findings))
		for _, f := range in.Findings {
			summary := oneLine(f.summary)
			if summary == "" {
				summary = fmt.Sprintf("finding #%d", f.id)
			}
			rows = append(rows, []string{
				"#" + strconv.FormatInt(f.id, 10), f.class,
				docxSeverity(f.sev, loc), f.status, summary,
			})
		}
		b.table([]string{L("table.number"), L("table.category"), L("table.severity"), L("table.status"), L("table.summary")}, rows)
	}

	// 章节三：业务差异
	b.heading(1, L("chapter.biz_diffs"), "")
	if len(in.Diffs) == 0 {
		b.para(L("note.no_diffs"))
	} else {
		rows := make([][]string, 0, len(in.Diffs))
		for _, d := range in.Diffs {
			rows = append(rows, []string{
				fmt.Sprintf("#%d", d.ID), d.DiffType, docxSeverity(d.Severity, loc),
				d.Status, d.WSTGRef, oneLine(d.Description),
			})
		}
		b.table([]string{L("table.number"), L("table.type"), L("table.severity"), L("table.status"), L("table.wstg"), L("table.description")}, rows)
	}

	// 章节四：覆盖缺口
	var openGaps []string
	for _, g := range in.Gaps {
		if g.State != "closed" {
			openGaps = append(openGaps, fmt.Sprintf("- %s #%d (%s, %s)", L("table.asset"), g.AssetID, g.State, g.Reason))
		}
	}
	if len(openGaps) > 0 {
		b.heading(1, L("chapter.coverage_gaps"), "")
		for _, line := range openGaps {
			b.para(line)
		}
	}

	// 章节五：治理与审计摘要
	if len(in.AuditLines) > 0 {
		b.heading(1, L("chapter.audit"), "")
		for _, line := range in.AuditLines {
			b.para(line)
		}
	}

	// 章节六（可选）：结构化复现步骤（确定性消费，有界收敛）。
	if len(in.ReproductionLines) > 0 {
		b.heading(1, reproDocxHeading(loc), "")
		for _, line := range in.ReproductionLines {
			b.para(line)
		}
	}

	// 交付说明与复现边界均按 locale 取辞典（简体值与旧版逐字节一致）。
	b.heading(2, L("chapter.editorial_note"), "")
	b.para(L("note.translation_boundary"))
	b.para(L("note.repro_boundary"))
	return b.build()
}

func reproDocxHeading(locale string) string {
	return report.DocxLabel(locale, "chapter.repro")
}

// reportFindingRow 是报告正文发现清单的唯一事实行（与 findings WHERE task_id=$1 同口径）。
type reportFindingRow struct {
	id           int64
	class        string
	sev          string
	status       string
	summary      string
	assetIDs     []byte
	reproduction json.RawMessage // REPRO-TOKEN-1 / RC-5：结构化复现配方，只读消费
}

// reportReproTranscript 是有界复现 transcript 的渲染结果。
type reportReproTranscript struct {
	Text      string
	Truncated bool
	Findings  int
	Steps     int
}

// appendReportBounded 按总预算追加 transcript 片段；超限时保留首段并返回 true。
func appendReportBounded(b *strings.Builder, used *int, chunk string) bool {
	remaining := reportTranscriptMaxBytes - *used
	if remaining <= 0 {
		return true
	}
	if len(chunk) <= remaining {
		b.WriteString(chunk)
		*used += len(chunk)
		return false
	}
	clipped, _ := traffic.BoundedPreview(chunk, remaining)
	b.WriteString(clipped)
	*used += len(clipped)
	return true
}

// buildReportReproTranscript 确定性消费结构化 reproduction，按步骤顺序渲染有界预览：
// 单步 response ≤2000B（保留首段证明片段），全报告 transcript 总量 ≤22000B；
// 不按模型名区分、不调用模型重建步骤、不读取正文文件。
func buildReportReproTranscript(rows []reportFindingRow) reportReproTranscript {
	var b strings.Builder
	used := 0
	out := reportReproTranscript{}
	truncated := false
	for _, f := range rows {
		var r db.Reproduction
		if len(f.reproduction) == 0 || json.Unmarshal(f.reproduction, &r) != nil || len(r.Steps) == 0 {
			continue
		}
		out.Findings++
		var head strings.Builder
		fmt.Fprintf(&head, "\n### 发现 #%d（结构化复现，%d 步）\n", f.id, len(r.Steps))
		if entry, _ := traffic.BoundedPreview(oneLine(r.EntryPoint), 300); entry != "" {
			head.WriteString("- 入口点：" + entry + "\n")
		}
		for i, p := range r.Prerequisites {
			if i >= 5 {
				break
			}
			if c, _ := traffic.BoundedPreview(oneLine(p), 200); c != "" {
				head.WriteString("- 前置条件：" + c + "\n")
			}
		}
		if prov, _ := traffic.BoundedPreview(oneLine(r.Provenance), 200); prov != "" {
			head.WriteString("- 来源说明：" + prov + "\n")
		}
		truncated = appendReportBounded(&b, &used, head.String()) || truncated
		if truncated {
			break
		}
		for i, st := range r.Steps {
			out.Steps++
			reqPrev, _ := traffic.BoundedPreview(strings.TrimSpace(st.Request), reportStepResponsePreviewMaxBytes)
			respPrev, _ := traffic.BoundedPreview(strings.TrimSpace(st.Response), reportStepResponsePreviewMaxBytes)
			reqPrev = strings.ReplaceAll(reqPrev, "```", "'''")
			respPrev = strings.ReplaceAll(respPrev, "```", "'''")
			var step strings.Builder
			fmt.Fprintf(&step, "\n#### 步骤 %d\n", i+1)
			if reqPrev != "" {
				step.WriteString("请求（有界预览）：\n```http\n" + reqPrev + "\n```\n")
			}
			if respPrev != "" {
				step.WriteString("响应（≤2000B 首段证明片段预览）：\n```http\n" + respPrev + "\n```\n")
			}
			if expected, _ := traffic.BoundedPreview(oneLine(st.Expected), 400); expected != "" {
				step.WriteString("- 预期：" + expected + "\n")
			}
			if proves, _ := traffic.BoundedPreview(oneLine(st.Proves), 400); proves != "" {
				step.WriteString("- 证明：" + proves + "\n")
			}
			truncated = appendReportBounded(&b, &used, step.String()) || truncated
			if truncated {
				break
			}
		}
		if truncated {
			break
		}
	}
	if truncated {
		note := "\n> 复现 transcript 已达 22000B 有界上限，后续步骤省略；完整内容以 findings.reproduction 结构化字段为准。\n"
		appendReportBounded(&b, &used, note)
	}
	out.Text = b.String()
	out.Truncated = truncated
	return out
}

// reproLinesFromTranscript 把有界 transcript 转成 DOCX 确定性纯文本行（总长不放大）。
func reproLinesFromTranscript(text string) []string {
	if text == "" {
		return nil
	}
	lines := []string{}
	used := 0
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(raw, "#### "), "### "))
		line = strings.TrimPrefix(line, "```http")
		line = strings.TrimSuffix(line, "```")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if c, _ := traffic.BoundedPreview(line, reportStepResponsePreviewMaxBytes); c != "" {
			line = c
		}
		if used+len(line) > reportTranscriptMaxBytes {
			break
		}
		used += len(line)
		lines = append(lines, line)
	}
	return lines
}

// reportSkeletonRoots 返回可编辑报告骨架目录的候选根（不猜绝对路径）。
func (s *Server) reportSkeletonRoots() []string {
	roots := []string{}
	if s != nil && s.skillDir != "" {
		roots = append(roots, s.skillDir)
	}
	return append(roots, "skills")
}

// loadReportSkeleton 按 locale 读取 skills/report-skeleton/<locale>/SKILL.md；
// 读取失败/超限/空骨架均返回 false，由调用方回退 Go 默认拼装。零 LLM。
func (s *Server) loadReportSkeleton(locale string) (string, bool) {
	loc := normalizeReportLocale(locale)
	for _, root := range s.reportSkeletonRoots() {
		p := filepath.Join(root, "report-skeleton", loc, "SKILL.md")
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 || len(raw) > reportSkeletonMaxBytes {
			continue
		}
		text := strings.TrimSpace(string(raw))
		const startMark, endMark = "<!-- skeleton:start -->", "<!-- skeleton:end -->"
		if i := strings.Index(text, startMark); i >= 0 {
			text = text[i+len(startMark):]
			if j := strings.Index(text, endMark); j >= 0 {
				text = text[:j]
			}
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		clipped, _ := traffic.BoundedPreview(text, reportSkeletonMaxBytes)
		return clipped, true
	}
	return "", false
}

// defaultReportReproScaffold 是骨架读取失败时的 Go 默认拼装（方法论与清单占位）。
func defaultReportReproScaffold(locale string) string {
	switch normalizeReportLocale(locale) {
	case report.LocaleENUS:
		return "## Reproduction Evidence (Structured)\n\n> Reproduction steps come only from `findings.reproduction` (deterministic); models may supplement description/impact/remediation but must never rebuild steps.\n\n### Methodology\n- Deterministic consumption; per-step response preview ≤2000 B; total transcript ≤22000 B (model-name agnostic).\n\n### Review Checklist\n- [ ] Step order matches captured evidence\n- [ ] Description / impact / remediation reviewed by human\n\n{{reproduction_steps}}\n"
	case report.LocaleZHTW:
		return "## 重現證據（結構化欄位）\n\n> 復現步驟以 `findings.reproduction` 結構化欄位為準（確定性消費）；模型只補描述／影響／修復，不得重建復現步驟。\n\n### 方法論\n- 確定性消費；單步 response 預覽 ≤2000B；transcript 總量 ≤22000B（不按模型名區分）。\n\n### 複核清單\n- [ ] 步驟順序與真實流量一致\n- [ ] 描述／影響／修復經人工複核\n\n{{reproduction_steps}}\n"
	default:
		return "## 复现证据（结构化字段）\n\n> 复现步骤以 `findings.reproduction` 结构化字段为准（确定性消费，禁 LLM 重建复现）；模型只补描述/影响/修复。\n\n### 方法论\n- 确定性消费；单步 response 预览 ≤2000B；总 transcript ≤22000B（不按模型名区分）。\n\n### 复核清单\n- [ ] 步骤顺序与真实流量一致\n- [ ] 描述 / 影响 / 修复经人工复核\n\n{{reproduction_steps}}\n"
	}
}

// reportReproductionSection 渲染有界复现章节；骨架读取失败回退 Go 默认拼装。
func (s *Server) reportReproductionSection(locale, title, generatedAt string, rows []reportFindingRow) (string, reportReproTranscript) {
	tr := buildReportReproTranscript(rows)
	if tr.Findings == 0 {
		return "", tr
	}
	vars := map[string]string{
		"title":              title,
		"generated_at":       generatedAt,
		"reproduction_steps": tr.Text,
	}
	scaffold, ok := s.loadReportSkeleton(locale)
	if !ok {
		scaffold = defaultReportReproScaffold(locale)
	}
	return renderReportTemplate(scaffold, vars), tr
}

// filterReportFindings 校验 finding_ids 全部属于本任务并应用已确认过滤：
// 未传 finding_ids 时保留全集，顺序沿用原 SQL（severity, id），不做重排。
func filterReportFindings(rows []reportFindingRow, ids []int64, confirmedOnly bool) ([]reportFindingRow, error) {
	if len(ids) == 0 && !confirmedOnly {
		return rows, nil
	}
	own := make(map[int64]struct{}, len(rows))
	for _, f := range rows {
		own[f.id] = struct{}{}
	}
	want := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := own[id]; !ok {
			return nil, fmt.Errorf("finding_id %d 不属于当前任务", id)
		}
		want[id] = struct{}{}
	}
	out := make([]reportFindingRow, 0, len(rows))
	for _, f := range rows {
		if len(want) > 0 {
			if _, ok := want[f.id]; !ok {
				continue
			}
		}
		if confirmedOnly && f.status != "confirmed" {
			continue
		}
		out = append(out, f)
	}
	return out, nil
}

// renderReportTemplate 按模板渲染：{{变量}} 占位整体替换；未提供的变量保留
// 原样——不静默吞掉，模板作者能看到哪里写错了（fail-visible）。
func renderReportTemplate(tpl string, vars map[string]string) string {
	if len(vars) == 0 {
		return tpl
	}
	// 固定键序 + NewReplacer 单次扫描：杜绝 map 迭代随机顺序与替换值被二次替换。
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys)*2)
	for _, k := range keys {
		pairs = append(pairs, "{{"+k+"}}", vars[k])
	}
	return strings.NewReplacer(pairs...).Replace(tpl)
}

// oneLine 取多行文本的首行（表格/概览里的单行化）。
func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// doneSuffix 是完成时间尾巴（空时无）。
func doneSuffix(done string) string {
	if done == "" {
		return ""
	}
	return " ｜ 完成于 " + done
}
