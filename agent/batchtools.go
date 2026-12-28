package agent

// batchtools（H-11，0.15.208）—— 受控批量执行：一次工具调用内按顺序执行 N 个
// 已解锁工具，省 token 省往返，但安全不降级。
//
// 硬约束（卡面）：批量内每一步都完整走同一条安全管道，顺序不可调换、不可跳过，
// 不存在「批量级一次性放行」。管道复刻自 norma harness execOne（harness/tools.go）
// ——权限评估与 PreToolUse 钩子链都在 harness 调用侧（policyTool 只提供决策位），
// 因此批量步必须逐段复刻：
//
//	schema 校验 → permission.Evaluate（enforceToolPolicy 的 CheckPermissions
//	决策位在此被消费）→ CheckSpawnAllowed（H-01）→ 会话 PreToolUse 钩子链
//	（SoD/loopguard/idlestop，与 run 同一条）→ 批级 LoopGuard（H-03）→
//	装饰实例 Call（guardPanic+SoD executor 在实例内，构造性继承）→ PostToolUse。
//
// 受控边界（卡面）：步数上限默认 10；写/执行类步骤（IsReadOnly=false）单批至多
// 1 个，超限整批拒绝、一步不执行（fail-closed）；不接受任意命令字符串——步骤
// args 顶层字符串 command 字段整批拒绝；批量只含当前工具面内的工具（deferred
// 须已解锁）；批量=一次工具调用轮次，批内无 LLM 调用，H-05 意图预算计量不受影响。
//
// 审批口径（差异登记）：仓内无交互式逐项审批队列（chat 全会话 ModeBypass），
// 「逐项审批」=每步完整过确定性闸链（policy/pathguard/shortcircuit/SoD），
// 写步逐项过闸不豁免。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/norma/harness"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// BatchStep 是批量中的一步：只接受「工具名 + 结构化参数」，不接受任意命令字符串。
type BatchStep struct {
	Tool string          `json:"tool"` // 必须在当前工具面内（deferred 须已解锁）
	Args json.RawMessage `json:"args"` // 结构化参数（JSON 对象）
}

// BatchResult 是批量的逐项结果：单步失败不中断其余步骤。
type BatchResult struct {
	Results []StepResult `json:"results"`
}

// StepResult 是单步结果。
type StepResult struct {
	Tool   string          `json:"tool"`
	OK     bool            `json:"ok"`
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// BatchLimits 是批量执行的受控边界（可配，默认值 DefaultBatchLimits）。
type BatchLimits struct {
	MaxSteps      int `json:"max_steps"`       // 默认 10
	MaxWriteSteps int `json:"max_write_steps"` // 写/执行类单批至多 1 个
}

// DefaultBatchLimits 返回卡面默认边界。
func DefaultBatchLimits() BatchLimits { return BatchLimits{MaxSteps: 10, MaxWriteSteps: 1} }

// BatchEnv 是批量执行的运行环境（chat lane 闭包注入，与 run 同源）。
type BatchEnv struct {
	Tools          []actool.CoreTool  // 装饰后的最终工具面（含 deferred 实例——agentcore 注册表同源）
	Deferred       []string           // deferred 名单（schema 隐藏；批量调用须已解锁）
	Unlock         *actool.UnlockSet  // 会话解锁集
	Mode           SessionMode        // 会话模式（H-01 单循环闸）
	PermMode       acperm.Mode        // 权限模式（与 opts.PermissionMode 同源）
	Allowed        []string           // 权限白名单（与 opts.Allowed 同源）
	Disallowed     []string           // 权限黑名单（与 opts.Disallowed 同源）
	Hooks          harness.HookRunner // 会话钩子链（opts.Hooks 同一条；nil=无守卫链部署）
	WorkingDir     string
	CanUseTool     acperm.CanUseTool // 与 opts.CanUseTool 同源（chat 为 nil）
	TaskID         int64             // 与 opts.TaskID 同源（大输出卸载归属）
	MaxOutputChars int
}

// resolve 在当前工具面内解析工具实例；deferred 名单内的工具必须已解锁。
func (e *BatchEnv) resolve(name string) actool.CoreTool {
	if e == nil {
		return nil
	}
	for _, t := range e.Tools {
		if t.Name() != name {
			continue
		}
		for _, d := range e.Deferred {
			if d == name && (e.Unlock == nil || !e.Unlock.Has(name)) {
				return nil // deferred 但未解锁——批量不绕解锁闸
			}
		}
		return t
	}
	return nil
}

// rawInputTool 探测工具自解析参数（同 harness acceptsRawInput 口径）。
type rawInputTool interface{ AcceptsRawInput() bool }

// ExecuteBatch 按顺序执行各步。批级结构校验先行（fail-closed：结构违规整批拒绝、
// 一步不执行）；单步运行期失败记 error 后继续下一步（G-09 批量探测同语义）。
func ExecuteBatch(ctx context.Context, env BatchEnv, steps []BatchStep, lim BatchLimits) (*BatchResult, error) {
	if lim.MaxSteps <= 0 {
		lim.MaxSteps = 10
	}
	if lim.MaxWriteSteps <= 0 {
		lim.MaxWriteSteps = 1
	}
	if len(steps) > lim.MaxSteps {
		return nil, fmt.Errorf("batch 超出步数上限: %d > %d", len(steps), lim.MaxSteps)
	}
	// 批级静态校验 + 写步计数：结构违规/写步超限都在执行任何一步之前整批拒绝。
	writes := 0
	for i, st := range steps {
		if strings.TrimSpace(st.Tool) == "" {
			return nil, fmt.Errorf("batch 第 %d 步结构非法: tool 必填", i+1)
		}
		if !isJSONObject(st.Args) {
			return nil, fmt.Errorf("batch 第 %d 步结构非法: args 必须是 JSON 对象", i+1)
		}
		if hasArbitraryCommandArg(st.Args) {
			return nil, fmt.Errorf("batch 第 %d 步（%s）不接受任意命令字符串参数（command 自由文本）", i+1, st.Tool)
		}
		if t := env.resolve(st.Tool); t != nil && !t.IsReadOnly(st.Args) {
			writes++
		}
	}
	if writes > lim.MaxWriteSteps {
		return nil, fmt.Errorf("batch 写/执行类步骤 %d 个 > 单批上限 %d（fail-closed：整批拒绝，未执行任何一步）",
			writes, lim.MaxWriteSteps)
	}
	out := &BatchResult{Results: make([]StepResult, 0, len(steps))}
	loop := NewLoopGuard() // 批级计数（H-03：批量内重复步同一签名第 3 次拦后续重复步）
	for _, st := range steps {
		out.Results = append(out.Results, executeBatchStep(ctx, env, loop, st))
	}
	return out, nil
}

// executeBatchStep 执行单步：完整复刻 harness 管道顺序（见文件头）。
func executeBatchStep(ctx context.Context, env BatchEnv, loop *LoopGuard, st BatchStep) StepResult {
	res := StepResult{Tool: st.Tool}
	t := env.resolve(st.Tool)
	if t == nil {
		res.Error = "工具未解析（不在当前工具面内，或 deferred 未解锁）: " + st.Tool
		return res
	}
	// ① schema 校验（FR-04.5 同款；自解析参数的工具跳过）。
	if ri, ok := t.(rawInputTool); !ok || !ri.AcceptsRawInput() {
		if err := actool.ValidateInput(t.InputSchema(), st.Args); err != nil {
			res.Error = "invalid tool input: " + err.Error()
			return res
		}
	}
	// ② 权限评估——enforceToolPolicy 的 CheckPermissions 决策位在此被消费
	//（与 harness/tools.go 同构：ToolDecision + mode 短路 + deny 规则）。
	pc := acperm.Context{Mode: env.PermMode, WorkingDir: env.WorkingDir, Allowed: env.Allowed, Disallowed: env.Disallowed}
	dec := acperm.Evaluate(ctx, acperm.Request{
		ToolName:     st.Tool,
		Input:        st.Args,
		IsReadOnly:   t.IsReadOnly(st.Args),
		ToolDecision: t.CheckPermissions(ctx, st.Args, pc),
		Ctx:          pc,
		Ask:          env.CanUseTool,
	})
	if dec.Behavior != acperm.Allow {
		msg := dec.Message
		if msg == "" {
			msg = "denied"
		}
		res.Error = "not permitted: " + msg
		return res
	}
	if len(dec.UpdatedInput) > 0 {
		st.Args = dec.UpdatedInput
	}
	// ③ H-01 单循环显式闸（spawn 工具已被剥离面，这里是骨架要求的第三道）。
	if err := CheckSpawnAllowed(env.Mode, st.Tool); err != nil {
		res.Error = err.Error()
		return res
	}
	// ④ 会话 PreToolUse 钩子链（与 run 同一条：SoD 短路/loopguard/idlestop——
	// 批量步进会话级计数，跨批量重复同样被盯）。
	if env.Hooks != nil {
		if block, msg, updated := env.Hooks.PreToolUse(ctx, st.Tool, st.Args); block {
			res.Error = "blocked by hook: " + msg
			return res
		} else if len(updated) > 0 {
			st.Args = updated
		}
	}
	// ⑤ 批级 LoopGuard（卡面第 4 点：批量内重复步计数，第 3 次同签名拦后续重复步）。
	if v := loop.Observe(st.Tool, st.Args); v.Block {
		res.Error = "loopguard(batch): " + v.Message
		return res
	} else if v.Warn {
		res.Output = json.RawMessage(fmt.Sprintf(`{"warn":%q}`, v.Message))
	}
	// ⑥ 装饰实例 Call：guardPanic（panic→错误）与 SoD executor 在实例内，
	// 与单步调用同一条执行路径，无批量快车道。
	r, cerr := t.Call(ctx, st.Args, &actool.ToolContext{WorkingDir: env.WorkingDir, TaskID: env.TaskID, MaxOutputChars: env.MaxOutputChars})
	if cerr != nil {
		r = actool.Errorf("Error: " + cerr.Error())
	}
	raw, _ := json.Marshal(r.Flatten())
	// ⑦ PostToolUse（idlestop 观察位；错误也进——与 harness 一致）。
	if env.Hooks != nil {
		env.Hooks.PostToolUse(ctx, st.Tool, st.Args, raw, r.IsError)
	}
	if r.IsError {
		res.Error = r.Flatten()
		return res
	}
	res.OK = true
	res.Output = raw
	return res
}

// isJSONObject 判 raw 是否是 JSON 对象。
func isJSONObject(raw json.RawMessage) bool {
	var m map[string]any
	return len(raw) > 0 && json.Unmarshal(raw, &m) == nil
}

// hasArbitraryCommandArg 拒绝 args 顶层的字符串 command 字段（卡面验收 3：
// 传任意命令自由文本即被拒——批量不提供命令执行快车道；结构化非 command 键
// 与非字符串 command 值不受影响，由各工具自身 schema 负责）。
func hasArbitraryCommandArg(raw json.RawMessage) bool {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	if v, ok := m["command"]; ok {
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

// NewBatchToolsTool 构造 batch_tools 常驻工具（chat lane 接线；LeanCore 第 8 席）。
// 工具本体保守声明为非只读（聚合执行器；每步读写在步级由 IsReadOnly 判别）。
func NewBatchToolsTool(env BatchEnv) actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: "batch_tools",
		Description: "受控批量执行：一次调用内按顺序执行多个当前工具面内的工具（deferred 须已解锁）。" +
			"每步完整走同一条安全管道（权限/单循环闸/钩子链/SoD），单步失败不影响其余步骤。" +
			"边界：至多 10 步；写/执行类步骤单批至多 1 个；不接受任意命令字符串（args 顶层 command 自由文本整批拒绝）。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"steps": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"tool": map[string]any{"type": "string", "description": "工具名（当前工具面内；deferred 须先解锁）"},
							"args": map[string]any{"type": "object", "description": "该工具的结构化参数（JSON 对象）"},
						},
						"required": []string{"tool"},
					},
					"description": "按顺序执行的步骤列表（至多 10 步；单步失败不中断其余步骤）",
				},
			},
			"required": []string{"steps"},
		},
		Permissions: func(context.Context, json.RawMessage, acperm.Context) acperm.Decision { return acperm.Allowed() },
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var req struct {
				Steps []BatchStep `json:"steps"`
			}
			dec := json.NewDecoder(strings.NewReader(string(in)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				return actool.Errorf("batch_tools 参数非法: " + err.Error() + "（只接受 {steps:[{tool,args}]}）"), nil
			}
			if len(req.Steps) == 0 {
				return actool.Errorf("steps 为必填（至少 1 步）"), nil
			}
			out, err := ExecuteBatch(ctx, env, req.Steps, DefaultBatchLimits())
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			b, merr := json.Marshal(out)
			if merr != nil {
				return actool.Errorf(merr.Error()), nil
			}
			return actool.Text(string(b)), nil
		},
	})
}
