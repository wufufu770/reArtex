package server

// 二轮审计 P0：`credentialRedact` 12 类形状确定性绕过回归（纯函数，零 DB）。
// 覆盖 JSON 引号键、全角冒号、占位符二次绕过、PEM 块、multipart 值独占行、
// 云 token 前缀、空用户名带密码 URL；并钉中文提醒零误杀与脱敏幂等。

import (
	"strings"
	"testing"
)

func TestCredentialRedactDeterministicBypassShapes(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"json_quoted_key", `{"password": "SuperSecret123!"}`, "SuperSecret123!"},
		{"json_prefixed_key", `{"db_password": "PrefixedSecret99!"}`, "PrefixedSecret99!"},
		{"json_prefixed_token", `{"user_token": "UserTokenSecret99!"}`, "UserTokenSecret99!"},
		{"json_compact_key", `{"api_key":"sk-proj-abcdefghijklmnopqrstuvwxyz"}`, "sk-proj-abcdefghijklmnopqrstuvwxyz"},
		{"fullwidth_colon", "token：FullWidthSecret99", "FullWidthSecret99"},
		{"placeholder_second_order", "password: [已脱敏凭据] mysecret", "mysecret"},
		{"pem_block", "-----BEGIN RSA PRIVATE KEY-----\n" +
			"MIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n" +
			"ABCDefgh+/123=\n" +
			"-----END RSA PRIVATE KEY-----\n", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"},
		{"pem_body_without_end", "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASC"},
		{"multipart_value_line", "--bnd\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\nMultiPartSecret123\r\n--bnd--\r\n", "MultiPartSecret123"},
		{"multipart_extra_header", "--bnd\r\nContent-Disposition: form-data; name=\"token\"\r\nContent-Type: text/plain\r\n\r\nAnotherMultipartSecret\r\n--bnd--\r\n", "AnotherMultipartSecret"},
		{"stripe_live", "sk_live_51HxYzAbCdEfGhIjKlMnOpQr", "sk_live_51HxYzAbCdEfGhIjKlMnOpQr"},
		{"stripe_test", "sk_test_51HxYzAbCdEfGhIjKlMnOpQr", "sk_test_51HxYzAbCdEfGhIjKlMnOpQr"},
		{"aws_secret_a3t", "A3T" + strings.Repeat("x", 37), "A3T" + strings.Repeat("x", 37)},
		{"redis_empty_user", "redis://:Red1sPass@127.0.0.1:6379/0", "Red1sPass"},
		{"amqp_empty_user", "amqp://:AmqpPass99@127.0.0.1:5672/", "AmqpPass99"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if hit := credentialHit(tc.input); hit == "" {
				t.Fatalf("形状未被识别: %q", tc.input)
			}
			out, shapes := credentialRedact("提醒：" + tc.input + " 请人工处理")
			if len(shapes) == 0 || !strings.Contains(out, credentialRedactionPlaceholder) {
				t.Fatalf("未占位脱敏: %q shapes=%v", out, shapes)
			}
			if strings.Contains(out, tc.secret) {
				t.Fatalf("凭据原文泄露: %q", out)
			}
			for _, name := range shapes {
				if strings.Contains(name, tc.secret) {
					t.Fatalf("审计形状名不得含原文: %q", name)
				}
			}
			again, againShapes := credentialRedact(out)
			if again != out || len(againShapes) != 0 {
				t.Fatalf("脱敏不幂等: %q -> %q shapes=%v", out, again, againShapes)
			}
		})
	}
}

func TestCredentialRedactChineseReminderNoFalsePositive(t *testing.T) {
	normal := []string{
		"任务阻塞：委派 #12 处于阻塞状态（等审批/等人工/环境失败）——需要 Owner 关注。",
		"发现 #7（SQL 注入）落库已超过 24 小时无人复核。",
		"渗透测试项目「星河科技」已超过 7 天无任务活动——确认是否暂停或收尾。",
		"任务「后台管理接口测试」已过截止时间仍未完成。",
		"每日 Brief：需你决策 2 条，可等待 1 条，草稿待审 1 条。",
		"提醒渠道：飞书。优先级策略：按严重度排序。报告语言：中文。",
		"密码已按要求填写完毕，请人工核对。",
		"注意：authorization：需人工复核后再放行。",
		"配置 x-api-key：由运维在受控环境填写。",
		"multipart 字段名 authorization_note 仅作备注，不含值。",
		"multipart 字段名 session_id_hint 仅作提示，不含值。",
	}
	for _, s := range normal {
		if hit := credentialHit(s); hit != "" {
			t.Fatalf("正常中文提醒误杀（%s）: %q", hit, s)
		}
		if out, shapes := credentialRedact(s); out != s || len(shapes) != 0 {
			t.Fatalf("正常中文提醒被改写: %q vs %q shapes=%v", out, s, shapes)
		}
		if ev := psSafeEvidence(s); ev != s {
			t.Fatalf("psSafeEvidence 误杀中文提醒: %q vs %q", ev, s)
		}
	}
}

// 占位符二次绕过同时覆盖 psSafeEvidence / criterion 出口。
func TestPSSafeEvidenceRedactsPlaceholderTail(t *testing.T) {
	in := "目标判定标准：password: [已脱敏凭据] mysecret 且复测通过"
	ev := psSafeEvidence(in)
	if strings.Contains(ev, "mysecret") || !strings.Contains(ev, credentialRedactionPlaceholder) {
		t.Fatalf("psSafeEvidence 未覆盖占位符后真实值: %q", ev)
	}
}
