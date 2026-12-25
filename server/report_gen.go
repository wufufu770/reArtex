package server

// 报告生成器（0.14.5，批次四 D1）：任务维度报告初稿的【确定性拼装】——
// findings / biz 差异 / 覆盖缺口 / 偏锋概况 / 审计摘要全量来自库内事实，
// 不引入模型判断（LLM 润色是后续可选项，终审永远人工）。生成稿以
// created_by='report-gen' 标记初稿来源，报告中心可见、可编辑、可导出。
//
// RC-2：出具方元数据优先级「模板 > 单例设置」；选模板自动预填 locale。
// RC-3：按 format=md|docx 与 locale 落产物到受控目录并持久化格式/语言/大小/SHA-256；
// 只翻译确定性标签与骨架（report 包三语辞典），findings.report 中文正文不机翻。
// 零 LLM、5 路事实读取失败即 500、同 fixture 字节可复现的纪律不变。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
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
		writeErr(w, 404, "任务不存在")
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

	// ---- findings（severity 分组 + 清单）----
	fRows := []reportFindingRow{}
	// REPORT-GEN-ERR-1：报告正文的 5 路事实数据任一读失败即中止（500，不落半残报告），
	// 绝不把「库坏了」写成「发现 0 条 / 差异 0 条 / 缺口 0 条」并谎报 ok:true。
	fr, err := pg.Query(`SELECT id, vulnclass, severity, status, COALESCE(NULLIF(summary,''), NULLIF(name,'')), asset_ids
FROM findings WHERE task_id=$1 ORDER BY severity, id`, req.TaskID)
	if err != nil {
		writeErr(w, 500, "读取报告发现清单失败: "+err.Error())
		return
	}
	for fr.Next() {
		var f reportFindingRow
		if err := fr.Scan(&f.id, &f.class, &f.sev, &f.status, &f.summary, &f.assetIDs); err != nil {
			fr.Close()
			writeErr(w, 500, "扫描报告发现清单失败: "+err.Error())
			return
		}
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
	b.WriteString("\n---\n\n*本初稿由平台确定性拼装生成（数据截至生成时刻）；结论与定稿以人工复核为准。*\n")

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
		})
		templateRendered = true
	} else if req.TemplateID > 0 {
		if tpl == nil {
			log.Printf("[report-gen] task=%d 模板 %d 不存在，回退默认拼装", req.TaskID, req.TemplateID)
		} else {
			log.Printf("[report-gen] task=%d 模板 %d 正文为空，回退默认拼装", req.TaskID, req.TemplateID)
		}
	}

	var taskPtr = &req.TaskID
	// 0.15.43 #8：任务生成初稿自动打系统标签 reartex:report（forward-only，
	// 人工更新不可移除——db 层强制保留）。
	id, err := pg.CreateReport(title, body, "report-gen", taskPtr, "", db.ReportSystemTag)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// RC-3：按格式落产物到受控目录并记录 SHA-256；任一步失败则回滚报告行，
	// 不留「报告已落库但下载缺失」的半份产物。
	var artifactBytes []byte
	if format == "docx" {
		artifactBytes, err = buildReportDocx(s, reportDocxInput{
			Locale:      locale,
			Title:       title,
			GeneratedAt: generatedAt,
			TaskID:      req.TaskID,
			TaskStatus:  status + doneSuffix(done),
			Goal:        oneLine(goal),
			Description: oneLine(desc),
			Client:      strings.TrimSpace(req.Client),
			Meta:        meta,
			Findings:    fRows,
			Diffs:       diffs,
			Gaps:        gaps,
			Unmet:       unmet,
			UnmetErr:    unmetErr,
			EdgeRuns:    edgeRuns,
			AuditLines:  auditLines,
		})
		if err != nil {
			_, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id)
			writeErr(w, 500, "生成 DOCX 失败: "+err.Error())
			return
		}
	} else {
		artifactBytes = []byte(body)
	}
	sum := sha256.Sum256(artifactBytes)
	sha := hex.EncodeToString(sum[:])
	name, ok := reportSafeFilename(id, format, locale)
	if !ok {
		_, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id)
		writeErr(w, 500, "报告产物文件名不合法")
		return
	}
	rel := reportArtifactDirRel + "/" + name
	abs, _, ok := s.resolveReportControlledPath(rel, reportArtifactDirRel)
	if !ok {
		_, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id)
		writeErr(w, 500, "报告产物路径被安全策略拒绝")
		return
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
		_, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id)
		writeErr(w, 500, "建报告产物目录失败: "+err.Error())
		return
	}
	if err := writeReportArtifact(abs, artifactBytes); err != nil {
		_, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id)
		writeErr(w, 500, "写报告产物失败: "+err.Error())
		return
	}
	if _, err := pg.Exec(`UPDATE reports SET format=$2, locale=$3, artifact_path=$4, artifact_size=$5, artifact_sha256=$6 WHERE id=$1`,
		id, format, locale, rel, len(artifactBytes), sha); err != nil {
		_, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id)
		writeErr(w, 500, "保存报告产物元数据失败: "+err.Error())
		return
	}
	log.Printf("[report-gen] task=%d 生成初稿 report=%d（findings=%d diffs=%d template_rendered=%t locale=%q format=%q sha256=%s）",
		req.TaskID, id, len(fRows), len(diffs), templateRendered, locale, format, sha)
	writeJSON(w, 200, map[string]any{"ok": true, "report_id": id, "title": title,
		"findings": len(fRows), "diffs": len(diffs), "template_rendered": templateRendered,
		"format": format, "locale": locale, "artifact_sha256": sha})
}

// writeReportArtifact 以 O_NOFOLLOW 写受控产物，避免符号链接换名写入。
func writeReportArtifact(abs string, data []byte) error {
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNoFollow, 0o640)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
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

func (m reportIssuerMeta) personnel() []string {
	var people []struct {
		Name    string `json:"name"`
		Role    string `json:"role"`
		Contact string `json:"contact"`
	}
	if err := json.Unmarshal([]byte(m.PersonnelJSON), &people); err != nil {
		return nil
	}
	out := make([]string, 0, len(people))
	for _, p := range people {
		s := strings.TrimSpace(p.Name)
		if r := strings.TrimSpace(p.Role); r != "" {
			s += "（" + r + "）"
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
	Locale      string
	Title       string
	GeneratedAt string
	TaskID      int64
	TaskStatus  string
	Goal        string
	Description string
	Client      string
	Meta        reportIssuerMeta
	Findings    []reportFindingRow
	Diffs       []*db.BizLayerDiff
	Gaps        []*db.CoverageGap
	Unmet       []db.UnmetGoal
	UnmetErr    error
	EdgeRuns    map[string]int
	AuditLines  []string
}

// buildReportDocx 只把确定性骨架与标签本地化，中文 findings.report / 摘要原文保留。
func buildReportDocx(s *Server, in reportDocxInput) ([]byte, error) {
	loc := normalizeReportLocale(in.Locale)
	L := func(key string) string { return report.DocxLabel(loc, key) }
	b := newDocxBuilder().withLocale(loc)
	company := in.Meta.company(loc)

	// 安全 Logo 仅在为受控 PNG 且尺寸合法时嵌入封面（非 PNG 不引入转换依赖）。
	if png, ok := s.reportLogoPNGForDocx(in.Meta.LogoPath); ok {
		b.image(png, "")
	}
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
	if people := in.Meta.personnel(); len(people) > 0 {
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
	b.para(L("meta.task") + b.metaSep() + fmt.Sprintf("#%d", in.TaskID))
	b.para(L("meta.task_status") + b.metaSep() + in.TaskStatus)
	b.para(L("meta.goal") + b.metaSep() + oneLine(in.Goal))
	b.para(L("meta.scope") + b.metaSep() + oneLine(in.Description))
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
			b.para("  " + L("table.value") + b.metaSep() + criteria)
			b.para("  " + L("table.reason") + b.metaSep() + oneLine(g.Reason))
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
		b.para(L("meta.edge_runs") + b.metaSep() + strings.Join(parts, ", "))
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

	// 交付说明：明确「只翻译确定性标签与骨架，中文正文不机翻」的边界。
	b.heading(2, L("chapter.editorial_note"), "")
	b.para(L("note.translation_boundary"))
	return b.build()
}

// reportFindingRow 是报告正文发现清单的唯一事实行（与 findings WHERE task_id=$1 同口径）。
type reportFindingRow struct {
	id       int64
	class    string
	sev      string
	status   string
	summary  string
	assetIDs []byte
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
	out := tpl
	for k, v := range vars {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return out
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
