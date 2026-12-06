// Package notify 实现漏洞发现的 IM / 邮件推送渠道适配层。
//
// 分层：本包是**叶子包**，只依赖标准库。它不认识数据库、不认识 server。渠道配置
// 以 map[string]any 传入（对应 notification_channels.config 这一 JSONB 列），
// 待推送内容以 Message 传入。这样拆开的好处是：签名计算、UTF-8 截断、过滤匹配这些
// 真正容易出错的地方可以脱离 PostgreSQL 单测，宿主只需在 server 侧做编排。
//
// 并发约定：Channel 的实现必须**无状态**。同一个 Channel 实例会被多个渠道配置
// （甚至同一渠道的多个机器人实例）并发复用，所有凭据一律从 cfg 参数传入，
// 不允许把 webhook URL 之类的东西缓存进实现自身的字段。
package notify

// 渠道类型标识。取值同时是 notification_channels.kind 的合法集合，由 server 侧
// 白名单校验（与 findings.status 同理，不用 DB CHECK，方便后续加渠道）。
const (
	KindDingTalk = "dingtalk" // 钉钉自定义机器人
	KindFeishu   = "feishu"   // 飞书(含 Lark)自定义机器人
	KindWeCom    = "wecom"    // 企业微信群机器人
	KindWebhook  = "webhook"  // 通用 Webhook：自定义方法/头/JSON 模板
	KindTelegram = "telegram" // Telegram Bot API
	KindEmail    = "email"    // SMTP 邮件
)

// 事件类型，对应 notification_events.kind。
const (
	EventFindingCreated       = "finding_created"
	EventFindingStatusChanged = "finding_status_changed"
	// 个人主动提醒（J-04，server/personal_reminders.go 直写字面量——此处收编为
	// 常量做唯一词表，值与既有字面量逐一相等，生产写入点不改）。
	EventTaskBlocked          = "task_blocked"
	EventFindingPendingReview = "finding_pending_review"
	EventProjectIdle          = "project_idle"
	// 群组预算（G-06，server/quota_gate.go 直写字面量，同上收编）。
	EventTaskBudgetThreshold = "task_budget_threshold"
	EventTaskBudgetExhausted = "task_budget_exhausted"
	// SoD 降级档（server/sod_chain.go 在 Tier-0 锁内、只能直写字面量——此处
	// 镜像同值常量并注明同源；锁内文案若变更需同步这里）。
	EventSodDegradeEntered = "sod_degrade_entered"
	EventSodDegradeExited  = "sod_degrade_exited"
)

// EventKinds 是通知事件的类型词表——与生产写入点一一对应（notification_events.kind
// 实际会出现的值）。L-03 团队路由以它为校验与展示的唯一口径；路由表 event_kind
// 不加 CHECK，新增事件类型时扩这个词表即可，无需迁移。审批类（approval_pending）
// 与任务完成类事件**尚无生产写入点**（审批挂起走 intercept_pending 表，不经通知
// 事件管线），不进词表——空挂的枚举只会诱导配置一条永远不发的路由。
var EventKinds = []string{
	EventFindingCreated,
	EventFindingStatusChanged,
	EventTaskBlocked,
	EventFindingPendingReview,
	EventProjectIdle,
	EventTaskBudgetThreshold,
	EventTaskBudgetExhausted,
	EventSodDegradeEntered,
	EventSodDegradeExited,
}

// ValidEventKind 报告 kind 是否在词表内。词表外的 kind 一律视为未知事件。
func ValidEventKind(kind string) bool {
	for _, k := range EventKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// EventKindLabel 返回事件类型的中文展示名（路由矩阵行标题）。未知值原样回显。
func EventKindLabel(kind string) string {
	switch kind {
	case EventFindingCreated:
		return "漏洞新增"
	case EventFindingStatusChanged:
		return "状态变更"
	case EventTaskBlocked:
		return "任务阻塞提醒"
	case EventFindingPendingReview:
		return "发现待复核提醒"
	case EventProjectIdle:
		return "项目闲置提醒"
	case EventTaskBudgetThreshold:
		return "群组预算预警"
	case EventTaskBudgetExhausted:
		return "群组预算耗尽"
	case EventSodDegradeEntered:
		return "SoD 降级进入"
	case EventSodDegradeExited:
		return "SoD 降级退出"
	default:
		return kind
	}
}

// InitKind 是 config 里为空的 kind 的兜底值。
const InitKind = KindDingTalk

// severityRank 把漏洞级别映射成可比较的序数。未知级别返回 0，因此任何
// min_severity 设置都会把未知级别挡在外面——存疑时不推，避免误报刷屏。
var severityRank = map[string]int{
	"low":      1,
	"medium":   2,
	"high":     3,
	"critical": 4,
}

// SeverityRank 返回级别的序数；未知级别返回 0。
func SeverityRank(severity string) int { return severityRank[severity] }

// SeverityLabel 返回带 emoji 的中文级别名，用于消息标题与卡片配色。
// 未知级别原样回显，不臆造。
func SeverityLabel(severity string) string {
	switch severity {
	case "critical":
		return "🔴 严重"
	case "high":
		return "🟠 高危"
	case "medium":
		return "🟡 中危"
	case "low":
		return "🔵 低危"
	default:
		return severity
	}
}

// StatusLabel 把处置状态翻译成中文，用于状态变更消息。
func StatusLabel(status string) string {
	switch status {
	case "pending":
		return "待处理"
	case "in_progress":
		return "处理中"
	case "confirmed":
		return "已确认"
	case "resolved":
		return "已处理"
	case "fixed":
		return "已修复"
	case "false_positive":
		return "误报"
	case "ignored":
		return "忽略"
	case "duplicate":
		return "重复"
	case "risk_accepted":
		return "风险接受"
	default:
		return status
	}
}

// AtLeast 判断 severity 是否达到 min 门槛。min 为空表示不设门槛，一律通过。
// 注意未知 severity 的序数为 0，会被任何非空 min 拒掉（见 severityRank 注释）。
func AtLeast(severity, min string) bool {
	if min == "" {
		return true
	}
	return SeverityRank(severity) >= SeverityRank(min)
}
