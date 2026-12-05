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

// prefKeyWhitelist 是偏好键白名单（卡面三例起步；新键=代码评审后的增补，
// 不做运行期自由扩键——偏好面是冻结面，防「往记忆里塞任意语义」）。
var prefKeyWhitelist = map[string]bool{
	"report_language":       true, // 报告语言（如 zh/en）
	"retest_first_severity": true, // 该严重度及以上的发现必须先复测（如 critical）
	"notify_channel":        true, // 提醒投递渠道（J-04 消费）
}

// credentialRes 是凭据形状特征（命中即拒绝写入并记审计）。只认「像凭据的值」，
// 不做内容理解；误杀面用白名单键值形态控制（偏好值是枚举/短词，不该长得像密钥）。
var credentialRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:password|passwd|pwd|token|secret|api[_-]?key|access[_-]?key)\s*[=:]\s*\S+`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),                          // AWS access key id
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`),        // PEM 私钥
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`), // JWT 头两段
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),                // GitHub token
	regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`),                     // OpenAI 形态
	regexp.MustCompile(`xox[baprs]-[A-Za-z0-9-]{10,}`),              // Slack token
	regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._-]{20,}`),          // Bearer 头粘值
}

// credentialHit 返回命中的凭据特征片段（空串 = 未命中；片段截断防敏感值整段进日志）。
func credentialHit(value string) string {
	for _, re := range credentialRes {
		if m := re.FindString(value); m != "" {
			if len(m) > 60 {
				m = m[:60]
			}
			return m
		}
	}
	return ""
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
// chat 级不属于任务运行上下文（chatRef=0 跳过）；白名单键逐个解析、键序稳定。
func (m *PersonalMemory) ResolveForTask(taskID int64) (string, error) {
	if m == nil || m.pg == nil {
		return "", nil
	}
	projectID := int64(0)
	if g, err := m.pg.DelegationByTask(taskID); err == nil && g != nil && g.ProjectID != nil {
		projectID = *g.ProjectID
	}
	parts := []string{}
	for key := range prefKeyWhitelist {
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
