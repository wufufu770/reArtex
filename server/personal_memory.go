package server

// J-01（0.15.219）持久 Owner 上下文——四级记忆作用域与合并读取。
//
// 职责边界（卡面口径）：
//   - 偏好写入只接受白名单键（渗透测试相关），凭据类值直接拒绝并记审计链；
//     写入不经过 LLM 自由发挥——偏好变更只能由 Owner 显式保存（J-02 设置入口）
//     或从「Owner 明确确认过的行为」提炼（提炼进草稿、确认才生效，I-03 模式）。
//   - 读取按 chat > task-hall > project > owner 合并（下级覆盖上级同名键）；
//     注入 planner 态势走宿主侧回调（ownerContext，仿 strategyContext 模式），
//     worker 不直接读 Owner 全量偏好——Agent 工具面上没有这扇门。
//   - 凭据拦截：卡面「沿用 internal/ingestsanitize 口径」经核实不成立——
//     ingestsanitize 是提示注入特征（指令覆盖/系统提示词试探），不是凭据形态；
//     凭据拦截用本文件的 credentialRes（凭据形状正则），拒绝时落审计链
//     （与 amberWrite 的 SensitiveHit 拒绝同构：拒绝是事实，进链）。

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// MemoryScope 是四级记忆作用域（读取优先级：chat > task-hall > project > owner）。
type MemoryScope string

const (
	ScopeOwner    MemoryScope = "owner"     // 跨渗透测试项目
	ScopeProject  MemoryScope = "project"   // 单个渗透测试项目
	ScopeTaskHall MemoryScope = "task-hall" // 任务大厅进行中集合
	ScopeChat     MemoryScope = "chat"      // 单次对话
)

func (s MemoryScope) valid() bool {
	switch s {
	case ScopeOwner, ScopeProject, ScopeTaskHall, ScopeChat:
		return true
	}
	return false
}

// needsRef 报告作用域是否要求非零 scope_ref（project=项目 id / chat=会话 id；
// owner / task-hall 恒用 0——本仓任务大厅是单大厅）。
func (s MemoryScope) needsRef() bool {
	return s == ScopeProject || s == ScopeChat
}

// prefKeyWhitelist 是偏好键白名单（J-01 三例起步；PA-DUET-1 受控扩 5 个 Owner
// 设定键——只收枚举/短值，不做运行期自由扩键。偏好面仍是冻结面，防「往记忆里
// 塞任意语义」；profile.notes 不在此面，绝不进 planner 系统提示词/ownerContextBlock）。
var prefKeyWhitelist = map[string]bool{
	"report_language":        true, // 报告语言（如 zh/en）
	"retest_first_severity":  true, // 该严重度及以上的发现必须先复测（如 critical）
	"notify_channel":         true, // 提醒投递渠道（J-04 消费）
	"brief_enabled":          true, // Owner 每日简报开关（true/false）
	"brief_time_local":       true, // 简报本地时间（HH:MM 短值）
	"priority_policy":        true, // 优先级策略（枚举）
	"checkin_interval_hours": true, // 签到间隔小时数（短数字值）
	"reminder_digest_mode":   true, // 提醒摘要模式（枚举）
}

// taskContextPrefKeys 是 ResolveForTask 注入 planner 态势的渗透确定性键子集。
// PA-DUET-1 新增的 Owner 设定键虽在写入白名单内，但不进入任务态势注入面
// （owner 设定只读展示/确定性调度消费，不塞进 planner 提示词）。
var taskContextPrefKeys = []string{
	"report_language",
	"retest_first_severity",
	"notify_channel",
}

// personalPrefMeta 是白名单键的只读展示元数据（枚举选项/说明，供 Owner 设定面
// 消费；不构成写入校验放宽或收紧——SetPreference 仍只走白名单 + scope_ref +
// credentialHit + 审计链）。
type personalPrefMeta struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Options     []string `json:"options,omitempty"`
	InjectsTask bool     `json:"injects_task,omitempty"`
}

// personalPrefCatalog 与 prefKeyWhitelist 一一对应（顺序稳定，供 API 只读展示）。
var personalPrefCatalog = []personalPrefMeta{
	{
		Key: "report_language", Label: "报告语言",
		Description: "渗透测试报告语言；渗透确定性键，注入任务态势",
		Options:     []string{"zh", "en"}, InjectsTask: true,
	},
	{
		Key: "retest_first_severity", Label: "优先复测严重度",
		Description: "该严重度及以上的发现必须先复测；渗透确定性键，注入任务态势",
		Options:     []string{"critical", "high", "medium", "low"}, InjectsTask: true,
	},
	{
		Key: "notify_channel", Label: "提醒投递渠道",
		Description: "提醒投递渠道（J-04 消费）；渗透确定性键，注入任务态势",
		Options:     []string{"web", "feishu", "email"}, InjectsTask: true,
	},
	{
		Key: "brief_enabled", Label: "每日简报开关",
		Description: "Owner 每日简报是否启用（枚举短值，不进 planner 态势）",
		Options:     []string{"true", "false"},
	},
	{
		Key: "brief_time_local", Label: "简报本地时间",
		Description: "每日简报的本地触发时刻（HH:MM 短值，不进 planner 态势）",
		Options:     []string{"08:00", "09:00", "10:00", "18:00"},
	},
	{
		Key: "priority_policy", Label: "优先级策略",
		Description: "任务/发现排序策略（枚举，不进 planner 态势）",
		Options:     []string{"severity_first", "deadline_first", "balanced"},
	},
	{
		Key: "checkin_interval_hours", Label: "签到间隔（小时）",
		Description: "Owner 签到间隔小时数（短数字值，不进 planner 态势）",
		Options:     []string{"2", "4", "8", "12", "24"},
	},
	{
		Key: "reminder_digest_mode", Label: "提醒摘要模式",
		Description: "提醒投递的汇总方式（枚举，不进 planner 态势）",
		Options:     []string{"realtime", "digest", "off"},
	},
}

// personalScopeMeta 是四级记忆作用域的只读展示元数据（precedence 越大优先级越高）。
type personalScopeMeta struct {
	Scope      string `json:"scope"`
	Label      string `json:"label"`
	NeedsRef   bool   `json:"needs_ref"`
	Precedence int    `json:"precedence"`
}

// personalScopeCatalog 与 resolveOrder 同口径（chat > task-hall > project > owner）。
var personalScopeCatalog = []personalScopeMeta{
	{Scope: string(ScopeOwner), Label: "Owner（全局）", NeedsRef: false, Precedence: 1},
	{Scope: string(ScopeProject), Label: "渗透项目", NeedsRef: true, Precedence: 2},
	{Scope: string(ScopeTaskHall), Label: "任务大厅", NeedsRef: false, Precedence: 3},
	{Scope: string(ScopeChat), Label: "单次对话", NeedsRef: true, Precedence: 4},
}

// credentialRes 是凭据形状特征（命中即拒绝写入并记审计）。只认「像凭据的值」，
// 不做内容理解；误杀面用白名单键值形态控制（偏好值是枚举/短词，不该长得像密钥）。
// PA-DUET-7：确定性形状扩展（AWS 多前缀 / PEM / JWT / 密码赋值 / 云与平台 token /
// 带密码连接串 / Basic 头），仍维持纯形状匹配，中文确定性提醒零命中。
var credentialRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key|client[_-]?secret|private[_-]?key|auth[_-]?code|session[_-]?token|credential)\s*[=:]\s*["']?[^\s"';，。]{4,}`),
	regexp.MustCompile(`(?:AKIA|ASIA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA|APKA)[0-9A-Z]{16}`),            // AWS key id
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),                                      // PEM 私钥
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_-]{10,})?`),      // JWT
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),                                              // GitHub token
	regexp.MustCompile(`sk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,}`),                                    // OpenAI / Anthropic 形态
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),                                            // Slack token
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._-]{20,}`),                                        // Bearer 头粘值
	regexp.MustCompile(`AIza[0-9A-Za-z_-]{35}`),                                                   // Google API key
	regexp.MustCompile(`(?i)\b(?:x-api-key|x-auth-token|authorization)\s*[=:]\s*\S+`),             // 请求头粘值
	regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?)://[^\s:@/]+:[^\s@/]+@`), // 带密码连接串
	regexp.MustCompile(`(?i)\bBasic\s+[A-Za-z0-9+/]{16,}={0,2}\b`),                                // Basic 认证头
}

// credentialShapeNames 与 credentialRes 一一对应，只给形状名、绝不含命中原文。
var credentialShapeNames = []string{
	"key_value_assignment", "aws_key_id", "pem_private_key", "jwt",
	"github_token", "sk_token", "slack_token", "bearer_header",
	"google_api_key", "auth_header_value", "db_connection_string", "basic_auth_header",
}

const credentialRedactionPlaceholder = "[已脱敏凭据]"

// credentialHit 只返回命中的凭据形状名（空串 = 未命中），绝不返回命中原文：
// 调用方把结果写进审计链 Reason 与 HTTP 400 响应，返回原文会反向泄露凭据。
func credentialHit(value string) string {
	for i, re := range credentialRes {
		if re.MatchString(value) {
			if i < len(credentialShapeNames) {
				return credentialShapeNames[i]
			}
			return "credential_shape"
		}
	}
	return ""
}

type credentialSpan struct{ start, end int }

// credentialRedact 确定性占位脱敏：合并所有形状命中区间，返回脱敏后文本与命中的
// 形状名列表（不含任何凭据原文），供提醒落库/外发与审计消费。
func credentialRedact(value string) (string, []string) {
	spans := []credentialSpan{}
	names := []string{}
	seen := map[string]bool{}
	for i, re := range credentialRes {
		for _, loc := range re.FindAllStringIndex(value, -1) {
			spans = append(spans, credentialSpan{start: loc[0], end: loc[1]})
			name := credentialShapeNames[i]
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	if len(spans) == 0 {
		return value, nil
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end > spans[j].end
	})
	merged := []credentialSpan{spans[0]}
	for _, sp := range spans[1:] {
		last := &merged[len(merged)-1]
		if sp.start <= last.end {
			if sp.end > last.end {
				last.end = sp.end
			}
		} else {
			merged = append(merged, sp)
		}
	}
	var b strings.Builder
	pos := 0
	for _, sp := range merged {
		b.WriteString(value[pos:sp.start])
		b.WriteString(credentialRedactionPlaceholder)
		pos = sp.end
	}
	b.WriteString(value[pos:])
	return b.String(), names
}

// PersonalMemory 负责四级记忆的读写合并。
type PersonalMemory struct{ pg *db.DB }

// NewPersonalMemory 装配（pg 为空返回 nil——调用方按无记忆处理）。
func NewPersonalMemory(pg *db.DB) *PersonalMemory {
	if pg == nil {
		return nil
	}
	return &PersonalMemory{pg: pg}
}

// SetPreference 写一条偏好：白名单外键拒绝（不落库不审计——拼写错误不构成安全
// 事件）；凭据类值拒绝并落审计链（tool=personal_pref action=credential_rejected，
// Source=personal，payload 只含键名不含值）。scope 为 project/chat 时 scopeRef
// 必须非零（项目 id / 会话 id），owner/task-hall 忽略 ref（恒 0）。
func (m *PersonalMemory) SetPreference(scope MemoryScope, scopeRef int64, key, value string) error {
	if m == nil || m.pg == nil {
		return fmt.Errorf("记忆层未装配")
	}
	if !scope.valid() {
		return fmt.Errorf("非法记忆作用域: %q", string(scope))
	}
	if !prefKeyWhitelist[key] {
		return fmt.Errorf("偏好键 %q 不在白名单（渗透测试相关偏好之外不接受）", key)
	}
	if scope.needsRef() && scopeRef <= 0 {
		return fmt.Errorf("作用域 %s 需要 scope_ref（project=项目 id / chat=会话 id）", string(scope))
	}
	if hit := credentialHit(value); hit != "" {
		err := fmt.Errorf("偏好值命中凭据特征（%s），拒绝写入", hit)
		_, _ = m.pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "owner",
			ToolName: "personal_pref",
			Action:   "credential_rejected",
			Reason:   err.Error(),
			Source:   "personal",
			Payload:  mustJSONValue(map[string]any{"pref_key": key}),
		})
		return err
	}
	ref := int64(0)
	if scope.needsRef() {
		ref = scopeRef
	}
	return m.pg.SetPreference(string(scope), ref, key, value)
}

// resolveOrder 是合并优先级（低 → 高；后命中覆盖先命中）。
var resolveOrder = []MemoryScope{ScopeOwner, ScopeProject, ScopeTaskHall, ScopeChat}

// ResolvePreference 按四级作用域合并取一个偏好键：chat > task-hall > project >
// owner（下级覆盖上级同名键）。projectID≤0 / chatRef≤0 时对应级跳过。单级读失败
// 按无该级记忆处理（记忆是提示不是边界——与 db/memory.go §11.3 同纪律）。
func (m *PersonalMemory) ResolvePreference(key string, chatRef, projectID int64) (string, bool) {
	if m == nil || m.pg == nil {
		return "", false
	}
	val, found := "", false
	for _, sc := range resolveOrder {
		var ref int64
		switch sc {
		case ScopeOwner, ScopeTaskHall:
			ref = 0
		case ScopeProject:
			if projectID <= 0 {
				continue
			}
			ref = projectID
		case ScopeChat:
			if chatRef <= 0 {
				continue
			}
			ref = chatRef
		}
		prefs, err := m.pg.ListPreferences(string(sc), ref)
		if err != nil {
			continue
		}
		for _, p := range prefs {
			if p.PrefKey == key {
				val, found = p.PrefValue, true
			}
		}
	}
	return val, found
}

// ResolveForTask 合并与当前渗透测试任务相关的记忆，返回注入 planner 态势的
// 文本块（空串 = 无相关记忆，不注入）。任务 → 委派 → 项目的链路取项目级；
// chat 级不属于任务运行上下文（chatRef=0 跳过）；只解析渗透确定性键子集
// （taskContextPrefKeys），Owner 设定面新键与 profile.notes 不进 planner 态势。
func (m *PersonalMemory) ResolveForTask(taskID int64) (string, error) {
	if m == nil || m.pg == nil {
		return "", nil
	}
	projectID := int64(0)
	if g, err := m.pg.DelegationByTask(taskID); err == nil && g != nil && g.ProjectID != nil {
		projectID = *g.ProjectID
	}
	parts := []string{}
	for _, key := range taskContextPrefKeys {
		if v, ok := m.ResolvePreference(key, 0, projectID); ok && strings.TrimSpace(v) != "" {
			parts = append(parts, key+"="+v)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	sort.Strings(parts)
	return "【Owner 偏好（宿主注入，只读）】" + strings.Join(parts, "；"), nil
}

// personalEffectivePrefSources 只读给出每个白名单键在无 chat/project 上下文时
// 的生效作用域（owner / task-hall；按 resolveOrder 后命中覆盖先命中，与
// ResolvePreference 同口径）。project 与 chat 级依赖具体上下文，此处不臆造，
// 由前端展示四级优先级规则。读失败按错误上抛，不在 UI 伪装成「未设置」。
func personalEffectivePrefSources(pg *db.DB) (map[string]string, error) {
	out := map[string]string{}
	for _, meta := range personalPrefCatalog {
		out[meta.Key] = ""
	}
	if pg == nil {
		return out, nil
	}
	for _, sc := range resolveOrder {
		if sc != ScopeOwner && sc != ScopeTaskHall {
			continue // 无上下文，跳过 project/chat
		}
		prefs, err := pg.ListPreferences(string(sc), 0)
		if err != nil {
			return nil, fmt.Errorf("读取 %s 级偏好失败: %w", sc, err)
		}
		for _, p := range prefs {
			if _, ok := out[p.PrefKey]; ok {
				out[p.PrefKey] = string(sc)
			}
		}
	}
	return out, nil
}
