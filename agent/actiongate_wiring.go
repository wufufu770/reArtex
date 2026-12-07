package agent

// ActionGate 管道插入位与宿主回放（任务包 reartex-agent-task-pack-v1 §7.4 /
// 卡 AUTO-24）。
//
// 管道序（AUTO-21 契约钉住的既有结构 + 本卡新增一环）：
//
//	enforceToolPolicy → ActionGate → guardPanic → SoD executor → 真实工具
//
// 落法：ActionGate 检查插在 policyTool.CheckPermissions 尾段（Stage-1 位置，
// 任何权限模式下都绕不过），先于 guardPanic / SoD executor / 真实工具——
// delete_pending / deny 时 CheckPermissions 直接 Denied，后续环节结构性不
// 执行（删除动作本身尚未获准）；拒绝/待审批结果以工具拒绝消息返回模型，
// 模型可继续做其他非删除工作（删除待审不是会话终结）。
//
// deferred / MCP 不绕开：norma ExecuteExtraTool 以 Call 直调内层工具（Tier-0
// 面不触碰），但外层 ExecuteExtraTool 实例同样被 enforceToolPolicy 包装——
// 本接线在闸门检查里对 ExecuteExtraTool 入参解包 {tool_name, params}，按内
// 层工具名取元数据、以内层 params 为入参做语义识别与闸门决策（hook 链入
// 口）。批量不构成旁路：batch 每步独立消费 CheckPermissions（AUTO-21 行为
// 探测钉住），删除步逐步过闸。
//
// 人工批准后的回放：宿主经 BeginActionGateReplay 注入一次性凭证（agent 路
// 径无任何注入面——凭证不来自模型输入，结构上无权伪造），再重放原始调用，
// 回放重新从 enforceToolPolicy 走完整管道，闸门以 CallerKind=operator 核销
// 一次性审批凭证（digest+task 精确匹配）后放行。
//
// 差异登记：①闸内 scope 腿由上游 Stage-1 三腿（角色边界/pathguard/入参路径
// 解析）承担，闸内不重复实现第二套 scope 判定（单一规则面纪律）；②任务身
// 份解析（TaskOf）装配点已留，server 侧接线随后续卡补，当前缺任务上下文的
// 删除请求在 db 台账处 fail-closed（不静默放行）；③`find -delete` 等 argv
// 形态未覆盖的删除语义按卡面「逐步迁移结构化删除工具」处理，识别面随
// AUTO-22 持续扩展。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/db"
	ap "github.com/Autumn-27/artex/internal/actionpolicy"
	actool "github.com/Autumn-27/norma/tool"
)

// ---------- 工具效果元数据注册表（AUTO-22 ToolMeta 的装配绑定面） ----------

var (
	actionMetaMu sync.RWMutex
	actionMetas  = map[string]ap.ToolMeta{}
)

// readEffectTools 是静态只读工具名册（注册表默认推导的依据）。
var readEffectTools = map[string]bool{
	"Read": true, "Glob": true, "Grep": true, "LS": true,
}

// writeEffectTools 是静态写入工具名册。
var writeEffectTools = map[string]bool{
	"Edit": true, "Write": true, "MultiEdit": true, "batch_tools": true,
}

// effectForToolName 按名册推导默认效果；其余一律 execute（保守留在执行守卫）。
func effectForToolName(name string) ap.ToolEffect {
	switch {
	case readEffectTools[name]:
		return ap.EffectRead
	case writeEffectTools[name]:
		return ap.EffectWrite
	default:
		return ap.EffectExecute
	}
}

// RegisterActionMeta 显式登记/覆盖工具元数据（宿主装配面：专用删除工具、
// MCP 工具声明 EffectDelete 都走这里；识别面按元数据驱动，注册即覆盖）。
func RegisterActionMeta(meta ap.ToolMeta) {
	actionMetaMu.Lock()
	defer actionMetaMu.Unlock()
	actionMetas[meta.Name] = meta
}

// actionMetaFor 查工具元数据：显式登记优先，否则按名册推导；查不到的名以
// execute 兜底（AUTO-22：未知效果保守留在执行守卫；Shell/SQL/HTTP 语义识
// 别不依赖元数据，删除照抓）。
func actionMetaFor(name string) ap.ToolMeta {
	actionMetaMu.RLock()
	defer actionMetaMu.RUnlock()
	if m, ok := actionMetas[name]; ok {
		return m
	}
	return ap.ToolMeta{Name: name, Effect: effectForToolName(name)}
}

// ActionMetaForName 查工具效果元数据（AUTO-29：宿主侧语义识别的导出面——
// server 的 Tier C 处置用同一注册表分类删除语义，识别面单一规则源，不建第二
// 套判定）。名册缺省推导与 checkActionGate 同口径（未知效果 execute 保守兜底，
// Shell/SQL/HTTP 语义识别不依赖元数据）。
func ActionMetaForName(name string) ap.ToolMeta {
	return actionMetaFor(name)
}

// ActionGateInstalled 报告删除闸是否已装配（AUTO-29：宿主侧把删除语义放行进
// 管道前必须确认闸在位——无闸管道的旧兼容路径会放行删除，结构上禁止）。
func ActionGateInstalled() bool {
	actionGateMu.RLock()
	defer actionGateMu.RUnlock()
	return actionGate != nil
}

// bindActionMetas 装配期批量登记（AugmentTools 每次装配调用，幂等覆盖）。
func bindActionMetas(tools []actool.CoreTool) {
	for _, t := range tools {
		if t == nil {
			continue
		}
		name := t.Name()
		if name == "" {
			continue
		}
		actionMetaMu.Lock()
		if _, ok := actionMetas[name]; !ok {
			actionMetas[name] = ap.ToolMeta{Name: name, Effect: effectForToolName(name)}
		}
		actionMetaMu.Unlock()
	}
}

// ---------- 闸门装配与宿主回放凭证槽 ----------

// ActionGateDeps 是闸门装配依赖。
type ActionGateDeps struct {
	// Store 是删除审批台账（AUTO-25 db 面的适配器）。
	Store ap.DeleteApprovalStore
	// TaskOf 从调用上下文解析任务身份 (taskID, sessionID)；nil → (0,"")，
	// 此时删除审批在 db 台账处 fail-closed（审批是任务作用域面）。
	TaskOf func(ctx context.Context) (int64, string)
}

var (
	actionGateMu     sync.RWMutex
	actionGate       *ap.ActionGate
	actionGateTaskOf func(ctx context.Context) (int64, string)
)

var replaySlot struct {
	mu sync.Mutex
	id string // 宿主回放一次性凭证；空=无回放
}

// InstallActionGate 装配删除闸（server 启动接线调用；幂等覆盖）。
func InstallActionGate(deps ActionGateDeps) {
	actionGateMu.Lock()
	defer actionGateMu.Unlock()
	// 闸内 scope 腿由上游 Stage-1 三腿承担（差异登记①），这里装配直通校验
	// 器保持闸核四步流完整。
	actionGate = &ap.ActionGate{
		Scope: func(ctx context.Context, a ap.ActionEnvelope) error { return nil },
		Del:   deps.Store,
	}
	actionGateTaskOf = deps.TaskOf
}

// ResetActionGateForTest 摘除闸门（测试旧任务兼容腿用）。
func ResetActionGateForTest() {
	actionGateMu.Lock()
	defer actionGateMu.Unlock()
	actionGate = nil
	actionGateTaskOf = nil
	replaySlot.mu.Lock()
	replaySlot.id = ""
	replaySlot.mu.Unlock()
}

// BeginActionGateReplay 注入宿主回放的一次性凭证（仅宿主回放路径调用；
// agent 输入无权伪造）。槽位被占时返回 false（一次只放一笔回放）。
func BeginActionGateReplay(approvalID string) bool {
	if strings.TrimSpace(approvalID) == "" {
		return false
	}
	replaySlot.mu.Lock()
	defer replaySlot.mu.Unlock()
	if replaySlot.id != "" {
		return false
	}
	replaySlot.id = approvalID
	return true
}

// popReplayApproval 取走一次性凭证（取走即清槽）。
func popReplayApproval() string {
	replaySlot.mu.Lock()
	defer replaySlot.mu.Unlock()
	id := replaySlot.id
	replaySlot.id = ""
	return id
}

// ---------- 管道插入位 ----------

// checkActionGate 是 ActionGate 的 Stage-1 入口：返回 ""=放行，非空=拒绝
// 理由（policyTool 记录留痕并转 Denied）。deferred 外层在此解包（hook 链
// 入口），内层语义按内层工具识别。
func checkActionGate(ctx context.Context, outerName string, input json.RawMessage) string {
	actionGateMu.RLock()
	gate, taskOf := actionGate, actionGateTaskOf
	actionGateMu.RUnlock()
	if gate == nil {
		return "" // 未装配=旧任务兼容，行为与装闸前一致（差异登记）
	}

	toolName, params := outerName, input
	if outerName == actool.ExecuteExtraToolName {
		// deferred 外层：解包 {tool_name, params}，按内层识别（hook 链入口）。
		var env struct {
			ToolName string          `json:"tool_name"`
			Params   json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(input, &env); err != nil || strings.TrimSpace(env.ToolName) == "" {
			return "" // 解不出内层名：外层本身不是删除面，交由内层 schema 校验拒绝
		}
		toolName, params = env.ToolName, env.Params
	}

	meta := actionMetaFor(toolName)
	taskID, sessionID := int64(0), ""
	if taskOf != nil {
		taskID, sessionID = taskOf(ctx)
	}
	callerKind := ap.CallerKindAgent
	approvalID := ""
	if id := popReplayApproval(); id != "" {
		// 宿主回放：凭证取走即清槽（一次性），CallerKind=operator。
		callerKind = "operator"
		approvalID = id
	}
	res, err := gate.BeforeExecute(ctx, ap.ActionEnvelope{
		TaskID:     taskID,
		SessionID:  sessionID,
		ToolName:   toolName,
		Effect:     meta.Effect,
		Input:      params,
		TargetRefs: nil, // 目标引用由闸核语义识别产出（AUTO-22/23）
		ScopeID:    "",  // scope 腿由上游 Stage-1 承担（差异登记①）
		CallerKind: callerKind,
		ApprovalID: approvalID,
	})
	if err != nil {
		// 基础设施故障 fail-closed：删除闸答不了就不放行。
		return "[ActionGate] 删除闸决策失败（fail-closed）: " + err.Error()
	}
	switch res.Decision {
	case ap.DecisionDeny:
		return "[ActionGate] " + res.Reason
	case ap.DecisionDeletePending:
		// 删除动作尚未获准：拒绝执行（guardPanic/SoD/真实工具结构性不发生），
		// 消息返回模型——删除待审不是会话终结，可继续其他非删除工作。
		return "[ActionGate] 删除操作等待用户确认；尚未执行（审批 " + res.ApprovalID +
			"）。请由操作者在审批台裁决；批准后由宿主回放原始调用。可继续其他非删除工作。"
	default:
		return ""
	}
}

// ---------- db 台账适配器（AUTO-25 存储面 → AUTO-23 闸门存储接口） ----------

// DBDeleteApprovalStore 把 db 删除审批台账适配成闸门的 DeleteApprovalStore。
type DBDeleteApprovalStore struct {
	D *db.DB
}

// CreatePending 建一条精确审批（payload 脱敏在 db 层做）。
func (s DBDeleteApprovalStore) CreatePending(ctx context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	if s.D == nil {
		return "", errors.New("删除审批台账未装配（fail-closed）")
	}
	row, err := s.D.CreateDeleteApproval(ctx, db.DeleteApprovalRequest{
		TaskID:     a.TaskID,
		SessionID:  a.SessionID,
		ToolName:   a.ToolName,
		TargetRefs: targets,
		Payload:    a.Input,
		Digest:     digest,
		Reason:     "ActionGate 删除闸（宿主拦截，一次一议）",
	})
	if err != nil {
		return "", err
	}
	return row.ID, nil
}

// ConsumeApproval 一次性核销：业务性失败（不存在/失配/状态/过期/跨任务）
// 映射 ok=false，基础设施错误透传。
func (s DBDeleteApprovalStore) ConsumeApproval(ctx context.Context, approvalID, digest string, taskID int64) (bool, error) {
	if s.D == nil {
		return false, errors.New("删除审批台账未装配（fail-closed）")
	}
	_, err := s.D.ConsumeDeleteApproval(ctx, approvalID, digest, taskID)
	if errors.Is(err, db.ErrDeleteApprovalInvalid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
