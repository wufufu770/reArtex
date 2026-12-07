package agent

// ActionGate 设计目标契约（任务包 reartex-agent-task-pack-v1 §7.1 / 卡
// AUTO-21）。
//
// 卡面原文逐条钉住：
//  1. 所有删除动作由宿主拦截，不依赖模型自觉、不依赖系统提示词，也不接受
//     模型或 specialist 自我批准——拦截是确定性结构（Stage-1 工具权限层的
//     Deny 在任何权限模式下都绕不过，policyTool.CheckPermissions 的既有
//     事实），不是提示词约定。
//  2. 删除动作在真正执行前必须产生一条精确的 DeleteApproval 请求（精确到
//     工具 + 语义动作 + 目标引用 + 入参摘要；审批仅对这一条 digest 生效，
//     不形成永久 allowlist）。
//  3. 除删除之外，scope 内非删除动作正常进入既有安全管道，不弹审批——
//     ActionGate 只加一道删除闸，不扩大人工审批面。
//  4. 拒绝/待审批结果返回模型，模型可继续做其他非删除工作（删除待审不是
//     会话终结）。
//  5. 人工批准后的回放由宿主把原始调用重新放入 executor（agent 不重新生成
//     命令或参数），回放重新走完整管道并核销一次性审批凭证。
//
// 落点（与后续卡的分工，登记）：
//   - internal/actionpolicy（AUTO-22）：效果元数据与语义识别（删除识别覆盖
//     专用工具/HTTP/SQL/Shell/MCP/批量，不只搜字符串）；
//   - ActionGate 决策（AUTO-23）：allow/deny/delete_pending 三态决策核；
//   - db.delete_approvals + 审批 API（AUTO-25）：审批存储与人工通道；
//   - 管道插入位（AUTO-24）：enforceToolPolicy（Stage-1，常驻+批量每步）与
//     hook 链（deferred 经 ExecuteExtraTool 的外层面）双入口，插入顺序
//     enforceToolPolicy → ActionGate → guardPanic → SoD executor → 真实工具。
//
// 既有事实锚点（本卡核对的现状面，AUTO-22..25 在其上叠加）：
//   - enforceToolPolicy 是工具装配唯一收口（agent/assembly.go AugmentTools
//     逐工具装饰，常驻+MCP+host 工具全覆盖）；
//   - Stage-1 Deny 优先于权限模式短路（policyTool.CheckPermissions 文档：
//     六个 agent 会话全跑 ModeBypass，Deny 落 Stage 1 任何模式绕不过）；
//   - batch_tools 每步独立消费 CheckPermissions（agent/batchtools.go 权限
//     评估段）——批量不构成删除旁路（逐项识别）；
//   - deferred 工具实例同样被 enforceToolPolicy 包装（实例在 opts.Tools），
//     但 norma ExecuteExtraTool 以 Call 直调内层（Tier-0 面不触碰）——该外
//     层缺口由 AUTO-24 的 hook 链入口补盖，不在 norma 内改。

import (
	"context"
	"encoding/json"
	"fmt"

	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// actionGateContractAnchors 是设计目标的机器可查锚点清单（契约自检用）。
// 每一项都必须在位，被拆掉 = 契约测试红。
var actionGateContractAnchors = []string{
	"enforceToolPolicy",     // 装配唯一收口（Stage-1 Deny 结构性拦截位）
	"IsPolicyWrapped",       // 装配完整性断言面（每个最终工具都过 policyTool）
	"recordToolDenial",      // 工具层拒绝的审计留痕通道
	"batch per-step checks", // 批量逐步过闸（行为探测验证）
}

// ActionGateContractSelfCheck 校验删除宿主拦截的既有结构锚点在位。
// AUTO-22..25 落地后，各自的 SelfCheck/测试逐层钉住新面；本检查只钉「拦截
// 的结构前提」不随卡漂移。三个符号面由文件尾编译期锚点钉住（缺席直接编译
// 红）；本函数钉清单完备性与批量逐步过闸的行为事实。
func ActionGateContractSelfCheck() error {
	if len(actionGateContractAnchors) != 4 {
		return fmt.Errorf("ActionGate 契约锚点应恰好四项, got %d", len(actionGateContractAnchors))
	}
	if !batchPerStepCheckPinned() {
		return fmt.Errorf("ActionGate 契约锚点缺失: 批量逐步过闸（批量不得退化为批级一张票）")
	}
	return nil
}

// batchPerStepGateProbe 是逐步过闸的探测工具：记录 CheckPermissions 调用数。
// 自足实现 CoreTool（本文件是生产代码，不得依赖 *_test.go 里的测试类型——
// go build 不含测试文件，依赖了就是生产构建红）。
type batchPerStepGateProbe struct {
	name  string
	calls *int
}

func (p batchPerStepGateProbe) Name() string { return p.name }
func (p batchPerStepGateProbe) Description() string {
	return "AUTO-21 批量逐步过闸行为探测工具"
}
func (p batchPerStepGateProbe) Prompt() string { return "" }
func (p batchPerStepGateProbe) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (p batchPerStepGateProbe) IsReadOnly(json.RawMessage) bool        { return true }
func (p batchPerStepGateProbe) IsConcurrencySafe(json.RawMessage) bool { return true }
func (p batchPerStepGateProbe) CheckPermissions(ctx context.Context, input json.RawMessage, pc acperm.Context) acperm.Decision {
	*p.calls++
	return acperm.Allowed()
}
func (p batchPerStepGateProbe) Call(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	return actool.Result{}, nil
}

// batchPerStepCheckPinned 行为探测「批量逐步过闸」结构事实：真实跑一次双步
// batch，探测工具的 CheckPermissions 必须被逐步消费（=2 次）。批量若改成
// 批级一张票（一步评估整批放行），探测计数跌到 1 → 契约红。
func batchPerStepCheckPinned() bool {
	calls := 0
	probe := batchPerStepGateProbe{name: "gate-contract-probe", calls: &calls}
	env := BatchEnv{Tools: []actool.CoreTool{probe}, PermMode: acperm.ModeBypass}
	res, err := ExecuteBatch(context.Background(), env, []BatchStep{
		{Tool: "gate-contract-probe", Args: json.RawMessage(`{}`)},
		{Tool: "gate-contract-probe", Args: json.RawMessage(`{}`)},
	}, DefaultBatchLimits())
	if err != nil {
		return false
	}
	for _, r := range res.Results {
		if r.Error != "" {
			return false
		}
	}
	return calls == 2
}

// 编译期锚点：拦截的结构前提三符号（缺席直接编译红，比任何运行时检查更早）。
var (
	_ = enforceToolPolicy // Stage-1 拦截位（装配唯一收口）
	_ = IsPolicyWrapped   // 装配完整性断言面
	_ = recordToolDenial  // 拒绝留痕通道
)
