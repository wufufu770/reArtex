package sodpolicy

// C-MSG-1（0.18.120）：模型面拒绝文案的结构化模板。
//
// 原则：拒绝必须说清「哪条规则、命中了什么、判定面是什么、怎么继续」。
// 只说「被拦截」会让渗透 agent 把平台策略当成目标站的 WAF 去绕过（换编码、
// 拆命令、重试）——既徒劳（拦的是动作类别）又错误（这是策略裁决）。

import "fmt"

// BaselineBlockMessage 是锁定基线拒绝的模型面文案。
func BaselineBlockMessage(v BaselineVerdict) string {
	hit := v.Hit
	if v.SegmentIndex > 0 {
		hit = fmt.Sprintf("%s（命令段 %d：%s）", v.Hit, v.SegmentIndex, v.Segment)
	}
	rule := "锁定基线·破坏动作"
	if v.Reason == ReasonPlatformBaseline {
		rule = "锁定基线·平台自身配置"
	}
	return "【ARTEX 平台管控·非目标防御】本次调用被平台拦截。\n" +
		"规则：" + rule + "\n" +
		"命中：" + hit + "\n" +
		"判定面：命令字符串预筛，不是按执行结果判定；只读查询也可能命中。\n" +
		"继续方式：改用非破坏手段（查询代替删除 / 只读副本 / --dry-run）。\n" +
		"若你只是在搜索或展示该字符串：改用文件输入或转义形态，不要把危险词放进命令行。"
}

// MergedGateBlockMessage 是合并闸拒绝的模型面文案。
// 首行保持 `[SoD] 拒绝执行：reason_code=<code>`（升级计数从这个形态抠码），
// note 原样保留（其中可能含「目标 "X" 不在本任务的授权范围内」的被钉句子）。
func MergedGateBlockMessage(reasonCode, note, toolName string) string {
	if note == "" {
		note = "未提供判定说明"
	}
	return fmt.Sprintf("[SoD] 拒绝执行：reason_code=%s\n工具：%s\n判定：%s\n判定面：平台确定性分类 + 审计复核，不是目标防御；字符串分类可能把只读复合命令判重。\n继续方式：换只读方式或收窄目标；若确信在授权范围内，补充目标证据后重试。",
		reasonCode, toolName, note)
}
