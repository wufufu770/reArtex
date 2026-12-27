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
// 人工批准后的回放：宿主经 BeginActionGateReplay 把一次性凭证注入**本次请求**
// 的 ctx（agent 路径无任何注入面——键类型未导出、凭证不来自模型输入，结构上
// 无权伪造），再重放原始调用，回放重新从 enforceToolPolicy 走完整管道，闸门以
// CallerKind=operator 核销一次性审批凭证（task/session/tool/目标/digest 全绑定
// 精确匹配，AUTO-47）后放行。凭证是请求级的：别的请求读不到、也清不掉它。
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

// replayCredentialKey 是回放凭证的 ctx 键类型（**未导出**）：只有 agent 包内
// 能构造这个键，模型输入、工具入参、MCP 载荷都造不出它 ⇒ agent 结构上无权
// 伪造凭证（AUTO-47：凭证随请求传递，不再落进程级单槽）。
type replayCredentialKey struct{}

// replayCredential 是一次请求链上的一次性凭证槽（并发安全；取走即失效）。
type replayCredential struct {
	mu    sync.Mutex
	id    string
	taken bool
}

// live 报告凭证是否仍未被取走。
func (c *replayCredential) live() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.taken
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
//
// GUARD-1（0.18.106）：生产装配用 SetActionGateRequired 声明「必须装闸」，
// /api/health 同时暴露 installed/required；本函数保持测试语义不变。
func ResetActionGateForTest() {
	actionGateMu.Lock()
	defer actionGateMu.Unlock()
	actionGate = nil
	actionGateTaskOf = nil
}

// actionGateRequired 由生产装配显式声明（受 actionGateMu 保护）。
var actionGateRequired bool

// SetActionGateRequired 声明本进程是否要求闸门在位（生产装配置 true，幂等）。
func SetActionGateRequired(v bool) {
	actionGateMu.Lock()
	defer actionGateMu.Unlock()
	actionGateRequired = v
}

// ActionGateStatus 一次性报告 (已装配, 已声明必须装配)，供 /api/health 与日志。
func ActionGateStatus() (installed, required bool) {
	actionGateMu.RLock()
	defer actionGateMu.RUnlock()
	return actionGate != nil, actionGateRequired
}

// BeginActionGateReplay 把一次性回放凭证注入**本次请求**的 ctx（仅宿主回放
// 路径调用；agent 输入无权伪造——键类型未导出，凭证也不经模型可控通道传递）。
//
// 返回派生 ctx 与是否注入成功：空 ID 拒绝；同一 ctx 链上已有未取走的凭证时
// 拒绝（一次只放一笔回放）。凭证只活在这条 ctx 链上：别的请求的 ctx 读不到它，
// 别的请求的工具调用既消费不了、也清不掉它（AUTO-47 核心验收点）。
func BeginActionGateReplay(ctx context.Context, approvalID string) (context.Context, bool) {
	if strings.TrimSpace(approvalID) == "" {
		return ctx, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if cur, ok := ctx.Value(replayCredentialKey{}).(*replayCredential); ok && cur != nil && cur.live() {
		return ctx, false
	}
	return context.WithValue(ctx, replayCredentialKey{}, &replayCredential{id: approvalID}), true
}

// peekReplayApproval 只读本次请求的一次性凭证（不取走）：仅用于把审批 ID 送进
// 闸核触发 replay 两段校验；凭证的实际消费延后到前置检查与核销全部通过之后
// （internal/actionpolicy/gate.go:187「前置失败不消耗凭证」）。
func peekReplayApproval(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	c, ok := ctx.Value(replayCredentialKey{}).(*replayCredential)
	if !ok || c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.taken {
		return ""
	}
	return c.id
}

// takeReplayApproval 取走本次请求的一次性凭证（取走即失效；同一 ctx 链上第二
// 次读为空）。ctx 上没有凭证 ⇒ 空串 ⇒ 按 agent 通道处理（无凭证）。
func takeReplayApproval(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	c, ok := ctx.Value(replayCredentialKey{}).(*replayCredential)
	if !ok || c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.taken {
		return ""
	}
	c.taken = true
	return c.id
}

// ---------- 管道插入位 ----------

// checkActionGate 是 ActionGate 的 Stage-1 入口（**旧入口**：不带工作目录）：返回
// ""=放行，非空=拒绝理由（policyTool 记录留痕并转 Denied）。
//
// AUTO-59：它退化成 checkActionGateWithWorkDir 的「工作目录传空」形态——**刻意**
// 不从 ctx 猜、不取进程 cwd、不拿审阅目录（intercept 的审阅溯源目录）顶替执行
// 目录。空 working_dir 会一路传到台账：建单被拒（三面身份 fail-closed）⇒ 生产上
// 「建不出删除审批单、也核销不了」= 不放行任何删除，方向是删不了。放行开关是
// 执行期把真实工作目录传进来的接线（checkActionGateWithWorkDir）。
func checkActionGate(ctx context.Context, outerName string, input json.RawMessage) string {
	return checkActionGateWithWorkDir(ctx, outerName, input, "")
}

// checkActionGateWithWorkDir 是带工作目录的 Stage-1 入口：返回 ""=放行，非空=
// 拒绝理由。deferred 外层在此解包（hook 链入口），内层语义按内层工具识别。
//
// AUTO-59：workingDir 必须是**本次执行真正生效的工作目录**（与工具执行期
// ToolContext.WorkingDir 同源，调用方按执行期实际值传入）。本函数不解析入参
// JSON、不从 ctx 推导、不做「为空则填默认值」的兜底——传空就是空，空值由台账
// 侧拒建单/拒核销（fail-closed）。闸核把它作为运行面身份第三面投影进建单与
// 回放绑定两条腿。
func checkActionGateWithWorkDir(ctx context.Context, outerName string, input json.RawMessage, workingDir string) string {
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
	if id := peekReplayApproval(ctx); id != "" {
		// 宿主回放：仅读不取走，CallerKind=operator；闸核 replay 重跑当前许可
		// （scope + ClassifyAction）后才原子核销，前置失败一律不消耗凭证。
		// 目标引用**不在接线层投影**（AUTO-48 收口）：闸核重跑 ClassifyAction 时
		// 自行产出核销绑定用的目标引用——识别面单一，接线层不再有第二套投影。
		callerKind = "operator"
		approvalID = id
	}
	res, err := gate.BeforeExecute(ctx, ap.ActionEnvelope{
		TaskID:    taskID,
		SessionID: sessionID,
		// AUTO-59 运行面身份：lane 与意图来自**宿主运行上下文**（ctx 上的
		// AgentKey / RunInfo.IntentID），工作目录来自**本次执行形参**。三者都不从
		// 入参 JSON 解析、都不兜底——入参里的同名字段是调用方可填的死字段，
		// 采信它等于让调用方自报身份。
		AgentKey:   AgentKeyFrom(ctx),
		IntentID:   RunInfoFrom(ctx).IntentID,
		WorkingDir: workingDir,
		ToolName:   toolName,
		Effect:     meta.Effect,
		Input:      params,
		TargetRefs: nil, // 目标引用一律由闸核语义识别产出（回放绑定同源），接线层不填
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
	case ap.DecisionAllow:
		// 唯一消费点：闸核两段校验全部通过（scope + 删除动作识别 + 审批全绑定
		// 原子核销）后，才取走请求级一次性凭证。非删除/识别失败/前置拒绝/核销
		// 失配均不消费凭证（gate.go:187），审批与 SoD 判定一字未放宽。
		if approvalID != "" {
			takeReplayApproval(ctx)
		}
		return ""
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
// AUTO-48：db 层建单时用 db.ScopeVersionOf 读当前任务范围版本并绑定到审批行；
// 读不到（任务不存在/报错）即 fail-closed 不建单（不写 0 冒充「未变更」），
// 错误原样透传给闸核（宿主侧 fail-closed 拒绝）。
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
		// AUTO-59：建单腿把封套里的运行面身份三面**原样**写给台账（db 层不推导、
		// 不兜底，只校验 + 落库；任一为空即拒建单且不落行）。这里刻意不做任何
		// 「为空则填默认值」的处理——兜底值等于伪造身份。
		AgentKey:   a.AgentKey,
		IntentID:   a.IntentID,
		WorkingDir: a.WorkingDir,
	})
	if err != nil {
		return "", err
	}
	return row.ID, nil
}

// ConsumeApproval 一次性核销：全绑定（task/session/tool/目标/digest）逐项精确
// 匹配才核销；业务性失败（不存在/失配/状态/过期/跨任务/跨会话/换工具/换目标）
// 映射 ok=false，基础设施错误透传。
//
// AUTO-48：范围版本比对同样在 db 层的核销语句内闭合——审批绑定的
// scope_version 必须等于**当前**任务范围版本（当前版本用子查询在语句内取，
// 防 TOCTOU）。适配器**不**在 Go 侧预读版本、不把它塞进绑定：预读会让范围
// 在「预读 → 核销」之间变更时旧审批仍被核销。范围变更 ⇒ 0 行 ⇒ ok=false。
func (s DBDeleteApprovalStore) ConsumeApproval(ctx context.Context, approvalID string, bind ap.ApprovalBinding) (bool, error) {
	if s.D == nil {
		return false, errors.New("删除审批台账未装配（fail-closed）")
	}
	_, err := s.D.ConsumeDeleteApproval(ctx, approvalID, db.DeleteApprovalBinding{
		TaskID:     bind.TaskID,
		SessionID:  bind.SessionID,
		ToolName:   bind.ToolName,
		TargetRefs: bind.TargetRefs,
		Digest:     bind.Digest,
		// AUTO-59：回放腿把绑定里的三面**原样**透传（与建单腿同源，逐字相等才
		// 核销；换 lane / 换意图 / 换目录 ⇒ 台账 0 行 ⇒ 凭证无效）。不兜底。
		AgentKey:   bind.AgentKey,
		IntentID:   bind.IntentID,
		WorkingDir: bind.WorkingDir,
	})
	if errors.Is(err, db.ErrDeleteApprovalInvalid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
