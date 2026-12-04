package agent

import (
	"os"
	"strings"
	"testing"
)

// finding_gate 质量门单测：确定性规则面钉死（词表/正则改一处这里就红）。
// E-01（0.15.169）升级为 FindingGateResult（码/因/建议），阈值/词表常量单源
// 供 E-08 教义装配引用；两条裁决差异（source_only / no_interaction 不移植）
// 由「合法上报零误伤」用例反向钉死。

func TestCheckFindingGateRejectsShortEvidence(t *testing.T) {
	// R1 边界：19 rune 拒 / 20 rune 放行（中文一字算一字，rune 计）。
	nineteen := strings.Repeat("证", 19)
	twenty := strings.Repeat("证", 20)
	if r := CheckFindingGate(nineteen, "SQL注入", "可读取他人数据", "sqli"); r.Pass {
		t.Fatal("19 rune 证据应被拒绝")
	} else if r.Code != "evidence_too_short" {
		t.Fatalf("原因码应为 evidence_too_short: %q", r.Code)
	}
	if r := CheckFindingGate(twenty, "SQL注入", "可读取他人数据", "sqli"); !r.Pass {
		t.Fatalf("20 rune 证据应放行: %+v", r)
	}
	for _, ev := range []string{"", "   ", "\n\t"} {
		if r := CheckFindingGate(ev, "SQL注入", "可读取他人数据", "sqli"); r.Pass || r.Code != "evidence_too_short" {
			t.Fatalf("空白证据应被拒绝（evidence=%q）", ev)
		}
	}
}

func TestCheckFindingGateRejectsSelfRefutingSummary(t *testing.T) {
	// R2 自否 + R3 自认未验证，summary 命中即拒——无论 evidence 多扎实。
	for _, s := range []string{
		"这不是一个漏洞，只是配置提示",
		"疑似 XSS（false positive 排除后未确认）",
		"注入面存在（未验证）",
		"该参数疑似可注入，待验证",
		"IDOR 候选（存疑）",
		"无法复现原始 PoC",
	} {
		if r := CheckFindingGate("GET /api?id=1 HTTP/1.1\n200 OK 完整响应证据在案", "注入", s, "sqli"); r.Pass || r.Code != "self_negation" {
			t.Fatalf("自否/未验证 summary 应被拒绝：%q got=%+v", s, r)
		}
	}
}

func TestCheckFindingGateAllowsLegitFindings(t *testing.T) {
	// 合法上报零误伤：已验证结论 + 扎实证据；evidence 引用上下文里的自否词不误伤。
	if r := CheckFindingGate("GET /api/user?id=1' OR '1'='1 HTTP/1.1\n200 OK，返回他人数据\n复测第 2 次独立触发成功",
		"商城-/api/user/query-SQL注入", "SQL 注入可读取他人敏感数据（已独立复现）", "sqli"); !r.Pass {
		t.Fatalf("合法上报不应被拒: %+v", r)
	}
	// evidence 含「目标回复不存在漏洞」等上下文引用不误伤（R2/R3 不查 evidence）。
	if r := CheckFindingGate("响应与 WAF 回复：目标声称未发现漏洞（false positive 说法来自目标方），实际已触发",
		"OA-列表接口-越权导出", "未授权访问可导出用户列表", "idor"); !r.Pass {
		t.Fatalf("evidence 引用上下文自否词不应误伤: %+v", r)
	}
	// TCP 类非 HTTP 漏洞（无流量绑定）合法通过——卡面 no_interaction 不移植的验证。
	if r := CheckFindingGate("redis-cli -h x PING 返回 PONG，CONFIG SET dir 写入成功，命令输出已存档",
		"缓存-Redis-未授权访问", "Redis 未授权访问可写计划任务", "redis"); !r.Pass {
		t.Fatalf("TCP 类合法上报不应被拒: %+v", r)
	}
	// 小程序反编译凭据泄露合法通过——卡面 source_only 不移植的验证；且无 HTTP
	// 交互时 exploit_not_proven 不触发（硬编码类门的前置是 hasHTTP）。
	if r := CheckFindingGate("wxapkg 反编译产物 app.js 第 42 行发现 appsecret，使用该 key 调用 API 签名成功",
		"小程序-appsecret-硬编码泄露", "小程序 appsecret 硬编码泄露", "hardcoded_credential"); !r.Pass {
		t.Fatalf("反编译产物凭据泄露不应被拒: %+v", r)
	}
}

func TestCheckFindingGateExploitNotProven(t *testing.T) {
	// R4：硬编码类 + 有 HTTP 交互 + 只有「密钥存在」→ 拒（密钥存在≠密钥可用）。
	r := CheckFindingGate("GET /backup/config.php HTTP/1.1 200\n响应体含 AWS_ACCESS_KEY_ID=AKIA...\n已下载配置文件",
		"云存储-配置文件-凭据泄露", "配置文件泄露云密钥", "hardcoded_credential")
	if r.Pass || r.Code != "exploit_not_proven" {
		t.Fatalf("只有密钥存在的 HTTP 证据应拒: %+v", r)
	}
	// 同类但有利用证据（伪造签名被服务端接受）→ 放行。
	r = CheckFindingGate("使用泄漏的 appsecret 伪造签名调用 /api/order，HTTP/1.1 200 返回他人订单数据，服务端接受请求",
		"云存储-配置文件-凭据泄露", "配置文件泄露云密钥并可接管订单", "hardcoded_credential")
	if !r.Pass {
		t.Fatalf("有利用证据的硬编码类应放行: %+v", r)
	}
	// 非 HTTP 证据（纯反编译）同类不触发 R4——小程序裁决回归。
	r = CheckFindingGate("wxapkg 反编译产物 strings.xml 内嵌 SMTP 密码，长度 16 位已确认非占位符",
		"小程序-SMTP配置-硬编码密码", "小程序硬编码 SMTP 密码泄露", "hardcoded_credential")
	if !r.Pass {
		t.Fatalf("无 HTTP 交互的硬编码类不应触发 R4: %+v", r)
	}
	// 非硬编码类即使有 HTTP 交互也不触发 R4。
	r = CheckFindingGate("GET /api/user?id=1 HTTP/1.1 200 返回他人数据", "OA-用户接口-越权", "IDOR 可读他人订单", "idor")
	if !r.Pass {
		t.Fatalf("非硬编码类不应触发 R4: %+v", r)
	}
}

func TestCheckFindingAuthority(t *testing.T) {
	// 越权类（vulnclass/name 命中）缺身份声明 → 硬拦。
	r := CheckFindingAuthority("idor", "OA-订单接口-越权查询", "GET /api/order/123 HTTP/1.1 200 返回他人订单")
	if r.Pass || r.Code != "authority_identity_missing" {
		t.Fatalf("越权类缺身份声明应拒: %+v", r)
	}
	// 声明身份后放行。
	r = CheckFindingAuthority("idor", "OA-订单接口-越权查询", "执行身份：普通用户 user_b（任务测试账号）\nGET /api/order/123 HTTP/1.1 200 返回他人订单")
	if !r.Pass {
		t.Fatalf("已声明身份的越权上报应放行: %+v", r)
	}
	// 非越权类不触发（summary 提未授权不算——触发面只在 vulnclass+name）。
	r = CheckFindingAuthority("sqli", "商城-搜索接口-SQL注入", "注入点位于未授权可访问的公开接口，sqlmap 确认可注入")
	if !r.Pass {
		t.Fatalf("非越权类不应触发权限门: %+v", r)
	}
}

func TestCheckFindingName(t *testing.T) {
	// 三段式正例。
	if r := CheckFindingName("OA系统-/api/user/query-越权查询"); !r.Pass {
		t.Fatalf("三段式正例不应被拒: %+v", r)
	}
	// 缺段。
	if r := CheckFindingName("越权查询漏洞"); r.Pass || r.Code != "name_invalid" {
		t.Fatalf("非三段式应给 name_invalid: %+v", r)
	}
	// 等级字样。
	if r := CheckFindingName("OA系统-/api/user-高危越权"); r.Pass || r.Code != "name_invalid" {
		t.Fatalf("等级字样应被拒: %+v", r)
	}
	// 超长。
	if r := CheckFindingName(strings.Repeat("长", 61) + "-x-y"); r.Pass || r.Code != "name_invalid" {
		t.Fatalf("超长名称应被拒: %+v", r)
	}
	// 命名门默认只告警不拦截（FindingNameGateBlocking=false）——接线在 tools.go
	// 的成功返回里追加 [naming] 前缀，不在门本身拦。
	if FindingNameGateBlocking {
		t.Fatal("命名门默认必须只告警（Blocking=false）")
	}
}

func TestFindingGateWiredIntoAddFinding(t *testing.T) {
	// 钉死接线：addFinding 的 Run 里必须调用 CheckFindingGate 与 CheckFindingAuthority
	// （删接线此测试红）。
	src, err := os.ReadFile("tools.go")
	if err != nil {
		t.Fatalf("读源码失败: %v", err)
	}
	if !strings.Contains(string(src), "CheckFindingGate(a.Evidence, a.Name, a.Summary, a.VulnClass)") {
		t.Fatal("addFinding 必须调用 CheckFindingGate(a.Evidence, a.Name, a.Summary, a.VulnClass)——接线被移除")
	}
	if !strings.Contains(string(src), "CheckFindingAuthority(a.VulnClass, a.Name, a.Evidence)") {
		t.Fatal("addFinding 必须调用 CheckFindingAuthority——E-01 权限门接线被移除")
	}
}

func TestGateConstantsSingleSource(t *testing.T) {
	// E-08 教义装配引用同一常量：阈值钉死在本文件，防止两处漂移。
	if MinFindingEvidenceRunes != 20 {
		t.Fatalf("MinFindingEvidenceRunes 应为 20: %d", MinFindingEvidenceRunes)
	}
}
