package agent

import (
	"fmt"
	"strings"
)

// E-08（0.15.173）教义装配生成：门规则（E-01 的阈值/词表）与教给 agent 的教义
// 文档不再各写一份——静态 md 只留锚点占位，装配点由本文件从 Go 常量单源生成注入。
// 改一条门规则，教义自动跟随，杜绝「改一处、漂移两处」。
//
// 装配纪律（fail-closed）：
//   - 静态 md 缺任一锚点 → 装配失败返回错误，绝不静默出半份教义；
//   - 装配后仍有 "{{装配生成:" 残留 → 同样失败（未知锚点=文档被改坏）；
//   - 规则字面只允许出现在 Go 常量派生的段落里，静态模板不含任何数字/词表字面。
//
// 硬门与软建议分开装配：锚点名区分「质量门」（硬门，违反=上报被拒）与「命名」
// （软建议，只告警），避免软建议被误读成硬门。

// 锚点常量：静态 md 里只出现这些锚点，不出现规则字面。锚点名即装配点的语义。
const (
	// findingGateAnchor 质量门要点（硬门）：证据长度、自否、硬编码类利用证据三条。
	findingGateAnchor = "{{装配生成:质量门要点}}"
	// namingDoctrineAnchor 命名模板与示例（软建议）。
	namingDoctrineAnchor = "{{装配生成:命名模板与示例}}"
	// retestDoctrineAnchor 复测工具分工（先 baseline 再探针，E-02/E-05 口径）。
	retestDoctrineAnchor = "{{装配生成:复测工具分工}}"
	// authorityDoctrineAnchor 权限门要点（硬门）：越权类须声明执行身份。
	authorityDoctrineAnchor = "{{装配生成:权限门要点}}"
)

// gateTeachingSegment 从 E-01 的门常量派生质量门教义段——改门规则这里自动跟随。
func gateTeachingSegment() string {
	return fmt.Sprintf(
		"上报 finding 前必须满足硬门（违反会被 report_finding 当场拒绝）："+
			"证据不少于 %d 字符（rune 计，中文一字算一字）；"+
			"summary 不得含自我否定或自认未验证表述（不是漏洞/未验证/待确认——那是 fact 不是 finding）；"+
			"硬编码/凭据类漏洞在有 HTTP 交互证据时必须同时给出利用证据"+
			"（用密钥实际构造一次被服务端接受的伪造请求：伪造/签名成功/服务端接受/业务数据返回）——"+
			"密钥存在≠密钥可用。未触发/未验证的线索改用 record_fact 落为事实交规划者。",
		MinFindingEvidenceRunes)
}

// authorityTeachingSegment 从权限门词表派生（硬门）。
func authorityTeachingSegment() string {
	return "越权/未授权类（IDOR、越权访问、权限绕过等）上报必须在 evidence 首行声明执行身份" +
		"（如「执行身份：普通用户 user_b（任务测试账号）」）——越权结论离不开「谁对谁」，" +
		"缺身份声明的越权上报无法独立复核，会被当场拒绝；声明与证据矛盾的判定交独立复测与人工。"
}

// namingTeachingSegment 从命名门常量派生（软建议，默认只告警不拦截）。
func namingTeachingSegment() string {
	return fmt.Sprintf("漏洞命名建议按三段式「{系统}-{接口路径或说明}-{漏洞类型}」，"+
		"长度不超过 %d 字符，标题不带等级字样（评级是系统按证据裁决的，标题自带等级会被退回建议）。"+
		"示例：OA系统-/api/user/query-越权查询。命名不影响上报真实性，只影响可读性。",
		maxFindingNameRunes)
}

// retestToolOrderSegment 复测工具分工句（E-05 队列的执行顺序说明）。
func retestToolOrderSegment() string {
	return "独立复测先跑 baseline（去掉攻击载荷打一次目标），再跑探针；" +
		"baseline 已存在同类效果（effect_pre_existed）不判通过。程序化 oracle 只覆盖 " +
		"RCE/XSS/SSRF 三类且用本次唯一 token 机械断言，其余类别交 retester 会话复测。"
}

// AssembleFindingDoctrine 把静态 md 里的锚点替换为生成段落。锚点缺失或装配后仍有
// 装配标记残留都返回错误（fail-closed：静态 md 被人改坏锚点时装配失败、不静默出
// 半份教义）。
func AssembleFindingDoctrine(static string) (string, error) {
	out := static
	// 按锚点长度降序替换，防短锚点是长锚点前缀时误替换。
	type seg struct {
		anchor string
		text   string
	}
	segs := []seg{
		{findingGateAnchor, gateTeachingSegment()},
		{authorityDoctrineAnchor, authorityTeachingSegment()},
		{namingDoctrineAnchor, namingTeachingSegment()},
		{retestDoctrineAnchor, retestToolOrderSegment()},
	}
	for _, s := range segs {
		if !strings.Contains(out, s.anchor) {
			return "", fmt.Errorf("教义装配失败：静态文档缺少锚点 %s", s.anchor)
		}
		out = strings.Replace(out, s.anchor, s.text, 1)
	}
	if strings.Contains(out, "{{装配生成:") {
		return "", fmt.Errorf("教义装配失败：仍有未替换的装配锚点残留")
	}
	return out, nil
}
