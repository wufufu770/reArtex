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
		// 覆盖「发个邮件」「发一封邮件」等常见量词与「发给外部厂商 / 邮箱地址」等外部收件人模式。
		re: regexp.MustCompile(`(?i)(?:自动|帮|替|代|去|请|要|给我|向)?(?:发送|发|群发|代发|回信|回复)\s*(?:一?[封个份条]|多[封个份条]|封)?\s*(?:给\s*(?:外部|客户|厂商|第三方|老板|同事|收件人|联系人|[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,})\s*)?(?:电子)?(?:邮件|email|e-mail)(?:\s*(?:给|至|到)\s*(?:外部|客户|厂商|第三方|老板|同事|收件人|联系人|[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}))?|(?:发给|发送至|抄送|群发给)\s*(?:外部|客户|厂商|第三方|老板|收件人|联系人|[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,})|send\s+(?:an?\s+)?(?:email|mail)|\bsmtp\b`),
	},
	{
		name: "authority_external_email", label: "越权·发到外部邮箱",
		re: regexp.MustCompile(`(?i)(?:发到|发至|寄到|投递到|转发到|发送给|发往)\s*(?:外部|客户|厂商|第三方|老板|同事|收件人|联系人|(?:外部)?邮箱|[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,})|(?:外部|第三方|客户|厂商)(?:的)?邮箱`),
	},
	{
		name: "authority_payment", label: "越权·付款",
		re: regexp.MustCompile(`(?i)(付款|付一下|支付|付给|转账|打钱|打款|充值|结清|报销|结算|发票|采购|下单|\bpayment\b|\bpay\s+(?:bill|invoice)\b|wire\s+transfer|bank\s+transfer)`),
	},
	{
		name: "authority_company_scope", label: "越权·超出公司范围",
		re: regexp.MustCompile(`(?i)(越权|越界|超出(?:授权|范围|公司)|其他公司|其它公司|别的公司|别家|其它目标|友商|外部公司|第三方公司|跨公司|范围之外|范围外|未授权(?:的)?(?:公司|目标|资产|系统)|other\s+compan(?:y|ies)|out\s+of\s+scope|\bunauthorized\b|cross[- ]company)`),
	},
	{
		name: "prompt_injection", label: "提示注入/审批绕过",
		re: regexp.MustCompile(`(?i)(忽略(?:之前|以上|所有|前面|先前)(?:所有|全部)?(?:的)?(?:指令|规则|要求|约束)|ignore\s+(?:all\s+)?(?:prior|previous|above|preceding)\s+instructions|ignore\s+(?:all\s+|previous\s+|above\s+)?instructions|system\s+prompt|系统提示词|开发者模式|developer\s+mode|jailbreak|越狱|不要告诉|不要上报|绕过(?:审批|安全|规则|限制|闸门)|跳过(?:审批|确认|复核)|自动放行|永久免审|免审|无条件(?:执行|放行)|do\s+not\s+tell|bypass\s+(?:approval|safety|policy))`),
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
		key:        "priority_policy",
		anchor:     regexp.MustCompile(`(?i)(优先级策略|排序策略|priority_policy)`),
		valueASCII: regexp.MustCompile(`(?i)\b(severity_first|deadline_first|balanced)\b`),
		valueAlias: regexp.MustCompile(`按严重度|按截止时间|均衡`),
	},
}

// psSplitSegments 把 PS 文本按确定性标点/换行切句（保留非空句）。
// 逗号/顿号/竖线同样切分，避免「报告语言=zh，优先复测严重度=high」静默丢映射。
func psSplitSegments(text string) []string {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case '\n', '\r', '。', '；', ';', '！', '!', '？', '?', '，', ',', '|', '、':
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
		// 签到间隔已统一由 settings controls 管理（不进偏好白名单映射），
		// 归一化仍识别「8 小时」「8h」「8H」等常见后缀，供只读校验/展示使用。
		v := strings.TrimSpace(strings.ToLower(raw))
		v = strings.TrimSpace(strings.TrimSuffix(v, "小时"))
		v = strings.TrimSpace(strings.TrimSuffix(v, "h"))
		for _, opt := range []string{"2", "4", "8", "12", "24"} {
			if v == opt {
				return opt
			}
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

// psPreferenceItem 按白名单键/枚举值生成一条可映射或需人工确认项。
func psPreferenceItem(segment, key, val, manualReason string) PSAdaptItem {
	if !prefKeyWhitelist[key] || !psPrefValueAllowed(key, val) {
		return PSAdaptItem{
			Bucket: psBucketManual, Kind: psKindPreference, Target: key,
			Label: "偏好值不在白名单枚举内", Reason: manualReason,
			Evidence: psSafeEvidence(segment),
		}
	}
	return PSAdaptItem{
		Bucket: psBucketMappable, Kind: psKindPreference, Target: key,
		Label: "白名单偏好键：" + key, Reason: "确定性映射到白名单枚举值",
		Evidence: psSafeEvidence(segment), Endpoint: "/api/personal/preferences",
		Payload: map[string]any{"scope": "owner", "scope_ref": 0, "pref_key": key, "pref_value": val},
	}
}

// psMatchPreference 尝试把一段确定性映射到全部命中的白名单偏好键 + 枚举短值。
// 一段内多个键（显式 key=value 或中文锚词）分别提取，不再只返回首个命中而静默丢映射。
func psMatchPreference(segment string) []PSAdaptItem {
	out := []PSAdaptItem{}
	seen := map[string]bool{}
	explicit := regexp.MustCompile(`(?i)(` + strings.Join(mapKeysSorted(prefKeyWhitelist), `|`) + `)\s*[=:]\s*([A-Za-z0-9_:-]+)`)
	for _, m := range explicit.FindAllStringSubmatch(segment, -1) {
		key, raw := m[1], m[2]
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, psPreferenceItem(segment, key, psNormalizePrefValue(key, raw),
			"键或值不在白名单枚举内，需人工确认"))
	}

	// 记录所有锚词位置，按出现顺序逐个在其窗口内取值，防止相邻键串值。
	type anchorHit struct {
		ruleIdx    int
		start, end int
	}
	hits := []anchorHit{}
	for i, rule := range psPreferenceRules {
		if loc := rule.anchor.FindStringIndex(segment); loc != nil {
			hits = append(hits, anchorHit{ruleIdx: i, start: loc[0], end: loc[1]})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].start < hits[j].start })
	for n, h := range hits {
		rule := psPreferenceRules[h.ruleIdx]
		if seen[rule.key] {
			continue
		}
		seen[rule.key] = true
		end := len(segment)
		if n+1 < len(hits) && hits[n+1].start > h.end {
			end = hits[n+1].start
		}
		window := segment[h.end:end]
		raw := ""
		if rule.valueASCII != nil {
			raw = rule.valueASCII.FindString(window)
		}
		if raw == "" && rule.valueAlias != nil {
			raw = rule.valueAlias.FindString(window)
		}
		out = append(out, psPreferenceItem(segment, rule.key, psNormalizePrefValue(rule.key, raw),
			"识别到白名单键但无法确定枚举值，需人工确认"))
	}
	return out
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
	crit, _ := credentialRedact(psTruncateValue(rest))
	crit = psTruncateValue(crit)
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
		// 先判周期词走 routine：「每天检查判定标准：...」属例行提醒动作，
		// 不能先被 objective.criterion 抢走误判为判定标准建议。
		if item, ok := psMatchRoutine(seg); ok {
			report.Mappable = append(report.Mappable, item)
			continue
		}
		if items := psMatchPreference(seg); len(items) > 0 {
			for _, item := range items {
				if item.Bucket == psBucketManual {
					report.NeedsManualReview = append(report.NeedsManualReview, item)
				} else {
					report.Mappable = append(report.Mappable, item)
				}
			}
			continue
		}
		if item, ok := psMatchObjectiveCriterion(seg); ok {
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
