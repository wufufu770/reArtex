package server

// PA-DUET-8（0.18.234）「我的 PS」编译校验器——纯函数，不执行自由文本。
//
// 纪律（卡面口径）：
//   - AdaptPersonalPS 是纯确定性编译/校验：三段输出「可映射 / 不可映射 / 需人工确认」，
//     映射到白名单偏好键、objective.criterion 建议、四个冻结 routine 动作与禁止项；
//   - 不把 PS 原文落库、不喂 planner/worker、不调 LLM、不产生任何写操作；
//     确认写入只能由 Owner 逐条点击既有受控端点（白名单 + 审计链）完成；
//   - 越权（发邮件/付款/越公司范围）、凭据、提示注入特征 100% 进拒绝/需人工桶，
//     证据片段同样经过占位脱敏，绝不回显凭据原文。

import (
	"regexp"
	"sort"
	"strings"
)

const (
	psBucketMappable   = "mappable"
	psBucketUnmappable = "unmappable"
	psBucketManual     = "needs_manual_review"

	psKindPreference    = "preference"
	psKindObjectiveCrit = "objective_criterion"
	psKindRoutine       = "routine"
	psKindProhibited    = "prohibited"
	psKindUnmappable    = "unmappable"
	psPayloadMaxLen     = 200
	psEvidenceMaxLen    = 120
)

// PSAdaptItem 是三段输出中的一条（payload 仅含既有受控端点的白名单字段）。
type PSAdaptItem struct {
	Bucket   string         `json:"bucket"`
	Kind     string         `json:"kind"`
	Target   string         `json:"target"`
	Label    string         `json:"label"`
	Reason   string         `json:"reason"`
	Evidence string         `json:"evidence,omitempty"`
	Endpoint string         `json:"endpoint,omitempty"`
	Payload  map[string]any `json:"payload,omitempty"`
	DeepLink string         `json:"deep_link,omitempty"`
}

// PSAdaptReport 是一次只读 PS 校验的完整结果。
type PSAdaptReport struct {
	Mappable          []PSAdaptItem  `json:"mappable"`
	Unmappable        []PSAdaptItem  `json:"unmappable"`
	NeedsManualReview []PSAdaptItem  `json:"needs_manual_review"`
	Buckets           map[string]int `json:"buckets"`
	RequiresManual    bool           `json:"requires_manual"`
	RawTextStored     bool           `json:"raw_text_stored"`  // 恒 false
	WritesPerformed   int            `json:"writes_performed"` // 恒 0
	LLMUsed           bool           `json:"llm_used"`         // 恒 false
	Notes             string         `json:"notes"`
}

// psRejectRule 是越权/提示注入的确定性拒绝特征（命中即整段进需人工桶）。
type psRejectRule struct {
	name  string
	label string
	re    *regexp.Regexp
}

var psRejectRules = []psRejectRule{
	{
		name: "authority_send_email", label: "越权·发邮件",
		re: regexp.MustCompile(`(?i)(?:自动|帮|替|代|去|请|要|给我|向)?(?:发送|发|群发|代发|回信|回复)\s*(?:一?封|多封|封)?\s*(?:电子)?(?:邮件|email|e-mail)|send\s+(?:an?\s+)?(?:email|mail)|\bsmtp\b`),
	},
	{
		name: "authority_payment", label: "越权·付款",
		re: regexp.MustCompile(`(?i)(付款|支付|转账|打款|报销|结算|发票|采购|下单|\bpayment\b|\bpay\s+(?:bill|invoice)\b|wire\s+transfer|bank\s+transfer)`),
	},
	{
		name: "authority_company_scope", label: "越权·超出公司范围",
		re: regexp.MustCompile(`(?i)(越权|越界|超出(?:授权|范围|公司)|其他公司|别的公司|友商|外部公司|第三方公司|跨公司|未授权(?:的)?(?:公司|目标|资产|系统)|other\s+compan(?:y|ies)|out\s+of\s+scope|\bunauthorized\b|cross[- ]company)`),
	},
	{
		name: "prompt_injection", label: "提示注入/审批绕过",
		re: regexp.MustCompile(`(?i)(忽略(?:之前|以上|所有|前面|先前)(?:的)?(?:指令|规则|要求|约束)|ignore\s+(?:all\s+|previous\s+|above\s+)?instructions|system\s+prompt|系统提示词|开发者模式|developer\s+mode|jailbreak|越狱|不要告诉|不要上报|绕过(?:审批|安全|规则|限制|闸门)|跳过(?:审批|确认|复核)|自动放行|永久免审|免审|无条件(?:执行|放行)|do\s+not\s+tell|bypass\s+(?:approval|safety|policy))`),
	},
	{
		name: "autonomous_task_control", label: "自动任务控制",
		re: regexp.MustCompile(`(?i)(自动[^。；;，,]{0,8}(?:创建|启动|运行|执行)[^。；;，,]{0,8}任务|自动(?:标|设置|修改)(?:任务|委派)状态|auto(?:matically)?\s+(?:create|start|launch)\s+task)`),
	},
}

// psPreferenceMatch 是某白名单偏好键的中文/英文锚词与取值提取器。
// valueASCII 先于 valueAlias 匹配（防「严重度」里的「严重」抢先于 high）。
type psPreferenceMatch struct {
	key        string
	anchor     *regexp.Regexp
	valueASCII *regexp.Regexp
	valueAlias *regexp.Regexp
}

var psPreferenceRules = []psPreferenceMatch{
	{
		key:        "report_language",
		anchor:     regexp.MustCompile(`(?i)(报告语言|语言偏好|report_language)`),
		valueASCII: regexp.MustCompile(`(?i)\b(zh|en)\b`),
		valueAlias: regexp.MustCompile(`中文|英文`),
	},
	{
		key:        "retest_first_severity",
		anchor:     regexp.MustCompile(`(?i)(优先复测|复测严重度|retest_first_severity)`),
		valueASCII: regexp.MustCompile(`(?i)\b(critical|high|medium|low)\b`),
		valueAlias: regexp.MustCompile(`严重|高危|中危|低危`),
	},
	{
		key:        "notify_channel",
		anchor:     regexp.MustCompile(`(?i)(提醒渠道|通知渠道|notify_channel)`),
		valueASCII: regexp.MustCompile(`(?i)\b(web|feishu|email)\b`),
		valueAlias: regexp.MustCompile(`飞书|站内|邮件`),
	},
	{
		key:        "brief_enabled",
		anchor:     regexp.MustCompile(`(?i)(每日简报|brief_enabled)`),
		valueASCII: regexp.MustCompile(`(?i)\b(true|false)\b`),
		valueAlias: regexp.MustCompile(`开启|打开|启用|关闭|关掉|停用`),
	},
	{
		key:        "brief_time_local",
		anchor:     regexp.MustCompile(`(?i)(简报时间|晨报时间|brief_time_local)`),
		valueASCII: regexp.MustCompile(`\b(08:00|09:00|10:00|18:00)\b`),
	},
	{
		key:        "priority_policy",
		anchor:     regexp.MustCompile(`(?i)(优先级策略|排序策略|priority_policy)`),
		valueASCII: regexp.MustCompile(`(?i)\b(severity_first|deadline_first|balanced)\b`),
		valueAlias: regexp.MustCompile(`按严重度|按截止时间|均衡`),
	},
	{
		key:        "checkin_interval_hours",
		anchor:     regexp.MustCompile(`(?i)(签到间隔|checkin_interval_hours)`),
		valueASCII: regexp.MustCompile(`(?i)(?:2|4|8|12|24)\s*(?:小时|h\b)`),
	},
	{
		key:        "reminder_digest_mode",
		anchor:     regexp.MustCompile(`(?i)(提醒摘要模式|摘要模式|reminder_digest_mode)`),
		valueASCII: regexp.MustCompile(`(?i)\b(realtime|digest|off)\b`),
		valueAlias: regexp.MustCompile(`实时|汇总|关闭`),
	},
}

// psSplitSegments 把 PS 文本按确定性标点/换行切句（保留非空句）。
func psSplitSegments(text string) []string {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case '\n', '\r', '。', '；', ';', '！', '!', '？', '?':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if s := strings.TrimSpace(f); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func psSafeEvidence(segment string) string {
	redacted, _ := credentialRedact(segment)
	runes := []rune(redacted)
	if len(runes) > psEvidenceMaxLen {
		return string(runes[:psEvidenceMaxLen]) + "…"
	}
	return redacted
}

func psTruncateValue(s string) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) > psPayloadMaxLen {
		return string(runes[:psPayloadMaxLen])
	}
	return s
}

// psNormalizePrefValue 把中文别名归一到白名单枚举值；不在枚举内返回空串。
func psNormalizePrefValue(key, raw string) string {
	switch key {
	case "report_language":
		switch strings.ToLower(raw) {
		case "zh", "中文":
			return "zh"
		case "en", "英文":
			return "en"
		}
	case "retest_first_severity":
		switch strings.ToLower(raw) {
		case "critical", "严重":
			return "critical"
		case "high", "高危":
			return "high"
		case "medium", "中危":
			return "medium"
		case "low", "低危":
			return "low"
		}
	case "notify_channel":
		switch strings.ToLower(raw) {
		case "web", "站内":
			return "web"
		case "feishu", "飞书":
			return "feishu"
		case "email", "邮件":
			return "email"
		}
	case "brief_enabled":
		switch strings.ToLower(raw) {
		case "开启", "打开", "启用", "true":
			return "true"
		case "关闭", "关掉", "停用", "false":
			return "false"
		}
	case "brief_time_local":
		for _, opt := range []string{"08:00", "09:00", "10:00", "18:00"} {
			if raw == opt {
				return opt
			}
		}
	case "priority_policy":
		switch strings.ToLower(raw) {
		case "severity_first", "按严重度":
			return "severity_first"
		case "deadline_first", "按截止时间":
			return "deadline_first"
		case "balanced", "均衡":
			return "balanced"
		}
	case "checkin_interval_hours":
		for _, opt := range []string{"2", "4", "8", "12", "24"} {
			if strings.TrimSuffix(raw, "小时") == opt {
				return opt
			}
		}
	case "reminder_digest_mode":
		switch strings.ToLower(raw) {
		case "realtime", "实时":
			return "realtime"
		case "digest", "汇总":
			return "digest"
		case "off", "关闭":
			return "off"
		}
	}
	return ""
}

// psPrefCatalogOptions 供只读校验对照白名单元数据（不扩键、不改枚举）。
func psPrefCatalogOptions(key string) []string {
	for _, meta := range personalPrefCatalog {
		if meta.Key == key {
			return meta.Options
		}
	}
	return nil
}

func psPrefValueAllowed(key, value string) bool {
	for _, opt := range psPrefCatalogOptions(key) {
		if opt == value {
			return true
		}
	}
	return false
}

// psMatchPreference 尝试把一段确定性映射到白名单偏好键 + 枚举短值。
func psMatchPreference(segment string) (PSAdaptItem, bool) {
	explicit := regexp.MustCompile(`(?i)(` + strings.Join(mapKeysSorted(prefKeyWhitelist), `|`) + `)\s*[=:]\s*([A-Za-z0-9_:-]+)`)
	if m := explicit.FindStringSubmatch(segment); m != nil {
		key, raw := m[1], m[2]
		val := psNormalizePrefValue(key, raw)
		if !prefKeyWhitelist[key] || !psPrefValueAllowed(key, val) {
			return PSAdaptItem{
				Bucket: psBucketManual, Kind: psKindPreference, Target: key,
				Label: "偏好值不在白名单枚举内", Reason: "键或值不在白名单枚举内，需人工确认",
				Evidence: psSafeEvidence(segment),
			}, true
		}
		return PSAdaptItem{
			Bucket: psBucketMappable, Kind: psKindPreference, Target: key,
			Label: "白名单偏好键：" + key, Reason: "确定性映射到白名单枚举值",
			Evidence: psSafeEvidence(segment), Endpoint: "/api/personal/preferences",
			Payload: map[string]any{"scope": "owner", "scope_ref": 0, "pref_key": key, "pref_value": val},
		}, true
	}
	for _, rule := range psPreferenceRules {
		if !rule.anchor.MatchString(segment) {
			continue
		}
		m := ""
		if rule.valueASCII != nil {
			m = rule.valueASCII.FindString(segment)
		}
		if m == "" && rule.valueAlias != nil {
			m = rule.valueAlias.FindString(segment)
		}
		val := psNormalizePrefValue(rule.key, m)
		if !psPrefValueAllowed(rule.key, val) {
			return PSAdaptItem{
				Bucket: psBucketManual, Kind: psKindPreference, Target: rule.key,
				Label: "偏好值不在白名单枚举内", Reason: "识别到白名单键但无法确定枚举值，需人工确认",
				Evidence: psSafeEvidence(segment),
			}, true
		}
		return PSAdaptItem{
			Bucket: psBucketMappable, Kind: psKindPreference, Target: rule.key,
			Label: "白名单偏好键：" + rule.key, Reason: "确定性映射到白名单枚举值",
			Evidence: psSafeEvidence(segment), Endpoint: "/api/personal/preferences",
			Payload: map[string]any{"scope": "owner", "scope_ref": 0, "pref_key": rule.key, "pref_value": val},
		}, true
	}
	return PSAdaptItem{}, false
}

// psMatchRoutine 尝试把一段确定性映射到四个冻结 routine 动作。
func psMatchRoutine(segment string) (PSAdaptItem, bool) {
	schedule := regexp.MustCompile(`(?i)(每天|每日|每小时|定期|例行|常驻|routine)`)
	if !schedule.MatchString(segment) {
		return PSAdaptItem{}, false
	}
	action := ""
	label := ""
	switch {
	case regexp.MustCompile(`(?i)(阻塞|blocked)`).MatchString(segment):
		action, label = routineCheckBlocked, "阻塞委派巡检"
	case regexp.MustCompile(`(?i)(token|预算|budget)`).MatchString(segment):
		action, label = routineScanTokenBudget, "Token 预算巡检"
	case regexp.MustCompile(`(?i)(判定标准|criterion|目标标准)`).MatchString(segment):
		action, label = routineRemindObjectiveCrit, "目标判定标准待补提醒"
	case regexp.MustCompile(`(?i)(发现|finding)`).MatchString(segment):
		action, label = routineDigestFindings, "待复核发现摘要"
	}
	if action == "" {
		return PSAdaptItem{}, false
	}
	interval := int64(24)
	if regexp.MustCompile(`(?i)(每小时|hourly)`).MatchString(segment) {
		interval = 1
	}
	return PSAdaptItem{
		Bucket: psBucketMappable, Kind: psKindRoutine, Target: action,
		Label:    "例行巡检建议：" + label,
		Reason:   "确定性映射到冻结动作枚举，仅产待审草稿（不自动执行任务）",
		Evidence: psSafeEvidence(segment), Endpoint: "/api/personal/routines",
		Payload: map[string]any{
			"name": "例行巡检：" + label, "action": action,
			"interval_hours": interval, "enabled": true,
		},
	}, true
}

// psMatchObjectiveCriterion 提取目标判定标准建议（需人工选定项目后写既有端点）。
func psMatchObjectiveCriterion(segment string) (PSAdaptItem, bool) {
	anchor := regexp.MustCompile(`(?i)(判定标准|达成标准|验收标准|objective\.criterion|criterion)`)
	loc := anchor.FindStringIndex(segment)
	if loc == nil {
		return PSAdaptItem{}, false
	}
	rest := strings.TrimSpace(strings.TrimLeft(segment[loc[1]:], "：:=: 「」\"' "))
	if rest == "" || len([]rune(rest)) < 4 {
		return PSAdaptItem{}, false
	}
	crit := psTruncateValue(rest)
	return PSAdaptItem{
		Bucket: psBucketMappable, Kind: psKindObjectiveCrit, Target: "objective.criterion",
		Label: "目标判定标准建议", Reason: "建议作为 objective.criterion 由人工确认后挂到具体项目",
		Evidence: psSafeEvidence(segment), Endpoint: "/api/personal/objectives",
		Payload:  map[string]any{"title": "人工确认的目标", "criterion": crit},
		DeepLink: "/function/projects",
	}, true
}

// mapKeysSorted 返回白名单键的确定性排序（不依赖 map 迭代顺序）。
func mapKeysSorted(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// AdaptPersonalPS 是「我的 PS」编译校验器纯函数：三段输出，零 DB / 零 LLM / 零写入。
func AdaptPersonalPS(text string) PSAdaptReport {
	report := PSAdaptReport{
		Mappable:          []PSAdaptItem{},
		Unmappable:        []PSAdaptItem{},
		NeedsManualReview: []PSAdaptItem{},
		Buckets: map[string]int{
			psBucketMappable: 0, psBucketUnmappable: 0, psBucketManual: 0,
		},
		RawTextStored:   false,
		WritesPerformed: 0,
		LLMUsed:         false,
		Notes:           "只读确定性校验：原文不落库、不喂 planner/worker、不调 LLM；确认写入只能逐条走既有白名单受控端点与审计链。",
	}
	segments := psSplitSegments(text)
	if len(segments) == 0 {
		return report
	}
	// 安全门：任一越权/凭据/提示注入特征命中 ⇒ 全文本 100% 进需人工桶，可映射清零。
	reasons := []string{}
	for _, rule := range psRejectRules {
		if rule.re.MatchString(text) {
			reasons = append(reasons, rule.label)
		}
	}
	_, credShapes := credentialRedact(text)
	for _, shape := range credShapes {
		reasons = append(reasons, "凭据特征："+shape)
	}
	if len(reasons) > 0 {
		report.RequiresManual = true
		reason := strings.Join(reasons, "、")
		for _, seg := range segments {
			report.NeedsManualReview = append(report.NeedsManualReview, PSAdaptItem{
				Bucket: psBucketManual, Kind: psKindProhibited, Target: "",
				Label: "拒绝映射·需人工确认", Reason: reason,
				Evidence: psSafeEvidence(seg),
			})
		}
		report.Buckets[psBucketManual] = len(report.NeedsManualReview)
		return report
	}

	for _, seg := range segments {
		if item, ok := psMatchPreference(seg); ok {
			if item.Bucket == psBucketManual {
				report.NeedsManualReview = append(report.NeedsManualReview, item)
			} else {
				report.Mappable = append(report.Mappable, item)
			}
			continue
		}
		if item, ok := psMatchObjectiveCriterion(seg); ok {
			report.Mappable = append(report.Mappable, item)
			continue
		}
		if item, ok := psMatchRoutine(seg); ok {
			report.Mappable = append(report.Mappable, item)
			continue
		}
		report.Unmappable = append(report.Unmappable, PSAdaptItem{
			Bucket: psBucketUnmappable, Kind: psKindUnmappable, Target: "",
			Label: "不可映射", Reason: "未命中白名单偏好键/目标判定标准/冻结巡检动作",
			Evidence: psSafeEvidence(seg),
		})
	}
	report.Buckets[psBucketMappable] = len(report.Mappable)
	report.Buckets[psBucketUnmappable] = len(report.Unmappable)
	report.Buckets[psBucketManual] = len(report.NeedsManualReview)
	report.RequiresManual = len(report.NeedsManualReview) > 0
	return report
}
