package agent

// H-11 受控批量执行测试（卡面验收逐条）：
//  1. 批量 5 个只读工具一次调用完成 5 项结果，其中 1 项失败不影响其余 4 项；
//     批量含 2 个写工具时整批被拒绝、一个写工具都没执行。
//  2. 批量内每一步的安全管道都被执行：收紧某工具权限后批量中该步被拒、其余步
//     正常（SoD 链未覆盖工具的拒斥属 A-03 之后条款——装饰实例构造性继承，N/A 登记）。
//  3. 批量不接受任意命令字符串参数（顶层字符串 command 字段整批拒绝）；
//     单循环模式下 spawn 类工具步被 H-01 闸拒绝；loopguard 批级计数第 3 次拦。

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// batchFakeTool 是可编程假工具：只读声明 + 权限决策 + 运行脚本。
type batchFakeTool struct {
	name      string
	readOnly  bool
	decision  func() acperm.Decision
	runErr    error
	output    string
	blockHook bool // 让会话钩子拦这一步（测试钩子链位）
	mu        sync.Mutex
	calls     int
}

func (f *batchFakeTool) Name() string                           { return f.name }
func (f *batchFakeTool) Description() string                    { return "fake " + f.name }
func (f *batchFakeTool) Prompt() string                         { return f.Description() }
func (f *batchFakeTool) InputSchema() map[string]any            { return map[string]any{"type": "object"} }
func (f *batchFakeTool) IsReadOnly(json.RawMessage) bool        { return f.readOnly }
func (f *batchFakeTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (f *batchFakeTool) AcceptsRawInput() bool                  { return false }

func (f *batchFakeTool) CheckPermissions(context.Context, json.RawMessage, acperm.Context) acperm.Decision {
	if f.decision != nil {
		return f.decision()
	}
	return acperm.Allowed()
}

func (f *batchFakeTool) Call(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.runErr != nil {
		return actool.Errorf(f.runErr.Error()), nil
	}
	return actool.Text(f.output), nil
}

func (f *batchFakeTool) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// batchRecorder 钩子链替身：记录 PreToolUse 顺序，可拦截。
type batchRecorder struct {
	pre, post []string
}

func (r *batchRecorder) PreToolUse(_ context.Context, name string, _ []byte) (bool, string, []byte) {
	r.pre = append(r.pre, name)
	return false, "", nil
}

func (r *batchRecorder) PostToolUse(_ context.Context, name string, _, _ []byte, _ bool) {
	r.post = append(r.post, name)
}

func (r *batchRecorder) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

func roTool(name string) *batchFakeTool {
	return &batchFakeTool{name: name, readOnly: true, output: name + "-ok"}
}

func mustRun(t *testing.T, env BatchEnv, steps ...BatchStep) (*BatchResult, error) {
	t.Helper()
	return ExecuteBatch(context.Background(), env, steps, DefaultBatchLimits())
}

// 验收 1 前半：5 只读 1 失败，4 项照常完成。
func TestExecuteBatchReadOnlyPartialFailure(t *testing.T) {
	bad := roTool("t-bad")
	bad.runErr = errBoom
	var tools []actool.CoreTool
	names := []string{"t1", "t2", "t3", "t4"}
	for _, n := range names {
		tools = append(tools, roTool(n))
	}
	tools = append(tools, bad)
	env := BatchEnv{Tools: tools}
	res, err := mustRun(t, env,
		step("t1"), step("t2"), step("t-bad"), step("t3"), step("t4"))
	if err != nil {
		t.Fatalf("批量整体应成功（单步失败不中断）: %v", err)
	}
	if len(res.Results) != 5 {
		t.Fatalf("应有 5 项结果: %d", len(res.Results))
	}
	okCount := 0
	for i, r := range res.Results {
		if r.Tool == "t-bad" {
			if r.OK || r.Error == "" {
				t.Fatalf("失败步应记 error: %+v", r)
			}
			continue
		}
		if !r.OK || !strings.Contains(string(r.Output), names[min(i, 0)]) && !strings.Contains(string(r.Output), "-ok") {
			t.Fatalf("成功步应有输出: %+v", r)
		}
		okCount++
	}
	if okCount != 4 {
		t.Fatalf("应恰 4 步成功, got %d", okCount)
	}
}

// 验收 1 后半：2 个写工具整批拒绝，一步不执行。
func TestExecuteBatchTwoWritesRejectedWhole(t *testing.T) {
	w1 := &batchFakeTool{name: "w-one", readOnly: false}
	w2 := &batchFakeTool{name: "w-two", readOnly: false}
	env := BatchEnv{Tools: []actool.CoreTool{roTool("r1"), w1, w2}}
	res, err := mustRun(t, env, step("r1"), step("w-one"), step("w-two"))
	if err == nil || !strings.Contains(err.Error(), "fail-closed") {
		t.Fatalf("双写步应整批拒绝: %v", err)
	}
	if res != nil {
		t.Fatalf("拒绝时不应返回部分结果: %+v", res)
	}
	if w1.callCount()+w2.callCount() != 0 {
		t.Fatalf("一个写工具都没执行: w1=%d w2=%d", w1.callCount(), w2.callCount())
	}
}

// 验收 2 前半：收紧某工具权限 → 该步被拒、其余正常。
func TestExecuteBatchPermissionTightenStepDenied(t *testing.T) {
	denied := roTool("t-denied")
	denied.decision = func() acperm.Decision { return acperm.Denied("角色边界收紧") }
	env := BatchEnv{Tools: []actool.CoreTool{roTool("t-ok"), denied}, PermMode: acperm.ModeBypass}
	res, err := mustRun(t, env, step("t-ok"), step("t-denied"), step("t-ok"))
	if err != nil {
		t.Fatalf("批量整体应成功: %v", err)
	}
	if res.Results[1].OK || !strings.Contains(res.Results[1].Error, "not permitted") {
		t.Fatalf("收紧的工具步应被拒: %+v", res.Results[1])
	}
	if !res.Results[0].OK || !res.Results[2].OK {
		t.Fatalf("其余步应正常: %+v %+v", res.Results[0], res.Results[2])
	}
}

// 验收 3：顶层字符串 command 自由文本整批拒绝；单循环 spawn 步被 H-01 闸拦。
func TestExecuteBatchRejectsArbitraryCommandAndSpawn(t *testing.T) {
	bash := &batchFakeTool{name: "Bash", readOnly: false}
	env := BatchEnv{Tools: []actool.CoreTool{bash}}
	_, err := mustRun(t, env, BatchStep{Tool: "Bash", Args: json.RawMessage(`{"command":"rm -rf /"}`)})
	if err == nil || !strings.Contains(err.Error(), "任意命令字符串") {
		t.Fatalf("command 自由文本应整批拒绝: %v", err)
	}
	if bash.callCount() != 0 {
		t.Fatalf("拒绝时不应执行: %d", bash.callCount())
	}
	// 非字符串 command 或其它键不受影响（不搞扩大化）。
	if res2, err2 := mustRun(t, BatchEnv{Tools: []actool.CoreTool{roTool("probe")}},
		BatchStep{Tool: "probe", Args: json.RawMessage(`{"path":"x","timeout":3}`)}); err2 != nil || !res2.Results[0].OK {
		t.Fatalf("结构化参数应放行: %v %+v", err2, res2)
	}
	// 单循环模式 + spawn 类工具名 → H-01 步级拒绝。
	spawn := &batchFakeTool{name: "spawn_task", readOnly: false}
	envSL := BatchEnv{Tools: []actool.CoreTool{spawn}, Mode: SessionModeSingleLoop}
	res3, err3 := mustRun(t, envSL, step("spawn_task"))
	if err3 != nil {
		t.Fatalf("步级拒绝不算批失败: %v", err3)
	}
	if !strings.Contains(res3.Results[0].Error, ErrSingleLoopSpawnForbidden) {
		t.Fatalf("单循环 spawn 步应带拒码: %+v", res3.Results[0])
	}
}

// 步数超限整批拒；空 tool / args 非对象结构违规整批拒。
func TestExecuteBatchStructuralLimits(t *testing.T) {
	env := BatchEnv{Tools: []actool.CoreTool{roTool("t1")}}
	steps := make([]BatchStep, 11)
	for i := range steps {
		steps[i] = step("t1")
	}
	if _, err := ExecuteBatch(context.Background(), env, steps, BatchLimits{MaxSteps: 10, MaxWriteSteps: 1}); err == nil {
		t.Fatal("11 步应超 10 步上限")
	}
	if _, err := mustRun(t, env, BatchStep{Tool: "", Args: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("空 tool 应整批拒")
	}
	if _, err := mustRun(t, env, BatchStep{Tool: "t1", Args: json.RawMessage(`"自由文本"`)}); err == nil {
		t.Fatal("args 非对象应整批拒")
	}
}

// 管道顺序：schema 校验 → 权限 → 会话钩子 → 批级 loopguard → Call → PostToolUse。
func TestExecuteBatchPipelineOrderAndLoopGuard(t *testing.T) {
	rec := &batchRecorder{}
	tt := roTool("dup")
	env := BatchEnv{Tools: []actool.CoreTool{tt}, Hooks: recHooks{rec}}
	// 同一签名第 3 次：loopguard（阈值 3）拦第 3 步，其余成功。
	res, err := mustRun(t, env, step("dup"), step("dup"), step("dup"))
	if err != nil {
		t.Fatalf("批不应失败: %v", err)
	}
	if !res.Results[0].OK || !res.Results[1].OK {
		t.Fatalf("前两次应放行(第2次仅警告): %+v %+v", res.Results[0], res.Results[1])
	}
	if res.Results[2].OK || !strings.Contains(res.Results[2].Error, "loopguard(batch)") {
		t.Fatalf("第 3 次同签名应被批级 loopguard 拦: %+v", res.Results[2])
	}
	if tt.callCount() != 2 {
		t.Fatalf("第 3 步不应触达工具: %d", tt.callCount())
	}
	// 会话钩子链每步都进（Pre/Post 与成功步对齐）。
	if len(rec.pre) != 3 || len(rec.post) != 2 {
		t.Fatalf("钩子应每步记录: pre=%v post=%v", rec.pre, rec.post)
	}
}

// 会话钩子可拦步（block 通道）。
func TestExecuteBatchHookBlock(t *testing.T) {
	blocked := roTool("t-block")
	env := BatchEnv{Tools: []actool.CoreTool{blocked}, Hooks: blockHooks{}}
	res, err := mustRun(t, env, step("t-block"))
	if err != nil {
		t.Fatalf("批不应失败: %v", err)
	}
	if blocked.callCount() != 0 {
		t.Fatal("钩子拦截后不应触达工具")
	}
	if res.Results[0].OK || !strings.Contains(res.Results[0].Error, "blocked by hook") {
		t.Fatalf("应记钩子拦截: %+v", res.Results[0])
	}
}

// deferred 未解锁不解析；解锁后照常执行。
func TestExecuteBatchDeferredUnlockGate(t *testing.T) {
	def := roTool("mcp__s__tool")
	unlock := actool.NewUnlockSet()
	env := BatchEnv{Tools: []actool.CoreTool{def}, Deferred: []string{"mcp__s__tool"}, Unlock: unlock}
	res, err := mustRun(t, env, step("mcp__s__tool"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Results[0].OK || !strings.Contains(res.Results[0].Error, "未解锁") {
		t.Fatalf("未解锁 deferred 应被拒: %+v", res.Results[0])
	}
	if def.callCount() != 0 {
		t.Fatal("未解锁不应触达工具")
	}
	unlock.Add("mcp__s__tool")
	if res2, err2 := mustRun(t, env, step("mcp__s__tool")); err2 != nil || !res2.Results[0].OK {
		t.Fatalf("解锁后应执行: %v %+v", err2, res2)
	}
}

// schema 校验失败记步错误（FR-04.5 同款）。
func TestExecuteBatchSchemaValidation(t *testing.T) {
	strict := actool.Build(actool.Spec{
		Name: "strict", Description: "strict schema",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}, "required": []string{"q"}},
		ReadOnly:    func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, acperm.Context) acperm.Decision { return acperm.Allowed() },
		Run: func(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			return actool.Text("done"), nil
		},
	})
	env := BatchEnv{Tools: []actool.CoreTool{strict}}
	// ValidateInput 是宽校验（不查未声明字段），类型违规必拦：q 声明 string 传数字。
	res, err := mustRun(t, env, BatchStep{Tool: "strict", Args: json.RawMessage(`{"q":123}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Results[0].OK || !strings.Contains(res.Results[0].Error, "invalid tool input") {
		t.Fatalf("schema 类型违规应步级拒绝: %+v", res.Results[0])
	}
}

// batch_tools 工具本体：结构化请求进 ExecuteBatch；未知顶层字段拒绝。
func TestBatchToolsToolShape(t *testing.T) {
	tool := NewBatchToolsTool(BatchEnv{Tools: []actool.CoreTool{roTool("t1")}})
	if tool.Name() != "batch_tools" || tool.IsReadOnly(nil) {
		t.Fatalf("batch_tools 应存在且保守声明为非只读")
	}
	res, err := tool.Call(context.Background(), json.RawMessage(`{"steps":[{"tool":"t1","args":{}}]}`), nil)
	if err != nil || !strings.Contains(resText(res), `"ok":true`) {
		t.Fatalf("合法批量应执行: %v %s", err, resText(res))
	}
	if res2, err2 := tool.Call(context.Background(), json.RawMessage(`{"steps":[],"extra":1}`), nil); err2 != nil || !res2.IsError || !strings.Contains(resText(res2), "参数非法") {
		t.Fatalf("未知顶层字段应拒绝: %v %s", err2, resText(res2))
	}
}

// --- helpers ---

func step(name string) BatchStep { return BatchStep{Tool: name, Args: json.RawMessage(`{}`)} }

func resText(r actool.Result) string { return r.Flatten() }

type errBoomType struct{}

func (errBoomType) Error() string { return "boom" }

var errBoom = errBoomType{}

// recHooks 把 batchRecorder 适配为 harness.HookRunner（Stop 走零值）。
type recHooks struct{ *batchRecorder }

func (r recHooks) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

type blockHooks struct{}

func (blockHooks) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	return true, "测试拦截", nil
}
func (blockHooks) PostToolUse(context.Context, string, []byte, []byte, bool) {}
func (blockHooks) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}
