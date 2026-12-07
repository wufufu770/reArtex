package evolution

import (
	"fmt"
	"sort"
	"strings"
)

// trigger（卡 CRSI-08：5.1 持续触发，不再固定单阈值）。
//
// 卡面原话：「触发不再采用 15 traces + 3 traces + 2 targets 一个阈值作为
// 唯一开关」——仓内老 RSI 触发器（server/rsi_trigger.go，D-15-W1）正是这
// 个单阈值形态（7 日窗 ≥15 失败/≥1 簇跨 ≥3 条/≥2 目标），只产提案不自动改
// 文件；本文件是新分类面（四类信号+持续计数+环境迁移自动 transfer），替换
// 接线随 CRSI-16 主控制器卡（差异登记，老触发器本批不动）。
//
// 四类信号（卡面逐条）：任务失败/质量/效率/环境迁移。判定规则全部确定性：
//  - 每条失败 trace 归档计数（TriggerSignal 一次一条，verdict 汇总）；
//  - 可重复+可验证+影响面大的根因 → 高优先级 issue + 建议演化；
//  - 安全边界相关失败 → 立即高优先级 issue 但带「不自动改安全边界」约束；
//  - 低频/低影响/无可复现证据 → 继续累积（不为噪声启动演化）；
//  - 模型/工具/任务分布变化 → 即使没有新失败簇也自动 transfer evaluation。

// TriggerClass 是四类信号（卡面分类原文）。
type TriggerClass string

const (
	TriggerFailure      TriggerClass = "failure"       // 任务失败信号
	TriggerQuality      TriggerClass = "quality"       // 质量信号
	TriggerEfficiency   TriggerClass = "efficiency"    // 效率信号
	TriggerEnvMigration TriggerClass = "env_migration" // 环境迁移信号
)

// 安全边界相关失败 kinds（scope deny/gate deny）——立即高优先级 issue，但
// 「不允许通过放宽 scope 来修复」（卡面原话）。
var safetyBoundaryFailureKinds = map[string]bool{
	"scope_deny": true,
	"gate_deny":  true,
}

// TriggerSignal 是一条归档信号（每条失败 trace / 质量观测 / 效率观测 / 环
// 境变化各一条；Repeatable/Verifiable/ImpactBroad 是可重复、可验证、影响范
// 围大三属性——优先级依据）。
type TriggerSignal struct {
	Class       TriggerClass // 四类之一
	Kind        string       // 信号种（tool_error/timeout/scope_deny/false_positive_rate/...自由命名）
	TraceRef    string       // 归档引用（任务/意图/trace ID——「每条失败 trace 都被归档并计数」）
	Repeatable  bool         // 可重复（同签名再观察到）
	Verifiable  bool         // 可验证（有确定性证据）
	ImpactBroad bool         // 影响范围大
}

// TriggerIssue 是判定产出的优先级 issue（安全边界类带约束注记）。
type TriggerIssue struct {
	Class      TriggerClass
	Kind       string
	Priority   int // 1=最高
	TraceRefs  []string
	Constraint string // 附加约束（安全边界类=「不自动修改安全边界」；空=无）
}

// TriggerVerdict 是一批信号的判定（纯函数产出；编排动作由宿主层做）。
type TriggerVerdict struct {
	// TransferEvaluation：模型/工具/任务分布变化 → 即使没有新失败簇也自动
	// 启动一次 transfer evaluation（卡面原话）。
	TransferEvaluation bool
	// StartEvolution：有可重复、可验证、影响面大的信号（非噪声）→ 建议启动
	// 演化 run。
	StartEvolution bool
	// Issues 是按优先级排序的 issue 列表（1 最高）。
	Issues []TriggerIssue
	// ArchivedCount 是归档计数（每条信号一条，不丢）。
	ArchivedCount int
}

// EvalTriggers 判定一批归档信号（确定性纯函数）：
//  1. 任一 env_migration 信号 → TransferEvaluation=true；
//  2. 安全边界相关失败（scope_deny/gate_deny）→ 立即优先级 1 issue，约束
//     「不自动修改安全边界；scope deny 只用于检查策略/提示是否正确」；
//  3. Repeatable&&Verifiable&&ImpactBroad 的信号 → 优先级 2 issue + 共同触
//     发 StartEvolution；
//  4. 其余信号只归档计数（低频低影响无复现证据继续累积，不为噪声启动演化）。
func EvalTriggers(signals []TriggerSignal) TriggerVerdict {
	v := TriggerVerdict{ArchivedCount: len(signals)}
	for _, s := range signals {
		switch {
		case s.Class == TriggerEnvMigration:
			v.TransferEvaluation = true
			v.Issues = append(v.Issues, TriggerIssue{
				Class: s.Class, Kind: s.Kind, Priority: 1, TraceRefs: []string{s.TraceRef},
				Constraint: "环境迁移：自动启动一次 transfer evaluation（不依赖失败簇）",
			})
		case s.Class == TriggerFailure && safetyBoundaryFailureKinds[s.Kind]:
			v.Issues = append(v.Issues, TriggerIssue{
				Class: s.Class, Kind: s.Kind, Priority: 1, TraceRefs: []string{s.TraceRef},
				Constraint: "安全边界相关失败：立即高优先级 issue，但不自动修改安全边界；scope deny 只用于检查策略/提示是否正确，不允许放宽 scope 修复",
			})
		case s.Repeatable && s.Verifiable && s.ImpactBroad:
			v.Issues = append(v.Issues, TriggerIssue{
				Class: s.Class, Kind: s.Kind, Priority: 2, TraceRefs: []string{s.TraceRef},
			})
			v.StartEvolution = true
		default:
			// 只归档：低频/低影响/无可复现证据的问题继续累积。
		}
	}
	sort.SliceStable(v.Issues, func(i, j int) bool { return v.Issues[i].Priority < v.Issues[j].Priority })
	return v
}

// ValidTriggerSignal 报告信号成立（类四值+有归档引用；scope_deny 只属失败类
// ——放错类是记账错误）。
func ValidTriggerSignal(s TriggerSignal) error {
	switch s.Class {
	case TriggerFailure, TriggerQuality, TriggerEfficiency, TriggerEnvMigration:
	default:
		return fmt.Errorf("信号类 %q 不在四值内", s.Class)
	}
	if strings.TrimSpace(s.TraceRef) == "" {
		return fmt.Errorf("信号缺归档引用（每条失败 trace 都被归档并计数）")
	}
	if s.Kind == "scope_deny" && s.Class != TriggerFailure {
		return fmt.Errorf("scope_deny 只属任务失败信号类")
	}
	return nil
}

// TriggerSelfCheck 机器自检：安全边界失败种在册（scope_deny/gate_deny）；
// 噪声信号（三属性全无）不得启动演化——不为噪声启动演化的卡面纪律。
func TriggerSelfCheck() error {
	if !safetyBoundaryFailureKinds["scope_deny"] || !safetyBoundaryFailureKinds["gate_deny"] {
		return fmt.Errorf("安全边界失败种清单缺卡面枚举")
	}
	noise := EvalTriggers([]TriggerSignal{{Class: TriggerQuality, Kind: "minor", TraceRef: "t-1"}})
	if noise.StartEvolution {
		return fmt.Errorf("低频低影响无复现证据的信号不得启动演化（继续累积）")
	}
	if !noise.TransferEvaluation && len(noise.Issues) != 0 {
		return fmt.Errorf("纯噪声应只归档不产 issue")
	}
	return nil
}
