package bridge

// 邮件入站通道（D-14-W3，0.15.162）。
//
// 零端口纪律：本机定时向邮箱服务商拉取（出站），不监听不开洞；外发复用
// notify/email.go 既有语义（本文件不触碰）。凭据注入（人工决策 #4）：env
// `ARTEX_BRIDGE_EMAIL_*` 或同名 `*_FILE` secret 文件（_FILE 优先）。
//
// 卡面安全要求：
//   - allowlist 是配置非代码常量（env/_FILE 注入）；
//   - allowlist 外发件人零处理；
//   - 主题无升级单引用（reartex-esc-N）丢弃（附丢弃原因供审计）；
//   - 正文只解析 approve/reject 两词，其余一律忽略；
//   - 附件零处理：只接收文件名列表用于跳过判断，绝不下载/解包（附件是攻击面）。
//
// 真实连通性不做（无凭据/离线桩）：Connect 仅作凭据闸门，IMAP 拉取泵由
// 装配点在凭据就绪后接入，消费本文件 ParseEmail→Dispatcher.Dispatch 管道。

import (
	"strconv"
	"strings"
)

// EmailIntakeConfig 是邮件拉取通道配置（凭据 + allowlist，全部来自配置）。
type EmailIntakeConfig struct {
	IMAPHost       string
	IMAPPort       int
	Username       string
	Password       string
	AllowedSenders []string // 归一化小写邮箱地址列表
}

// LoadEmailIntakeConfig 读配置：env `ARTEX_BRIDGE_EMAIL_*` 或同名 `_FILE`
// 文件（_FILE 优先）。allowlist 支持逗号/换行分隔，逐项去空白并归一化小写。
func LoadEmailIntakeConfig() EmailIntakeConfig {
	cfg := EmailIntakeConfig{
		IMAPHost: readSecret("ARTEX_BRIDGE_EMAIL_IMAP_HOST"),
		Username: readSecret("ARTEX_BRIDGE_EMAIL_USERNAME"),
		Password: readSecret("ARTEX_BRIDGE_EMAIL_PASSWORD"),
	}
	if p := readSecret("ARTEX_BRIDGE_EMAIL_IMAP_PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n < 65536 {
			cfg.IMAPPort = n
		}
	}
	cfg.AllowedSenders = parseAllowlist(readSecret("ARTEX_BRIDGE_EMAIL_ALLOWLIST"))
	return cfg
}

// parseAllowlist 把逗号/换行分隔的配置文本归一化为小写地址集合（保持去重）。
func parseAllowlist(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
	seen := map[string]bool{}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		addr := normalizeEmail(f)
		if addr == "" || seen[addr] {
			continue
		}
		seen[addr] = true
		out = append(out, addr)
	}
	return out
}

// normalizeEmail 提取 bare address（支持 `"Name" <a@b.c>` 形态）并归一化小写。
func normalizeEmail(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "<"); i >= 0 {
		if j := strings.Index(s[i:], ">"); j > 0 {
			s = s[i+1 : i+j]
		}
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// CredsReady 报告拉取凭据是否齐备。
func (c EmailIntakeConfig) CredsReady() bool {
	return c.IMAPHost != "" && c.IMAPPort > 0 && c.Username != "" && c.Password != ""
}

// Connect 是凭据闸门：无凭据返回 ErrNoCredentials（通道禁用）；凭据齐备时
// 返回 nil 表示装配点可以启动 IMAP 拉取泵（泵本身由装配点接线，见文件头）。
func (c EmailIntakeConfig) Connect() error {
	if !c.CredsReady() {
		return ErrNoCredentials
	}
	return nil
}

// ParseEmail 解析一封入站邮件。校验序即丢弃序（卡面要求）：
// 通道凭据 → 发件人 allowlist → 主题升级单引用 → 正文二词动作。
// ok=false 时 reason 给出丢弃原因（供装配点落 bridge.rejected 审计）；
// attachments 只收文件名，零处理。
func ParseEmail(cfg EmailIntakeConfig, from, subject, body string, attachments []string) (InboundCommand, string, bool) {
	if !cfg.CredsReady() {
		return InboundCommand{}, "no_credentials", false
	}
	addr := normalizeEmail(from)
	if addr == "" || !senderAllowed(cfg.AllowedSenders, addr) {
		return InboundCommand{}, "sender_not_allowed", false
	}
	m := escRe.FindStringSubmatch(subject)
	if m == nil {
		return InboundCommand{}, "missing_escalation_id", false
	}
	action, ok := parseActionWord(body)
	if !ok {
		return InboundCommand{}, "action_not_allowed", false
	}
	id := int64(0)
	for _, c := range []byte(m[1]) {
		id = id*10 + int64(c-'0')
	}
	_ = attachments // 附件零处理：文件名不参与任何语义，内容绝不下载。
	return InboundCommand{Channel: "email", Sender: addr, EscalationID: id, Action: action, Actor: addr}, "", true
}

// senderAllowed 复用 bridge.go 的精确匹配（W1 口径：非空才可能命中），
// 邮件通道额外在调用前做 allowlist 语义从严（不子串/不通配，见 ParseEmail）。
