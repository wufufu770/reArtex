package agent

// specialist 设计原则契约（任务包 reartex-agent-task-pack-v1 §6.3 / 卡
// AUTO-18）。
//
// 原则逐条落点（卡面原文 → 仓库锚点）：
//  1. specialist 作为主 agent 的工具调用（subagent-as-tool），不接管用户
//     对话——对话权在主 agent；specialist 是短生命周期执行上下文（AUTO-16
//     契约上限内，三门满足才存在，AUTO-17 ShouldDelegate）。
//  2. 单次只分派边界清晰、输入输出结构化、与主任务上下文耦合低的子任务
//     ——本文件 SpecialistReport 是输出侧结构（输入侧是宿主构造的任务载荷，
//     不透传主上下文）。
//  3. specialist 只返回原始证据引用、结论、置信度、未解决问题和执行记录；
//     主 agent 负责核实、整合和最终决定——核实通道 = finding 确定性复核
//     （db.ValidateFinding，主控裁决先例 mainagent.go 同款）+ oracle 复测
//     （toolcatalog record_finding_retest_result 族）。specialist 的结论
//     永不是终态。
//  4. specialist 不能更改 scope、difficulty/depth 的人工锁、运行 profile、
//     安全策略、删除审批状态——specialistForbiddenWrites 五面逐项钉到仓库
//     既有保护锚点（无 agent 写通道是结构事实，测试钉住清单不缺行）。
//  5. specialist 的所有工具调用与主 agent 一样经过同一装饰链——
//     enforceToolPolicy（Stage-1 策略/ActionGate 边界）→ guardPanic →
//     sod.WrapExecutor（SoD 执行器+GatedTool 门）→ 真实工具（agent/
//     assembly.go:118 现行装配序）。编译期锚点钉住四个装饰符号缺席编译红。
//  6. 派生前检查三门（AUTO-17）；派生后的完整执行历史 = transcript + SoD
//     审计链留痕（internal/sod auditor），结果不直接采信走第 3 条核实通道
//     ——「结果注入扫描」在本仓落在确定性复核层（ValidateFinding 白名单/
//     证据门槛），不做额外的模型侧扫描面（差异登记：卡面扫描语义由确定性
//     复核+审计链承接，不新建并列扫描器）。
//  7. 默认最多两个 specialist、总 agent 数 ≤3（db.AutoMaxSpecialists/
//     AutoMaxTotalAgents，AUTO-16）；首版只开放一个 specialist（Golden Eval
//     证明需要并行后再开放第二个——校准项挂 AUTO-32/33）。

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sod"
)

// SpecialistFirstBatchMax 是首版同时开放的 specialist 上限（卡面建议：eval
// 证明需要并行后再开放第二个；放大 = 语义变更，须 Golden Eval 证据 + 评审）。
const SpecialistFirstBatchMax = 1

// SpecialistReport 是 specialist 的结构化返回面（八项职责「结果留主上下文
// 与结构化库」的载荷形状；不做 handoff 转述——证据引用指向原始产物）。
type SpecialistReport struct {
	// EvidenceRefs 指向原始证据（finding/evidence id、原始输出指针），
	// 不是转述文本——主 agent 核实的就是这些原始面。
	EvidenceRefs []string
	// Conclusion 是 specialist 的结论（非空白——黑箱结论拒绝落主上下文）。
	Conclusion string
	// Confidence 置信度 [0,1]（越界整份拒绝，不 clamp——报告面坏值不值得
	// 修补，与分类器 validProposal 同款互锁）。
	Confidence float64
	// OpenQuestions 是未解决问题（主 agent 决定是否跟进/复测）。
	OpenQuestions []string
	// ExecutionLog 执行记录留痕。
	ExecutionLog string
}

// ValidSpecialistReport 校验 specialist 报告可采信进主上下文：结论非空白、
// 置信度在 [0,1]、证据引用与未解决问题至少有一项（什么都不带回来的空报告
// 不接受）。任一不满足 → 整份拒绝，由主 agent 按失败留痕处理。
func ValidSpecialistReport(r SpecialistReport) error {
	if strings.TrimSpace(r.Conclusion) == "" {
		return errors.New("specialist 报告结论为空白（黑箱输出不采信）")
	}
	if r.Confidence < 0 || r.Confidence > 1 {
		return errors.New("specialist 报告置信度越界（应为 [0,1]，坏值不采信）")
	}
	if len(r.EvidenceRefs) == 0 && len(r.OpenQuestions) == 0 {
		return errors.New("specialist 报告既无证据引用也无未解决问题（空报告不采信）")
	}
	return nil
}

// specialistForbiddenWrites 是 specialist 不得改写的五面（卡面原文逐项），
// 每面钉到仓库既有保护锚点——保护是结构事实：这些面在 agent 工具面上没有
// 写通道，不依赖运行时 if。
var specialistForbiddenWrites = []struct {
	Face   string // 不可改写面（卡面原文）
	Anchor string // 仓库保护锚点（结构事实的出处）
}{
	{"scope 授权面", "company_ids 随任务创建落库（H1 面）；agent 工具面无 scope 写工具（AUTO-13 红线同源）"},
	{"difficulty/depth 人工锁", "db.ApplyTaskAutoDecision manual 锁定 CASE 保护（AUTO-05）"},
	{"运行 profile", "execution_mode 资源档位解析是纯函数（ResolveProfile/ResolveAutoProfile 无写触点）"},
	{"安全策略", "guard/pathguard/SoD 策略为 Tier-0 配置面，无 agent 写通道"},
	{"删除审批状态", "删除级联由宿主触发（db.DeleteTask 宿主面），agent 无删除工具"},
}

// SpecialistContractSelfCheck 校验 specialist 契约的机器可查面：五面禁写
// 清单不缺行、首版配额不破契约上限。装饰链四符号由文件尾编译期锚点钉住
// （缺席直接编译红，比本检查更早失败）。
func SpecialistContractSelfCheck() error {
	if len(specialistForbiddenWrites) != 5 {
		return fmt.Errorf("specialist 禁写面应恰好五条（scope/人工锁/profile/安全策略/删除审批）, got %d",
			len(specialistForbiddenWrites))
	}
	for _, row := range specialistForbiddenWrites {
		if row.Face == "" || row.Anchor == "" {
			return fmt.Errorf("specialist 禁写面行缺 Face 或 Anchor: %+v", row)
		}
	}
	if SpecialistFirstBatchMax > db.AutoMaxSpecialists {
		return fmt.Errorf("首版 specialist 配额 %d 超契约总上限 %d", SpecialistFirstBatchMax, db.AutoMaxSpecialists)
	}
	return nil
}

// 编译期锚点：specialist 与主 agent 同一条安全管道（第 5 条原则）+ 核实
// 通道（第 3 条）。这些引用零运行时开销，符号缺席直接编译红。
var (
	_ = enforceToolPolicy                      // Stage-1 策略（ActionGate 边界，最外层）
	_ = guardPanic                             // panic → 普通工具错误
	_ = sod.WrapExecutor                       // SoD 执行器
	_ = sod.GatedTool                          // ActionGate 门
	_ = (*db.ExplorationStore).ValidateFinding // 结果核实通道（确定性复核层）
	_ = (*db.DB).ApplyTaskAutoDecision         // 人工锁保护所在（AUTO-05）
)
