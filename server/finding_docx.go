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
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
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
	if f.Report == "" {
		writeErr(w, 404, "该漏洞还没有报告（reporter 未写入或报告为空）")
		return
	}
	body, err := s.buildFindingDocx(f, time.Now())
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
	b.heading(1, "详细报告", "")
	b.md(f.Report)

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

	// 流量证据引用：只写绑定 id 与角色（卡面纪律），完整正文见证据链导出。
	b.heading(1, "流量证据引用", "")
	tr, err := s.m.pg.GetFindingTraffic(context.Background(), id)
	if err != nil {
		return nil, err
	}
	if tr == nil || len(tr.Bindings) == 0 {
		b.para("（未绑定流量证据）")
	} else {
		rows := make([][]string, 0, len(tr.Bindings))
		for _, bd := range tr.Bindings {
			rows = append(rows, []string{
				strconv.FormatInt(bd.ID, 10),
				bd.Role,
				bd.SnapshotID,
				bd.Note,
			})
		}
		b.table([]string{"绑定 ID", "角色", "快照", "说明"}, rows)
	}

	// 证据标注图（F-08）：红框标注图按入库顺序全量嵌入；单图字节缺失跳过并
	// 记错误行（fail-visible，不静默丢内容也不炸整份报告）。
	images, err := s.m.pg.ListRenderImagesForFinding(id, db.RenderImageAnnotation)
	if err != nil {
		return nil, err
	}
	if len(images) > 0 {
		b.heading(1, "证据标注图", "")
		for _, img := range images {
			png, err := s.renderStore().ReadAll(img.Hash)
			if err != nil {
				b.para("⚠ 标注图 #" + strconv.FormatInt(img.ID, 10) + " 字节读取失败（已跳过）：" + err.Error())
				continue
			}
			caption := strings.TrimSpace(img.Summary)
			if caption == "" {
				caption = "标注图 #" + strconv.FormatInt(img.ID, 10)
			}
			if img.SnapshotID != "" {
				caption += " · 快照 " + img.SnapshotID
			}
			b.image(png, caption)
		}
	}

	// 附件页图（F-09）：附件自动转图结果按附件名分节嵌入（报告可直接看图，
	// 不用下载原文件）；单图字节缺失跳过并记错误行，同标注图口径。
	pages, err := s.m.pg.ListRenderImagesForFinding(id, db.RenderImageAttachmentPage)
	if err != nil {
		return nil, err
	}
	if len(pages) > 0 {
		b.heading(1, "附件页图", "")
		lastSource := ""
		for _, img := range pages {
			png, err := s.renderStore().ReadAll(img.Hash)
			if err != nil {
				b.para("⚠ 附件页图 #" + strconv.FormatInt(img.ID, 10) + " 字节读取失败（已跳过）：" + err.Error())
				continue
			}
			if img.SourceName != "" && img.SourceName != lastSource {
				b.heading(2, "附件："+img.SourceName, "")
				lastSource = img.SourceName
			}
			b.image(png, img.Summary)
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
