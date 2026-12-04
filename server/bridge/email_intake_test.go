package bridge

// D-14-W3 邮件入站通道离线单测（0.15.162）。
// 覆盖卡面：allowlist 内/外、主题有/无升级 ID、正文二词/其他、附件零处理、
// 无凭据 Connect 闸门。离线桩，不连真实邮箱。

import (
	"errors"
	"strings"
	"testing"
)

func emailTestConfig() EmailIntakeConfig {
	return EmailIntakeConfig{
		IMAPHost:       "imap.example.test",
		IMAPPort:       993,
		Username:       "ops@example.test",
		Password:       "pw",
		AllowedSenders: parseAllowlist("Admin <boss@example.test>,  oncall@example.test"),
	}
}

func TestEmailIntakeAllowlistGate(t *testing.T) {
	cfg := emailTestConfig()

	cmd, reason, ok := ParseEmail(cfg, "Boss <BOSS@example.test>", "[reartex-esc-31] 请裁决", "approve", nil)
	if !ok || reason != "" {
		t.Fatalf("allowlist 内应放行: ok=%v reason=%q", ok, reason)
	}
	if cmd.Channel != "email" || cmd.EscalationID != 31 || cmd.Action != "approve" || cmd.Sender != "boss@example.test" {
		t.Fatalf("指令绑定异常: %+v", cmd)
	}
	// allowlist 外发件人零处理（无论主题正文如何）。
	if _, reason, ok := ParseEmail(cfg, "intruder@evil.test", "[reartex-esc-31] approve", "approve", nil); ok || reason != "sender_not_allowed" {
		t.Fatalf("allowlist 外必须丢弃: ok=%v reason=%q", ok, reason)
	}
}

func TestEmailIntakeSubjectIDBinding(t *testing.T) {
	cfg := emailTestConfig()

	if _, reason, ok := ParseEmail(cfg, "oncall@example.test", "每周例会纪要", "approve", nil); ok || reason != "missing_escalation_id" {
		t.Fatalf("主题无升级 ID 必须丢弃: ok=%v reason=%q", ok, reason)
	}
	// ID 在主题正文中（非 brackets 也可），正文两词决定动作。
	cmd, _, ok := ParseEmail(cfg, "oncall@example.test", "Re: 线上事件 reartex-esc-402", "reject", nil)
	if !ok || cmd.EscalationID != 402 || cmd.Action != "reject" {
		t.Fatalf("主题 ID 绑定异常: ok=%v cmd=%+v", ok, cmd)
	}
}

func TestEmailIntakeBodyActionWhitelist(t *testing.T) {
	cfg := emailTestConfig()

	if _, reason, ok := ParseEmail(cfg, "oncall@example.test", "[reartex-esc-9] 裁决", "请尽快批准处理 restart 逻辑", nil); ok || reason != "action_not_allowed" {
		t.Fatalf("白名单外正文必须丢弃: ok=%v reason=%q", ok, reason)
	}
	// 正文只有两个合法词之一才放行（精确字段匹配，大小写敏感）。
	if _, _, ok := ParseEmail(cfg, "oncall@example.test", "[reartex-esc-9]", "Approve", nil); ok {
		t.Fatal("大小写不精确匹配不得放行")
	}
	if _, _, ok := ParseEmail(cfg, "oncall@example.test", "[reartex-esc-9]", "approved", nil); ok {
		t.Fatal("派生词不得放行")
	}
}

func TestEmailIntakeAttachmentsIgnored(t *testing.T) {
	cfg := emailTestConfig()

	atts := []string{"payload.zip", "invoice.pdf", "resume.docm"}
	cmd, _, ok := ParseEmail(cfg, "oncall@example.test", "[reartex-esc-55] 裁决", "approve", atts)
	if !ok || cmd.EscalationID != 55 {
		t.Fatalf("附件存在且指令合法时应照常解析: ok=%v cmd=%+v", ok, cmd)
	}
	// InboundCommand 白名单语义：任何附件内容/文件名都不可能进入指令。
	for _, part := range []string{cmd.Channel, cmd.Sender, cmd.Action, cmd.Actor} {
		if strings.Contains(part, ".zip") || strings.Contains(part, ".pdf") || strings.Contains(part, ".docm") {
			t.Fatalf("附件痕迹进入指令: %+v", cmd)
		}
	}
	// 附件 + 白名单外发件人：仍然零处理直接拒（附件不改变裁决序）。
	if _, reason, ok := ParseEmail(cfg, "evil@evil.test", "[reartex-esc-55]", "approve", atts); ok || reason != "sender_not_allowed" {
		t.Fatalf("附件不得绕过 allowlist: ok=%v reason=%q", ok, reason)
	}
}

func TestEmailIntakeConnectGate(t *testing.T) {
	if err := (EmailIntakeConfig{}).Connect(); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("无凭据必须 ErrNoCredentials: %v", err)
	}
	if err := emailTestConfig().Connect(); err != nil {
		t.Fatalf("凭据齐备应放行装配点: %v", err)
	}
	// allowlist 未配置 = 通道形同虚设，ParseEmail 直接全部拒绝（零处理）。
	cfg := emailTestConfig()
	cfg.AllowedSenders = nil
	if _, reason, ok := ParseEmail(cfg, "oncall@example.test", "[reartex-esc-1]", "approve", nil); ok || reason != "sender_not_allowed" {
		t.Fatalf("allowlist 未配置必须全部丢弃: ok=%v reason=%q", ok, reason)
	}
}
