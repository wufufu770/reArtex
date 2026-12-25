package server

// 纯标准库 docx 生成器（0.15.29 Markdown 子集；0.15.179 F-03 pro 组装器：
// 封面/目录域/页眉脚/表格/分页/严重度着色）：finding Markdown 报告 → Word 文档。
//
// 为什么手写 OOXML 而不引依赖：docx = ZIP + XML（OOXML），标题/列表/代码块/
// 行内样式用最小包即可正确表达——引一个第三方库换全功能不值得（go.mod 零新增）。
// 支持的 Markdown 子集刻意保守：标题/列表/代码块/加粗/行内代码/普通段落
// ——reporter agent 的报告模板（概述/影响/范围/复现/证据/PoC/根因/修复建议）
// 正好全部落在子集内。
//
// Word 兼容性纪律：[Content_Types].xml 必须声明 styles part；document.xml 的
// 样式引用只挂 styles.xml 里定义过的（未定义样式 Word回落正文，不报错）。
// 全部文本经 XML 转义（报告证据里随手就是 < > &）。

import (
	"archive/zip"
	"bytes"
	"regexp"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/renderstore"
	"github.com/Autumn-27/artex/report"
)

// ── Markdown → 块序列 ────────────────────────────────────────────────────────

type docxBlock struct {
	kind  string // "h1" | "h2" | "h3" | "code" | "li" | "p"
	text  string
	listN int // 有序列表序号（0=无序）
}

var (
	docxHeadingRe  = regexp.MustCompile(`^(#{1,3})\s+(.*)$`)
	docxListItemRe = regexp.MustCompile(`^\s*(?:[-*]|\d+[.)])\s+(.*)$`)
	docxOrderedRe  = regexp.MustCompile(`^\s*(\d+)[.)]\s+`)
)

// markdownToBlocks 把 Markdown 文本切成块序列。子集外语法原样落段落
// （宁朴素勿丢内容——报告是给人看的，丢行比丢样式严重）。
func markdownToBlocks(md string) []docxBlock {
	var blocks []docxBlock
	inCode := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			blocks = append(blocks, docxBlock{kind: "code", text: line})
			continue
		}
		if m := docxHeadingRe.FindStringSubmatch(line); m != nil {
			kind := "h" + strconv.Itoa(len(m[1]))
			blocks = append(blocks, docxBlock{kind: kind, text: strings.TrimSpace(m[2])})
			continue
		}
		if m := docxListItemRe.FindStringSubmatch(line); m != nil {
			n := 0
			if om := docxOrderedRe.FindStringSubmatch(line); om != nil {
				n, _ = strconv.Atoi(om[1])
			}
			blocks = append(blocks, docxBlock{kind: "li", text: m[1], listN: n})
			continue
		}
		blocks = append(blocks, docxBlock{kind: "p", text: line})
	}
	return blocks
}

// ── 行内样式 runs ───────────────────────────────────────────────────────────

var (
	docxBoldRe = regexp.MustCompile(`\*\*(.+?)\*\*`)
	docxCodeRe = regexp.MustCompile("`([^`]+)`")
)

// docxInlineRuns 把行内 Markdown（**加粗** / `行内代码`）切成 (文本, bold, code)
// 三元组。嵌套不支持（报告正文没有这个需求）：以更早命中的样式为准切分。
func docxInlineRuns(text string) [][3]string {
	var runs [][3]string
	rest := text
	for rest != "" {
		bLoc := docxBoldRe.FindStringSubmatchIndex(rest)
		cLoc := docxCodeRe.FindStringSubmatchIndex(rest)
		switch {
		case bLoc == nil && cLoc == nil:
			runs = append(runs, [3]string{rest, "", ""})
			return runs
		case cLoc == nil || (bLoc != nil && bLoc[0] < cLoc[0]):
			if bLoc[0] > 0 {
				runs = append(runs, [3]string{rest[:bLoc[0]], "", ""})
			}
			runs = append(runs, [3]string{rest[bLoc[2]:bLoc[3]], "1", ""})
			rest = rest[bLoc[1]:]
		default:
			if cLoc[0] > 0 {
				runs = append(runs, [3]string{rest[:cLoc[0]], "", ""})
			}
			runs = append(runs, [3]string{rest[cLoc[2]:cLoc[3]], "", "1"})
			rest = rest[cLoc[1]:]
		}
	}
	return runs
}

// ── OOXML 渲染 ──────────────────────────────────────────────────────────────

// docxEscape 是 document.xml 的文本转义（xml.EscapeText 会把合法 XML 字符外的
// 字节打成字符引用——报告里的控制字符会变成形如 \x01 的引用，Word 不认；
// 这里只转义五个 XML 实体 + 丢非法 XML 字符，语义对 Word 更友好）。
func docxEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			if r == 0x9 || r == 0xA || r == 0xD || (r >= 0x20 && r != 0xFFFE && r != 0xFFFF) {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// docxRenderRuns 把 runs 渲染成 w:r 序列。bold/code 各自成 rPr。
func docxRenderRuns(runs [][3]string) string {
	var b strings.Builder
	for _, run := range runs {
		text, bold, code := run[0], run[1], run[2]
		var props strings.Builder
		if bold == "1" {
			props.WriteString(`<w:b/><w:bCs/>`)
		}
		if code == "1" {
			props.WriteString(`<w:rStyle w:val="InlineCode"/>`)
		}
		pr := ""
		if props.Len() > 0 {
			pr = `<w:rPr>` + props.String() + `</w:rPr>`
		}
		b.WriteString(`<w:r>`)
		if pr != "" {
			b.WriteString(pr)
		}
		b.WriteString(`<w:t xml:space="preserve">`)
		b.WriteString(docxEscape(text))
		b.WriteString(`</w:t></w:r>`)
	}
	return b.String()
}

// docxParagraph 渲染一个段落（按块型选样式与缩进）。
func docxParagraph(bl docxBlock) string {
	runs := docxInlineRuns(bl.text)
	switch bl.kind {
	case "code":
		var b strings.Builder
		b.WriteString(`<w:p><w:pPr><w:pStyle w:val="CodeBlock"/><w:spacing w:before="0" w:after="0"/></w:pPr>`)
		b.WriteString(`<w:r><w:rPr><w:rStyle w:val="CodeBlock"/></w:rPr><w:t xml:space="preserve">`)
		b.WriteString(docxEscape(bl.text))
		b.WriteString(`</w:t></w:r></w:p>`)
		return b.String()
	case "h1", "h2", "h3":
		style := "Heading" + bl.kind[1:]
		return `<w:p><w:pPr><w:pStyle w:val="` + style + `"/></w:pPr>` +
			docxRenderRuns(runs) + `</w:p>`
	case "li":
		indent := `<w:ind w:left="420" w:hanging="210"/>`
		marker := "• "
		if bl.listN > 0 {
			marker = strconv.Itoa(bl.listN) + ". "
		}
		return `<w:p><w:pPr><w:pStyle w:val="ListParagraph"/>` + indent + `</w:pPr>` +
			docxRenderRuns([][3]string{{marker, "", ""}}) + docxRenderRuns(runs) + `</w:p>`
	}
	return `<w:p>` + docxRenderRuns(runs) + `</w:p>`
}

const docxStylesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
<w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:basedOn w:val="Normal"/><w:pPr><w:keepNext/><w:spacing w:before="240" w:after="120"/><w:outlineLvl w:val="0"/></w:pPr><w:rPr><w:b/><w:sz w:val="32"/></w:rPr></w:style>
<w:style w:type="paragraph" w:styleId="Heading2"><w:name w:val="heading 2"/><w:basedOn w:val="Normal"/><w:pPr><w:keepNext/><w:spacing w:before="200" w:after="100"/><w:outlineLvl w:val="1"/></w:pPr><w:rPr><w:b/><w:sz w:val="28"/></w:rPr></w:style>
<w:style w:type="paragraph" w:styleId="Heading3"><w:name w:val="heading 3"/><w:basedOn w:val="Normal"/><w:pPr><w:keepNext/><w:spacing w:before="160" w:after="80"/><w:outlineLvl w:val="2"/></w:pPr><w:rPr><w:b/><w:sz w:val="24"/></w:rPr></w:style>
<w:style w:type="paragraph" w:styleId="ListParagraph"><w:name w:val="List Paragraph"/><w:basedOn w:val="Normal"/><w:pPr><w:spacing w:after="60"/></w:pPr></w:style>
<w:style w:type="paragraph" w:styleId="CodeBlock"><w:name w:val="Code Block"/><w:basedOn w:val="Normal"/><w:pPr><w:shd w:val="clear" w:fill="F2F2F2"/><w:spacing w:after="0"/></w:pPr><w:rPr><w:rFonts w:ascii="Consolas" w:hAnsi="Consolas"/><w:sz w:val="18"/></w:rPr></w:style>
<w:style w:type="character" w:styleId="InlineCode"><w:name w:val="Inline Code"/><w:rPr><w:rFonts w:ascii="Consolas" w:hAnsi="Consolas"/><w:shd w:val="clear" w:fill="F2F2F2"/></w:rPr></w:style>
</w:styles>`

const docxContentTypesXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
<Default Extension="xml" ContentType="application/xml"/>
<Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
<Override PartName="/word/styles.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.styles+xml"/>
</Types>`

const docxRelsXML = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/>
</Relationships>`

// docxDocRels 是 document.xml 的关系文件（styles part 的发现机制）。
const docxDocRels = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
<Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/styles" Target="styles.xml"/>
</Relationships>`

// renderDocx 把 Markdown 渲染成完整 docx 字节流（0.15.179 起走 docxBuilder
// 单源装配——分区/rels/content-types 只有一个出口，Markdown 入口是它的薄壳）。
func renderDocx(markdown string) ([]byte, error) {
	return newDocxBuilder().md(markdown).build()
}

// ── F-03 pro 组装器（0.15.179）───────────────────────────────────────────────
//
// 卡面要 pro 版式（封面/目录域/页眉脚/表格/分页/严重度着色），但不另起
// report/docx.go 平行实现——0.15.29 的 server/docx.go 已是单源写入器，扩展它。
// word/media/ 图片分区随 F-08 落地（docxBuilder.image，按需产出；无图不产空
// media 目录）。

// docxBuilder 是结构化 DOCX 组装器：封面/TOC 域/页眉脚/表格/分页/严重度着色/
// 图片嵌帧（F-08），最后 build() 出完整 docx 字节流。页眉脚分区按需产出（不用
// 不产）；media 图片分区同样按需产出（无图不产 word/media/）。
type docxBuilder struct {
	body   strings.Builder
	header string // 页眉文本；空 = 不产 header1.xml
	footer bool   // true = footer1.xml 带页码域（PAGE + NUMPAGES）
	locale string // RC-3 三语确定性骨架；缺省 zh-CN（旧调用方零改动）
	media  []docxMediaPart
}

// docxMediaPart 是一张待嵌入图片：分区名 word/media/imageN.png + PNG 字节。
type docxMediaPart struct {
	name string
	data []byte
}

func newDocxBuilder() *docxBuilder { return &docxBuilder{locale: report.LocaleZHCN} }

// withLocale 设置确定性骨架语言（zh-CN / zh-TW / en-US，未知回退简体）。
func (d *docxBuilder) withLocale(locale string) *docxBuilder {
	d.locale = report.NormalizeDocxLocale(locale)
	return d
}

// metaSep 返回封面元信息键值分隔符（英文 ": "，中文 "："）。
func (d *docxBuilder) metaSep() string {
	if d.locale == report.LocaleENUS {
		return ": "
	}
	return "："
}

// md 追加 Markdown 块序列（复用 markdownToBlocks 子集，宁朴素勿丢内容）。
func (d *docxBuilder) md(markdown string) *docxBuilder {
	for _, bl := range markdownToBlocks(markdown) {
		d.body.WriteString(docxParagraph(bl))
	}
	return d
}

// docxSeverityCN 严重度中文标签（封面统计/正文着色/路线图共用；兼容旧调用方）。
func docxSeverityCN(sev string) string {
	return docxSeverity(sev, report.LocaleZHCN)
}

// docxSeverity 按语言返回严重度标签（三语辞典单源；未知严重度原样返回）。
func docxSeverity(sev, locale string) string {
	return report.DocxSeverity(locale, sev)
}

// docxSeverityProps 返回严重度着色的 rPr 内容：critical/high 红底白字加粗、
// medium 黄底、low 灰底（卡面验收抽查点）；其余/空 = 无着色。
func docxSeverityProps(sev string) string {
	switch sev {
	case "critical", "high":
		return `<w:b/><w:bCs/><w:color w:val="FFFFFF"/><w:shd w:val="clear" w:fill="C00000"/>`
	case "medium":
		return `<w:b/><w:color w:val="000000"/><w:shd w:val="clear" w:fill="FFE699"/>`
	case "low":
		return `<w:shd w:val="clear" w:fill="D9D9D9"/>`
	}
	return ""
}

// heading 写真 Heading 样式标题（Word 导航窗格可见）；sev 非空时整行挂严重度
// 着色（红底色块等）。
func (d *docxBuilder) heading(level int, text, sev string) *docxBuilder {
	if level < 1 || level > 3 {
		level = 3
	}
	var b strings.Builder
	b.WriteString(`<w:p><w:pPr><w:pStyle w:val="Heading` + strconv.Itoa(level) + `"/></w:pPr>`)
	if props := docxSeverityProps(sev); props != "" {
		b.WriteString(`<w:r><w:rPr>` + props + `</w:rPr><w:t xml:space="preserve">` +
			docxEscape(text) + `</w:t></w:r>`)
	} else {
		b.WriteString(docxRenderRuns(docxInlineRuns(text)))
	}
	b.WriteString(`</w:p>`)
	d.body.WriteString(b.String())
	return d
}

// para 写正文段落；code 写等宽代码块（复用既有段落渲染，样式单源）。
func (d *docxBuilder) para(text string) *docxBuilder {
	d.body.WriteString(docxParagraph(docxBlock{kind: "p", text: text}))
	return d
}

func (d *docxBuilder) code(text string) *docxBuilder {
	d.body.WriteString(docxParagraph(docxBlock{kind: "code", text: text}))
	return d
}

// docxMaxImageWidthPx 页面可用宽（A4 减页边距）≈ 602px @96dpi；超宽等比缩。
const docxMaxImageWidthPx = 600

// image 嵌一张 PNG：等比缩到页宽内（EMU = px×9525 @96dpi），居中 + 灰色小字图
// 题。命名空间（wp/a/pic/r）全部就地声明在 drawing 元素上——不依赖根节点，Word
// /WPS/LibreOffice 兼容。解析不出尺寸的图直接报错（call-site fail-fast，不出
// 损坏 docx）。
func (d *docxBuilder) image(png []byte, caption string) *docxBuilder {
	w, h, err := renderstore.PNGDimensions(png)
	if err != nil {
		panic("docxBuilder.image: " + err.Error())
	}
	const emuPerPx = 9525
	cx, cy := int64(w)*emuPerPx, int64(h)*emuPerPx
	if int64(w) > docxMaxImageWidthPx {
		cx = int64(docxMaxImageWidthPx) * emuPerPx
		cy = int64(float64(h)*float64(docxMaxImageWidthPx)/float64(w)) * emuPerPx
	}
	n := len(d.media) + 1
	name := "image" + strconv.Itoa(n) + ".png"
	rid := "rIdArtexImg" + strconv.Itoa(n)
	d.media = append(d.media, docxMediaPart{name: "word/media/" + name, data: png})
	docPrID := n // docPr id 在文档内需唯一；media 序号即够用
	var sb strings.Builder
	sb.WriteString(`<w:p><w:pPr><w:jc w:val="center"/><w:spacing w:before="120"/></w:pPr><w:r><w:drawing>`)
	sb.WriteString(`<wp:inline distT="0" distB="0" distL="0" distR="0" ` +
		`xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing">`)
	sb.WriteString(`<wp:extent cx="` + strconv.FormatInt(cx, 10) + `" cy="` + strconv.FormatInt(cy, 10) + `"/>`)
	sb.WriteString(`<wp:effectExtent l="0" t="0" r="0" b="0"/>`)
	sb.WriteString(`<wp:docPr id="` + strconv.Itoa(docPrID) + `" name="artex-` + name + `"/>`)
	sb.WriteString(`<wp:cNvGraphicFramePr><a:graphicFrameLocks xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" noChangeAspect="1"/></wp:cNvGraphicFramePr>`)
	sb.WriteString(`<a:graphic xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">`)
	sb.WriteString(`<a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/picture">`)
	sb.WriteString(`<pic:pic xmlns:pic="http://schemas.openxmlformats.org/drawingml/2006/picture">`)
	sb.WriteString(`<pic:nvPicPr><pic:cNvPr id="` + strconv.Itoa(docPrID) + `" name="` + name + `"/><pic:cNvPicPr/></pic:nvPicPr>`)
	sb.WriteString(`<pic:blipFill><a:blip r:embed="` + rid + `"/><a:stretch><a:fillRect/></a:stretch></pic:blipFill>`)
	sb.WriteString(`<pic:spPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="` + strconv.FormatInt(cx, 10) +
		`" cy="` + strconv.FormatInt(cy, 10) + `"/></a:xfrm>`)
	sb.WriteString(`<a:prstGeom prst="rect"><a:avLst/></a:prstGeom></pic:spPr>`)
	sb.WriteString(`</pic:pic></a:graphicData></a:graphic></wp:inline></w:drawing></w:r></w:p>`)
	if caption = strings.TrimSpace(caption); caption != "" {
		sb.WriteString(`<w:p><w:pPr><w:jc w:val="center"/><w:spacing w:after="120"/></w:pPr>` +
			`<w:r><w:rPr><w:color w:val="808080"/><w:sz w:val="18"/></w:rPr>` +
			`<w:t xml:space="preserve">` + docxEscape(caption) + `</w:t></w:r></w:p>`)
	}
	d.body.WriteString(sb.String())
	return d
}

// pageBreak 强制分页。
func (d *docxBuilder) pageBreak() *docxBuilder {
	d.body.WriteString(`<w:p><w:r><w:br w:type="page"/></w:r></w:p>`)
	return d
}

// cover 写封面：大标题居中 + 元信息行 + 严重度统计表 + 分页。
func (d *docxBuilder) cover(title string, meta [][2]string, counts map[string]int) *docxBuilder {
	d.body.WriteString(`<w:p><w:pPr><w:spacing w:before="2400" w:after="360"/><w:jc w:val="center"/></w:pPr>` +
		`<w:r><w:rPr><w:b/><w:bCs/><w:sz w:val="56"/></w:rPr><w:t xml:space="preserve">` +
		docxEscape(title) + `</w:t></w:r></w:p>`)
	for _, kv := range meta {
		d.body.WriteString(`<w:p><w:pPr><w:jc w:val="center"/><w:spacing w:after="60"/></w:pPr>` +
			`<w:r><w:rPr><w:color w:val="595959"/></w:rPr><w:t xml:space="preserve">` +
			docxEscape(kv[0]+d.metaSep()+kv[1]) + `</w:t></w:r></w:p>`)
	}
	if len(counts) > 0 {
		rows := make([][]string, 0, len(counts))
		for _, sev := range []string{"critical", "high", "medium", "low", "info"} {
			if n, ok := counts[sev]; ok && n > 0 {
				rows = append(rows, []string{docxSeverity(sev, d.locale), strconv.Itoa(n)})
			}
		}
		if len(rows) > 0 {
			d.body.WriteString(`<w:p><w:pPr><w:spacing w:before="240"/></w:pPr></w:p>`)
			d.table([]string{report.DocxLabel(d.locale, "table.severity"), report.DocxLabel(d.locale, "table.count")}, rows)
		}
	}
	d.pageBreak()
	return d
}

// toc 写目录域（complex field）：Word/WPS 打开后按 F9/更新域生成页码；
// 域内占位文本保证未更新域时不空白。目录标题不用 Heading1（否则目录会收录自己）。
func (d *docxBuilder) toc() *docxBuilder {
	d.body.WriteString(`<w:p><w:pPr><w:spacing w:before="240" w:after="120"/></w:pPr>` +
		`<w:r><w:rPr><w:b/><w:sz w:val="32"/></w:rPr><w:t xml:space="preserve">` +
		docxEscape(report.DocxLabel(d.locale, "chapter.toc")) + `</w:t></w:r></w:p>`)
	d.body.WriteString(`<w:p><w:r><w:fldChar w:fldCharType="begin"/></w:r>` +
		`<w:r><w:instrText xml:space="preserve"> TOC \o &quot;1-3&quot; \h \z \u </w:instrText></w:r>` +
		`<w:r><w:fldChar w:fldCharType="separate"/></w:r>` +
		`<w:r><w:rPr><w:color w:val="808080"/></w:rPr><w:t xml:space="preserve">` +
		docxEscape(report.DocxLabel(d.locale, "toc.hint")) + `</w:t></w:r>` +
		`<w:r><w:fldChar w:fldCharType="end"/></w:r></w:p>`)
	d.pageBreak()
	return d
}

// table 写表格：表头加粗+底纹+跨页重复，单元格内容走行内样式切分；边框内联
// （不依赖 styles.xml 表样式，Word/WPS 表现一致）。表后补空段——OOXML 两个
// 表格相邻会被 Word 合并成一个。
func (d *docxBuilder) table(headers []string, rows [][]string) *docxBuilder {
	const borders = `<w:tblBorders>` +
		`<w:top w:val="single" w:sz="4" w:space="0" w:color="999999"/>` +
		`<w:left w:val="single" w:sz="4" w:space="0" w:color="999999"/>` +
		`<w:bottom w:val="single" w:sz="4" w:space="0" w:color="999999"/>` +
		`<w:right w:val="single" w:sz="4" w:space="0" w:color="999999"/>` +
		`<w:insideH w:val="single" w:sz="4" w:space="0" w:color="999999"/>` +
		`<w:insideV w:val="single" w:sz="4" w:space="0" w:color="999999"/></w:tblBorders>`
	cell := func(text string, head bool) string {
		var b strings.Builder
		b.WriteString(`<w:tc><w:tcPr>`)
		if head {
			b.WriteString(`<w:shd w:val="clear" w:fill="EDEDED"/>`)
		}
		b.WriteString(`</w:tcPr>`)
		for _, line := range strings.Split(text, "\n") {
			b.WriteString(`<w:p>`)
			if head {
				b.WriteString(`<w:r><w:rPr><w:b/><w:bCs/></w:rPr><w:t xml:space="preserve">`)
				b.WriteString(docxEscape(line))
				b.WriteString(`</w:t></w:r>`)
			} else {
				b.WriteString(docxRenderRuns(docxInlineRuns(line)))
			}
			b.WriteString(`</w:p>`)
		}
		b.WriteString(`</w:tc>`)
		return b.String()
	}
	d.body.WriteString(`<w:tbl><w:tblPr><w:tblW w:w="0" w:type="auto"/>` + borders + `</w:tblPr>`)
	if len(headers) > 0 {
		d.body.WriteString(`<w:tr><w:trPr><w:tblHeader/></w:trPr>`)
		for _, h := range headers {
			d.body.WriteString(cell(h, true))
		}
		d.body.WriteString(`</w:tr>`)
	}
	for _, row := range rows {
		d.body.WriteString(`<w:tr>`)
		for _, c := range row {
			d.body.WriteString(cell(c, false))
		}
		d.body.WriteString(`</w:tr>`)
	}
	d.body.WriteString(`</w:tbl><w:p><w:pPr><w:spacing w:after="0"/></w:pPr></w:p>`)
	return d
}

// headerFooter 启用页眉（文本，右对齐灰字）与页脚页码域（PAGE + NUMPAGES）。
func (d *docxBuilder) headerFooter(headerText string) *docxBuilder {
	d.header = headerText
	d.footer = true
	return d
}

func docxHeaderXML(text string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:pPr><w:jc w:val="right"/></w:pPr><w:r><w:rPr><w:color w:val="808080"/><w:sz w:val="18"/></w:rPr><w:t xml:space="preserve">` + docxEscape(text) + `</w:t></w:r></w:p></w:hdr>`
}

// docxFooterXML 按语言输出「第 PAGE 页 / 共 NUMPAGES 页」或「Page PAGE of NUMPAGES」。
// 两个域都是 OOXML complex field（begin / instrText / end），Word/WPS 打开即更新。
func docxFooterXML(locale string) string {
	before, between, after := report.DocxFooterParts(locale)
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<w:ftr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:pPr><w:jc w:val="center"/></w:pPr>` +
		`<w:r><w:rPr><w:color w:val="808080"/><w:sz w:val="18"/></w:rPr><w:t xml:space="preserve">` + docxEscape(before) + `</w:t></w:r>` +
		`<w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText xml:space="preserve"> PAGE </w:instrText></w:r><w:r><w:fldChar w:fldCharType="end"/></w:r>` +
		`<w:r><w:rPr><w:color w:val="808080"/><w:sz w:val="18"/></w:rPr><w:t xml:space="preserve">` + docxEscape(between) + `</w:t></w:r>` +
		`<w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText xml:space="preserve"> NUMPAGES </w:instrText></w:r><w:r><w:fldChar w:fldCharType="end"/></w:r>` +
		`<w:r><w:rPr><w:color w:val="808080"/><w:sz w:val="18"/></w:rPr><w:t xml:space="preserve">` + docxEscape(after) + `</w:t></w:r></w:p></w:ftr>`
}

// buildSectPr 组装节属性：页眉脚引用（按需）+ A4 页面。headerReference 的
// r:id 需要 r 命名空间，document 根上固定声明。
func (d *docxBuilder) buildSectPr() string {
	refs := ""
	if d.header != "" {
		refs += `<w:headerReference w:type="default" r:id="rIdArtexH"/>`
	}
	if d.footer {
		refs += `<w:footerReference w:type="default" r:id="rIdArtexF"/>`
	}
	return `<w:sectPr>` + refs +
		`<w:pgSz w:w="11906" w:h="16838"/><w:pgMar w:top="1440" w:right="1440" w:bottom="1440" w:left="1440"/></w:sectPr>`
}

// build 组装完整 docx 字节流。header1.xml/footer1.xml 与 [Content_Types].xml、
// document.xml.rels 三处引用按需对齐（缺一处 Word 报损坏——0.15.29 纪律）。
func (d *docxBuilder) build() ([]byte, error) {
	doc := `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body>` +
		d.body.String() + d.buildSectPr() + `</w:body></w:document>`

	contentTypes := docxContentTypesXML
	docRels := docxDocRels
	type part struct {
		name    string
		content string
		data    []byte // 非空 = 二进制分区（media 图片），忽略 content
	}
	parts := []part{{name: "word/document.xml", content: doc}, {name: "word/styles.xml", content: docxStylesXML}}
	if d.header != "" {
		contentTypes = strings.Replace(contentTypes, "</Types>",
			`<Override PartName="/word/header1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.header+xml"/></Types>`, 1)
		docRels = strings.Replace(docRels, "</Relationships>",
			`<Relationship Id="rIdArtexH" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/header" Target="header1.xml"/></Relationships>`, 1)
		parts = append(parts, part{name: "word/header1.xml", content: docxHeaderXML(d.header)})
	}
	if d.footer {
		contentTypes = strings.Replace(contentTypes, "</Types>",
			`<Override PartName="/word/footer1.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.footer+xml"/></Types>`, 1)
		docRels = strings.Replace(docRels, "</Relationships>",
			`<Relationship Id="rIdArtexF" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/footer" Target="footer1.xml"/></Relationships>`, 1)
		parts = append(parts, part{name: "word/footer1.xml", content: docxFooterXML(d.locale)})
	}
	// media 图片分区（按需，无图不产）：png 扩展名 Default 声明一次 + 每图一条
	// 关系 + 二进制分区。
	if len(d.media) > 0 {
		contentTypes = strings.Replace(contentTypes, "</Types>",
			`<Default Extension="png" ContentType="image/png"/></Types>`, 1)
		for i, m := range d.media {
			base := m.name[strings.LastIndex(m.name, "/")+1:]
			docRels = strings.Replace(docRels, "</Relationships>",
				`<Relationship Id="rIdArtexImg`+strconv.Itoa(i+1)+`" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="media/`+base+`"/></Relationships>`, 1)
			parts = append(parts, part{name: m.name, data: m.data})
		}
	}
	files := []part{
		{name: "[Content_Types].xml", content: contentTypes},
		{name: "_rels/.rels", content: docxRelsXML},
		{name: "word/_rels/document.xml.rels", content: docRels},
	}
	files = append(files, parts...)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		// 固定合法 DOS 时间（1980-01-01）：time.Time{} 会让 archive/zip 写 1980-00-00，
		// 严格解压器/Python datetime(*info.date_time) 会拒收，同时保证 DOCX 字节可复现。
		w, err := zw.CreateHeader(&zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: exportZipModified})
		if err != nil {
			return nil, err
		}
		payload := f.data
		if payload == nil {
			payload = []byte(f.content)
		}
		if _, err := w.Write(payload); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
