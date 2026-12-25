package report

// RC-3：Go 侧 DOCX 确定性骨架的三语辞典（zh-CN / zh-TW / en-US）。
//
// 边界（务必遵守）：只覆盖章节标题、表格表头、严重度、CVSS 标签、封面元信息、
// 页眉页脚与确定性提示语；findings.report 等中文正文属于事实原文，绝不机翻。
// 缺失键或未知语言一律回退简体中文（fail-visible 而非空串）。
//
// 借鉴 AntiFox 的三语辞典思想，但完全不依赖 python-docx / 子进程：本包纯常量映射。

import "strings"

const (
	LocaleZHCN = "zh-CN"
	LocaleZHTW = "zh-TW"
	LocaleENUS = "en-US"
)

// SupportedDocxLocales 返回受支持的语言标识（顺序固定，供 UI 与校验复用）。
func SupportedDocxLocales() []string {
	return []string{LocaleZHCN, LocaleZHTW, LocaleENUS}
}

// NormalizeDocxLocale 把常见别名归一到三语标识；未知/空值回退简体。
func NormalizeDocxLocale(locale string) string {
	switch strings.ToLower(strings.TrimSpace(locale)) {
	case "zh-tw", "zh_tw", "zh-hant", "zh_hant", "hant", "tw":
		return LocaleZHTW
	case "en", "en-us", "en_us", "en-gb", "english":
		return LocaleENUS
	default:
		return LocaleZHCN
	}
}

// docxDict 是单一语言的确定性标签字典；三份字典键集必须完全一致（见 docxi18n_test.go）。
type docxDict map[string]string

var docxDictionaries = map[string]docxDict{
	LocaleZHCN: zhCNDict,
	LocaleZHTW: zhTWDict,
	LocaleENUS: enUSDict,
}

// DocxLabel 取指定语言的确定性标签；未知语言/未知键回退简体，简体中也没有则回退键名。
func DocxLabel(locale, key string) string {
	loc := NormalizeDocxLocale(locale)
	if d, ok := docxDictionaries[loc]; ok {
		if v, ok := d[key]; ok && v != "" {
			return v
		}
	}
	if v := zhCNDict[key]; v != "" {
		return v
	}
	return key
}

// DocxSeverity 返回严重度的本地化标签；未知严重度原样返回（不伪造等级）。
func DocxSeverity(locale, sev string) string {
	if _, ok := zhCNDict["severity."+sev]; ok {
		return DocxLabel(locale, "severity."+sev)
	}
	return sev
}

// DocxFooterParts 返回页脚「前缀 + PAGE 域 + 域间文本 + NUMPAGES 域 + 后缀」。
// Word/WPS 中按 F9 或打印时自动求值，保证确定性字节输出（无运行时页码计算）。
func DocxFooterParts(locale string) (beforePage, betweenPages, afterPages string) {
	loc := NormalizeDocxLocale(locale)
	after := ""
	if d, ok := docxDictionaries[loc]; ok {
		after = d["footer.after_pages"]
	}
	return DocxLabel(locale, "footer.before_page"),
		DocxLabel(locale, "footer.between_pages"),
		after
}

// ── 简体中文（默认回退）──────────────────────────────────────────────────────

var zhCNDict = docxDict{
	// 章节 / 封面 / 目录
	"chapter.toc":               "目录",
	"chapter.overview":          "一、执行概览",
	"chapter.findings":          "二、发现清单",
	"chapter.biz_diffs":         "三、业务差异",
	"chapter.coverage_gaps":     "四、覆盖缺口（未闭合）",
	"chapter.audit":             "五、治理与审计摘要（尾部 10 条）",
	"chapter.unmet_goals":       "未达成目标",
	"chapter.editorial_note":    "交付说明",
	"chapter.repro":             "复现步骤（结构化字段）",
	"cover.report_title":        "渗透测试报告",
	"toc.hint":                  "（在 Word/WPS 中打开后按 F9 更新域生成目录页码）",
	"note.translation_boundary": "本报告仅对确定性章节、表头、标签与骨架做语言本地化；漏洞摘要与 findings.report 原文保留源语言，不做机器翻译，结论以人工复核为准。",
	"note.repro_boundary":       "复现步骤以 findings.reproduction 结构化字段为准；模型只补描述/影响/修复，不重建复现。",
	"note.no_findings":          "（无登记发现）",
	"note.no_diffs":             "（无登记差异）",
	"note.no_unmet":             "（无未达成目标）",
	"note.no_criteria":          "（无判定标准）",
	"note.unmet_read_failed":    "（未达成目标读取失败，不能据此把任务写成已全部完成。）",

	// 表格表头
	"table.severity":    "严重度",
	"table.count":       "数量",
	"table.number":      "#",
	"table.category":    "类别",
	"table.status":      "状态",
	"table.summary":     "摘要",
	"table.type":        "类型",
	"table.wstg":        "WSTG",
	"table.description": "说明",
	"table.asset":       "资产",
	"table.state":       "状态",
	"table.reason":      "原因",
	"table.action":      "动作",
	"table.time":        "时间",
	"table.item":        "项目",
	"table.value":       "内容",

	// 严重度
	"severity.critical": "严重",
	"severity.high":     "高危",
	"severity.medium":   "中危",
	"severity.low":      "低危",
	"severity.info":     "信息",

	// CVSS 标签
	"cvss.label":         "CVSS",
	"cvss.version":       "CVSS 版本",
	"cvss.score":         "CVSS 评分",
	"cvss.vector":        "CVSS 向量",
	"cvss.base":          "基础评分",
	"cvss.temporal":      "时间评分",
	"cvss.environmental": "环境评分",
	"cvss.severity":      "CVSS 严重度",

	// 元信息 / 页眉页脚
	"meta.generated_at":     "生成时间",
	"meta.task_status":      "任务状态",
	"meta.goal":             "目标",
	"meta.scope":            "范围说明",
	"meta.edge_runs":        "偏锋运行",
	"meta.completed_at":     "完成于",
	"meta.issuer":           "出具方",
	"meta.company":          "公司",
	"meta.client":           "客户",
	"meta.personnel":        "出具人员",
	"meta.task":             "任务",
	"meta.generated_by":     "生成方式",
	"meta.deterministic":    "确定性拼装（终审人工）",
	"meta.confidential":     "保密 · 仅限授权接收方",
	"meta.separator":        "：",
	"format.personnel_role": "（%s）",
	"header.report":         "渗透测试报告",
	"footer.before_page":    "第 ",
	"footer.between_pages":  " 页 / 共 ",
	"footer.after_pages":    " 页",
}

// ── 繁體中文 ─────────────────────────────────────────────────────────────────

var zhTWDict = docxDict{
	"chapter.toc":               "目錄",
	"chapter.overview":          "一、執行概覽",
	"chapter.findings":          "二、發現清單",
	"chapter.biz_diffs":         "三、業務差異",
	"chapter.coverage_gaps":     "四、覆蓋缺口（未閉合）",
	"chapter.audit":             "五、治理與稽核摘要（尾部 10 條）",
	"chapter.unmet_goals":       "未達成目標",
	"chapter.editorial_note":    "交付說明",
	"chapter.repro":             "重現步驟（結構化欄位）",
	"cover.report_title":        "滲透測試報告",
	"toc.hint":                  "（在 Word/WPS 中開啟後按 F9 更新欄位產生目錄頁碼）",
	"note.translation_boundary": "本報告僅對決定性章節、表頭、標籤與骨架做語言本地化；漏洞摘要與 findings.report 原文保留來源語言，不做機器翻譯，結論以人工複核為準。",
	"note.repro_boundary":       "重現步驟以 findings.reproduction 結構化欄位為準；模型只補描述/影響/修復，不重建重現。",
	"note.no_findings":          "（無登記發現）",
	"note.no_diffs":             "（無登記差異）",
	"note.no_unmet":             "（無未達成目標）",
	"note.no_criteria":          "（無判定標準）",
	"note.unmet_read_failed":    "（未達成目標讀取失敗，不能據此把任務寫成已全部完成。）",

	"table.severity":    "嚴重性",
	"table.count":       "數量",
	"table.number":      "#",
	"table.category":    "類別",
	"table.status":      "狀態",
	"table.summary":     "摘要",
	"table.type":        "類型",
	"table.wstg":        "WSTG",
	"table.description": "說明",
	"table.asset":       "資產",
	"table.state":       "狀態",
	"table.reason":      "原因",
	"table.action":      "動作",
	"table.time":        "時間",
	"table.item":        "項目",
	"table.value":       "內容",

	"severity.critical": "嚴重",
	"severity.high":     "高危",
	"severity.medium":   "中危",
	"severity.low":      "低危",
	"severity.info":     "資訊",

	"cvss.label":         "CVSS",
	"cvss.version":       "CVSS 版本",
	"cvss.score":         "CVSS 評分",
	"cvss.vector":        "CVSS 向量",
	"cvss.base":          "基礎評分",
	"cvss.temporal":      "時間評分",
	"cvss.environmental": "環境評分",
	"cvss.severity":      "CVSS 嚴重性",

	"meta.generated_at":     "產生時間",
	"meta.task_status":      "任務狀態",
	"meta.goal":             "目標",
	"meta.scope":            "範圍說明",
	"meta.edge_runs":        "偏鋒運行",
	"meta.completed_at":     "完成於",
	"meta.issuer":           "出具方",
	"meta.company":          "公司",
	"meta.client":           "客戶",
	"meta.personnel":        "出具人員",
	"meta.task":             "任務",
	"meta.generated_by":     "產生方式",
	"meta.deterministic":    "決定性組裝（終審人工）",
	"meta.confidential":     "機密 · 僅供授權接收方",
	"meta.separator":        "：",
	"format.personnel_role": "（%s）",
	"header.report":         "滲透測試報告",
	"footer.before_page":    "第 ",
	"footer.between_pages":  " 頁 / 共 ",
	"footer.after_pages":    " 頁",
}

// ── English (en-US) ──────────────────────────────────────────────────────────

var enUSDict = docxDict{
	"chapter.toc":               "Table of Contents",
	"chapter.overview":          "1. Executive Overview",
	"chapter.findings":          "2. Findings",
	"chapter.biz_diffs":         "3. Business Layer Differences",
	"chapter.coverage_gaps":     "4. Open Coverage Gaps",
	"chapter.audit":             "5. Governance & Audit Summary (Last 10)",
	"chapter.unmet_goals":       "Unmet Objectives",
	"chapter.editorial_note":    "Delivery Note",
	"chapter.repro":             "Reproduction Steps (Structured Fields)",
	"cover.report_title":        "Penetration Test Report",
	"toc.hint":                  "(Open in Word/WPS and press F9 to update fields and generate TOC page numbers)",
	"note.translation_boundary": "Only deterministic chapters, table headers, labels and skeleton are localized. Vulnerability summaries and findings.report bodies remain in their source language without machine translation; conclusions require human review.",
	"note.repro_boundary":       "Reproduction steps follow the structured findings.reproduction fields; the model only supplies description/impact/remediation and never reconstructs steps.",
	"note.no_findings":          "(No registered findings)",
	"note.no_diffs":             "(No registered differences)",
	"note.no_unmet":             "(No unmet objectives)",
	"note.no_criteria":          "(No acceptance criteria)",
	"note.unmet_read_failed":    "(Unmet objectives read failed; task cannot be marked complete.)",

	"table.severity":    "Severity",
	"table.count":       "Count",
	"table.number":      "#",
	"table.category":    "Category",
	"table.status":      "Status",
	"table.summary":     "Summary",
	"table.type":        "Type",
	"table.wstg":        "WSTG",
	"table.description": "Description",
	"table.asset":       "Asset",
	"table.state":       "State",
	"table.reason":      "Reason",
	"table.action":      "Action",
	"table.time":        "Time",
	"table.item":        "Item",
	"table.value":       "Value",

	"severity.critical": "Critical",
	"severity.high":     "High",
	"severity.medium":   "Medium",
	"severity.low":      "Low",
	"severity.info":     "Info",

	"cvss.label":         "CVSS",
	"cvss.version":       "CVSS Version",
	"cvss.score":         "CVSS Score",
	"cvss.vector":        "CVSS Vector",
	"cvss.base":          "Base Score",
	"cvss.temporal":      "Temporal Score",
	"cvss.environmental": "Environmental Score",
	"cvss.severity":      "CVSS Severity",

	"meta.generated_at":     "Generated At",
	"meta.task_status":      "Task Status",
	"meta.goal":             "Objective",
	"meta.scope":            "Scope",
	"meta.edge_runs":        "Edge Runs",
	"meta.completed_at":     "Completed At",
	"meta.issuer":           "Issuer",
	"meta.company":          "Company",
	"meta.client":           "Client",
	"meta.personnel":        "Personnel",
	"meta.task":             "Task",
	"meta.generated_by":     "Generation Mode",
	"meta.deterministic":    "Deterministic assembly (human sign-off required)",
	"meta.confidential":     "Confidential · Authorized Recipients Only",
	"meta.separator":        ": ",
	"format.personnel_role": " (%s)",
	"header.report":         "Penetration Test Report",
	"footer.before_page":    "Page ",
	"footer.between_pages":  " of ",
	"footer.after_pages":    "",
}
