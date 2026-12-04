// E-07（0.15.176）对抗性自检：换条件重验——已通过 oracle 的 finding 在一组确定性
// 变体下仍能复现才算真漏洞。变体矩阵单源定义于此，由常量生成，不由 LLM 现场编。
//
// 变体只做确定性变换，不改目标、不改 token（同一把 token 打到底——变体判的是
// 「同一利用在不同条件下还成立吗」，不是新一轮发现）。
//
// 差异留档（卡面 vs 本仓）：
//   - 「换客户端」只换应用层指纹（UA），**不换 transport Client**——受守卫客户端
//     是 egress/ActionGate 策略边界，换客户端库等于绕过守卫，纪律不允许；
//   - 「换身份」= 剥离 URL 内嵌凭据的未认证形态重放。本仓没有任务级测试身份
//     注入面（不伪造真实用户凭据是卡面自己的红线），oracle 探针本身也不携带
//     会话态——身份变体针对的是「利用依赖 URL 内嵌凭据」的假漏洞类；
//   - 「换参数顺序」= 查询参数逆序重排 + 等价编码重建（单参数目标无顺序可言，
//     原样跳过）。
//
// 成本控制：high/critical 全量三组，medium/low 只跑 identity（VariantsForSeverity）；
// 变体失败最多重跑 1 次（排除网络抖动），重跑仍败即定论，绝不无限重试。
package agent

import (
	"context"
	"fmt"
	"net/url"
)

// adversarialClientUA 客户端指纹变体用的 UA（与探针默认的无 UA/Go UA 相异）。
const adversarialClientUA = "curl/8.9.1"

// AdversarialVariant 是单组变体的定义。
type AdversarialVariant struct {
	Name   string                          // "identity" | "param_order" | "client"
	Label  string                          // 给人看的说明
	Mutate func(p OracleProbe) OracleProbe // 对探针做确定性变换（不改目标主机/路径/token）
}

var adversarialMatrix = []AdversarialVariant{
	{Name: "identity", Label: "换身份：剥离 URL 内嵌凭据的未认证形态重放", Mutate: mutateIdentity},
	{Name: "param_order", Label: "换参数顺序：查询参数逆序重排+等价编码重建", Mutate: mutateParamOrder},
	{Name: "client", Label: "换客户端：curl UA 指纹重放（transport 不换，守卫边界）", Mutate: mutateClient},
}

// VariantsForSeverity 成本门：high/critical 全量，其余只跑 identity。
func VariantsForSeverity(severity string) []AdversarialVariant {
	if severity == "high" || severity == "critical" {
		return adversarialMatrix
	}
	return adversarialMatrix[:1]
}

// mutateIdentity 剥 URL userinfo（Go 客户端会把它转成 Basic 认证头——剥掉后
// 「靠内嵌凭据才成立」的利用即现形）。
func mutateIdentity(p OracleProbe) OracleProbe {
	if u, err := url.Parse(p.TargetURL); err == nil && u.User != nil {
		u.User = nil
		p.TargetURL = u.String()
	}
	return p
}

// mutateParamOrder 参数序变体：置降序重建标记（probeGet 在注入载荷后按参数名
// 降序重建查询串——默认 Encode 恒升序，靠「固定参数序才成立」的假漏洞现形）。
// URL 无其他参数时跳过（攻击参数自己是唯一参数，无顺序可换）。
func mutateParamOrder(p OracleProbe) OracleProbe {
	if u, err := url.Parse(p.TargetURL); err == nil && len(u.Query()) == 0 {
		return p
	}
	p.SortQueryDesc = true
	return p
}

// mutateClient 换 UA 指纹（transport Client 不动——守卫边界，头注留档）。
func mutateClient(p OracleProbe) OracleProbe {
	p.Headers = map[string]string{"User-Agent": adversarialClientUA}
	return p
}

// VariantOutcome 是单变体一行结论。
type VariantOutcome struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Passed    bool   `json:"passed"`
	Detail    string `json:"detail"`
	ElapsedMs int64  `json:"elapsed_ms"`
}

// AdversarialResult 是自检总结论：全部变体通过才算通过。
type AdversarialResult struct {
	FindingID int64            `json:"finding_id"`
	Passed    bool             `json:"passed"`
	Variants  []VariantOutcome `json:"variants"`
}

// RunAdversarialSelfCheck 对 finding 跑全部变体（base 是 E-02 已通过的探针：
// 同一 token、同一目标、同一守卫客户端）。每组变体复用 RunFindingOracle——
// 同一 token 生成器、同一机械断言、baseline 语义内建（effect_pre_existed 为真
// 不判通过）。变体失败最多重跑 1 次（抖动排除），仍败即定论。
func RunAdversarialSelfCheck(ctx context.Context, base OracleProbe, variants []AdversarialVariant) (AdversarialResult, error) {
	res := AdversarialResult{FindingID: base.FindingID, Passed: true}
	for _, v := range variants {
		vp := v.Mutate(base)
		vp.Timeout = base.Timeout
		vp.SleepSeconds = base.SleepSeconds
		out, err := RunFindingOracle(ctx, vp)
		if err != nil {
			return res, fmt.Errorf("变体 %s 执行失败: %w", v.Name, err)
		}
		passed, detail := variantPassed(out), out.Detail
		if !passed {
			// 抖动重跑：最多 1 次，仍败即定论（卡面成本控制）。
			out2, err2 := RunFindingOracle(ctx, vp)
			if err2 != nil {
				detail = out.Detail + "；重跑失败: " + err2.Error()
			} else {
				passed = variantPassed(out2)
				detail = out2.Detail + "（重跑定论）"
			}
		}
		res.Variants = append(res.Variants, VariantOutcome{
			Name: v.Name, Label: v.Label, Passed: passed, Detail: detail, ElapsedMs: out.ElapsedMs,
		})
		if !passed {
			res.Passed = false
		}
	}
	return res, nil
}

// variantPassed 机械断言通过且非「效果预存」——baseline 已有同类效果说明探针
// 打中的是目标常态而非本次利用（卡面：effect_pre_existed 不判通过）。
func variantPassed(out OracleResult) bool {
	return out.Verdict == OraclePass && !out.EffectPreExisted
}
