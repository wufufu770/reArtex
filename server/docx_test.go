package server

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// docx 生成器单测（0.15.29）：Markdown 子集 → OOXML 的转换纪律钉死。

func openDocx(t *testing.T, body []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("docx 不是合法 zip: %v", err)
	}
	parts := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		parts[f.Name] = buf.String()
	}
	// 最小包完整性：五个 part 一个不能少。
	for _, name := range []string{"[Content_Types].xml", "_rels/.rels", "word/document.xml", "word/_rels/document.xml.rels", "word/styles.xml"} {
		if _, ok := parts[name]; !ok {
			t.Fatalf("docx 缺少 part: %s", name)
		}
	}
	return parts
}

func TestRenderDocxMarkdownSubset(t *testing.T) {
	md := "# 概述\n\n这是一个 **SQL 注入** 漏洞，参数 `id`。\n\n## 复现步骤\n\n- 第一步\n- 第二步\n\n1. 有序甲\n2. 有序乙\n\n```sql\nSELECT * FROM users WHERE id='1'\n```\n\n普通段落 <script>alert(1)</script> 保持转义。"
	body, err := renderDocx(md)
	if err != nil {
		t.Fatal(err)
	}
	parts := openDocx(t, body)
	doc := parts["word/document.xml"]

	for _, want := range []string{
		`<w:pStyle w:val="Heading1"/>`, // 一级标题
		`<w:pStyle w:val="Heading2"/>`, // 二级标题
		`SQL 注入`,                       // 加粗文本保留
		`<w:b/>`,                       // 加粗属性
		`ListParagraph`,                // 列表样式
		`>• <`,                         // 无序 marker（独立 run）
		`>第一步<`,                        // 列表项文本（marker 后独立 run）
		`>1. <`,                        // 有序 marker
		`>有序甲<`,                        // 有序项文本
		`CodeBlock`,                    // 代码块样式
		`SELECT * FROM users`,          // 代码块内容
		`&lt;script&gt;`,               // XML 转义
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("document.xml 缺少 %q", want)
		}
	}
	// 行内代码走 InlineCode 字符样式。
	if !strings.Contains(doc, `InlineCode`) {
		t.Fatal("行内代码应挂 InlineCode 字符样式")
	}
}

func TestMarkdownToBlocksSubsetsOutside(t *testing.T) {
	// 子集外语法（表格行/HTML）原样落段落——宁朴素勿丢内容。
	blocks := markdownToBlocks("| a | b |\n|---|---|\n| 1 | 2 |\n\n<h1>raw</h1>")
	if len(blocks) != 5 {
		t.Fatalf("应有 5 个块，得到 %d", len(blocks))
	}
	for _, bl := range blocks {
		if bl.kind != "p" {
			t.Fatalf("子集外语法应全部落段落，得到 %q", bl.kind)
		}
	}
}

func TestDocxInlineRunsOrderAndNesting(t *testing.T) {
	// 行内样式按命中位置切分；加粗嵌行内代码以先命中者为准（不支持嵌套）。
	runs := docxInlineRuns("前缀 **加粗** 中缀 `code` 尾巴")
	if len(runs) != 5 {
		t.Fatalf("应切 5 个 run，得到 %d: %v", len(runs), runs)
	}
	if runs[0][0] != "前缀 " || runs[1][0] != "加粗" || runs[1][1] != "1" {
		t.Fatalf("加粗 run 切分错误: %v", runs[:2])
	}
	if runs[3][0] != "code" || runs[3][2] != "1" {
		t.Fatalf("行内代码 run 切分错误: %v", runs[3])
	}
	// 纯文本单 run。
	if runs := docxInlineRuns("plain"); len(runs) != 1 || runs[0][0] != "plain" {
		t.Fatalf("纯文本应单 run: %v", runs)
	}
}

func TestDocxLargeReportRenders(t *testing.T) {
	// 大报告（>1000 行）渲染不炸、zip 完整——reporter 长报告的现实规模。
	var b strings.Builder
	for i := 0; i < 1200; i++ {
		b.WriteString("## 段落\n\n正文内容，包含 **加粗** 与 `code`。\n\n```bash\ncurl -X GET http://x\n```\n\n")
	}
	body, err := renderDocx(b.String())
	if err != nil {
		t.Fatal(err)
	}
	openDocx(t, body)
}

// ── F-03 pro 组装器（0.15.179）───────────────────────────────────────────────

func TestDocxBuilderProParts(t *testing.T) {
	// pro 版式：封面/目录域/页眉脚/表格/分页/严重度着色——分区与引用三处对齐。
	b := newDocxBuilder()
	b.headerFooter("reArtex 渗透测试报告")
	b.cover("合并测试报告", [][2]string{{"生成时间", "2026-12-05 10:00"}},
		map[string]int{"critical": 1, "high": 2, "medium": 1})
	b.toc()
	b.heading(1, "漏洞详情", "")
	b.heading(2, "注入［严重］", "critical")
	b.para("正文一段 **加粗**。")
	b.code("curl http://target/?id=1")
	b.table([]string{"时间", "结论"}, [][]string{{"2026-12-05", "复现"}})
	b.pageBreak()
	body, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	assertZipLegalModified(t, body) // DOCX 本身是 ZIP：不得产生 DOS 1980-00-00
	parts := openDocx(t, body)
	doc := parts["word/document.xml"]

	// 页眉脚分区 + 三处引用对齐（content-types / doc rels / sectPr）。
	for _, name := range []string{"word/header1.xml", "word/footer1.xml"} {
		if _, ok := parts[name]; !ok {
			t.Fatalf("缺少 %s", name)
		}
	}
	for _, want := range []string{
		"/word/header1.xml", "/word/footer1.xml", // [Content_Types].xml
		`relationships/header" Target="header1.xml"`, // document.xml.rels
		`relationships/footer" Target="footer1.xml"`,
		`<w:headerReference w:type="default" r:id="rIdArtexH"/>`, // sectPr
		`<w:footerReference w:type="default" r:id="rIdArtexF"/>`,
	} {
		where := parts["[Content_Types].xml"] + parts["word/_rels/document.xml.rels"] + doc
		if !strings.Contains(where, want) {
			t.Fatalf("页眉脚引用缺失 %q", want)
		}
	}
	if !strings.Contains(parts["word/footer1.xml"], `<w:instrText xml:space="preserve"> PAGE </w:instrText>`) {
		t.Fatal("页脚应有 PAGE 域")
	}
	if !strings.Contains(parts["word/header1.xml"], "reArtex 渗透测试报告") {
		t.Fatal("页眉文本缺失")
	}
	// 目录域：instrText 是 TOC 且带标题层级开关。
	if !strings.Contains(doc, ` TOC \o &quot;1-3&quot; \h \z \u `) {
		t.Fatal("目录域缺失")
	}
	// 严重度着色（红底）与表格、分页。
	for _, want := range []string{
		`w:fill="C00000"`,       // critical 红底
		`<w:tbl>`,               // 表格
		`<w:tblHeader/>`,        // 表头跨页重复
		`<w:br w:type="page"/>`, // 分页
		`>合并测试报告<`,              // 封面标题
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("document.xml 缺少 %q", want)
		}
	}
	// 封面统计表带中文严重度标签。
	if !strings.Contains(doc, ">严重<") || !strings.Contains(doc, ">高危<") {
		t.Fatal("封面严重度统计缺失")
	}
}

func TestRenderDocxPlainNoHeaderFooter(t *testing.T) {
	// 纯 Markdown 入口不产页眉脚分区（不用不产，分区按需对齐）。
	body, err := renderDocx("# 标题\n\n正文")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == "word/header1.xml" || f.Name == "word/footer1.xml" {
			t.Fatalf("纯 Markdown 路径不应产 %s", f.Name)
		}
	}
	if got := string(body); strings.Contains(got, "headerReference") {
		t.Fatal("纯 Markdown 路径不应引用页眉")
	}
}

func TestDocxSeverityPropsTiers(t *testing.T) {
	// 着色分档：critical/high 红底白字、medium 黄底、low 灰底、其余无。
	if got := docxSeverityProps("critical"); !strings.Contains(got, `w:fill="C00000"`) || !strings.Contains(got, `w:val="FFFFFF"`) {
		t.Fatalf("critical 应红底白字: %s", got)
	}
	if got := docxSeverityProps("high"); !strings.Contains(got, `w:fill="C00000"`) {
		t.Fatalf("high 应红底: %s", got)
	}
	if got := docxSeverityProps("medium"); !strings.Contains(got, `w:fill="FFE699"`) {
		t.Fatalf("medium 应黄底: %s", got)
	}
	if got := docxSeverityProps("low"); !strings.Contains(got, `w:fill="D9D9D9"`) {
		t.Fatalf("low 应灰底: %s", got)
	}
	if got := docxSeverityProps("info"); got != "" {
		t.Fatalf("info 应无着色: %s", got)
	}
}

func TestFindingReportDocxEnriched(t *testing.T) {
	// 富化内容：封面/着色/unverified 可见标注/复测记录/流量引用/路线图/附录。
	s, pg := taskHallTestServer(t)
	row, err := pg.CreateTask("docx pro 夹具", "fixture 目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(row.ID) })
	var fid int64
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker, status, report, evidence_status)
VALUES ($1,'sqli','订单查询注入','critical','可直接拖库','GET /api/order?id=1'' OR 1=1--','work#1','pending',
'# 订单查询注入

## 修复建议

- 参数化查询', 'unverified') RETURNING id`,
		row.ID).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, fid) })
	if _, err := pg.Exec(`
INSERT INTO finding_retests(finding_id, verdict, summary, evidence, snapshot)
VALUES ($1,'reproduced','复测复现','同 payload 重放命中','{}')`, fid); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/exploration/findings/1/report.docx", nil)
	req.SetPathValue("id", strconv.FormatInt(fid, 10))
	s.findingReportDocx(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	parts := openDocx(t, rec.Body.Bytes())
	doc := parts["word/document.xml"]
	for _, want := range []string{
		">目录<",                              // 目录标题
		` TOC \o &quot;1-3&quot; \h \z \u `, // 目录域
		`w:fill="C00000"`,                   // critical 标题红底
		">严重<",                              // 中文严重度
		"⚠ 证据状态：未验证",                        // unverified 可见标注（fail-visible）
		">复测记录<",                            // 复测记录节
		">复测复现<",                            // 复测摘要进表
		">复现<",                              // verdict 中文
		">流量证据引用<",                          // 流量节
		"（未绑定流量证据）",                         // 无绑定时明说
		">修复路线图<",                           // 路线图节
		">P0<",                              // critical → P0
		"24 小时内启动修复",
		">附录<",    // 附录节
		">参数化查询<", // reporter 正文进详细报告
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("富化内容缺失 %q", want)
		}
	}
	if _, ok := parts["word/header1.xml"]; !ok {
		t.Fatal("应有页眉分区")
	}
}
