package agent

// G-03 工具 schema 指纹测试（卡面验收三条 + 指纹单元）：
//  1. 参数 key 顺序不同但语义相同 ⇒ 指纹相同；描述差一个字符 ⇒ 指纹不同；
//  2. 工具增删 ⇒ 指纹变化；InvalidateAssembly() 后下一轮必为未命中；
//  3. 解锁 skill-gated MCP 工具 ⇒ 指纹变化；seedUnlockFromHistory 重放后与
//     直接解锁的指纹一致。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/permission"
)

// fakeTool 是最小 CoreTool 桩：Name/Description/InputSchema 即指纹全部输入。
type fakeTool struct {
	name, desc string
	schema     map[string]any
}

func (f fakeTool) Name() string        { return f.name }
func (f fakeTool) Description() string { return f.desc }
func (f fakeTool) Prompt() string      { return "" }
func (f fakeTool) InputSchema() map[string]any {
	return f.schema
}
func (f fakeTool) IsReadOnly(json.RawMessage) bool      { return true }
func (f fakeTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (f fakeTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}
func (f fakeTool) Call(_ context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	return actool.Result{}, nil
}

func TestSchemaFingerprintKeyOrderAndWhitespaceInsensitive(t *testing.T) {
	a, err := SchemaFingerprint([]toolSchemaDigest{
		{Name: "t", Description: "d", Parameters: json.RawMessage(`{"type":"object", "properties":{"cmd":{"type":"string"},"timeout":{"type":"integer"}}}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 语义相同：key 顺序不同 + 空白不同。
	b, err := SchemaFingerprint([]toolSchemaDigest{
		{Name: "t", Description: "d", Parameters: json.RawMessage(`{"properties":{"timeout":{"type":"integer"},"cmd":{"type":"string"}},"type":"object"}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("key 顺序/空白不同不应改变指纹:\n%s\n%s", a, b)
	}
	// 描述差一个字符 ⇒ 指纹不同（卡面验收 #3 后半）。
	c, _ := SchemaFingerprint([]toolSchemaDigest{{Name: "t", Description: "d2", Parameters: json.RawMessage(`{"type":"object"}`)}})
	d, _ := SchemaFingerprint([]toolSchemaDigest{{Name: "t", Description: "d3", Parameters: json.RawMessage(`{"type":"object"}`)}})
	if c == d {
		t.Fatal("描述差一个字符应改变指纹")
	}
	// 工具名不同 ⇒ 指纹不同（同名集合按名排序后编码）。
	e, _ := SchemaFingerprint([]toolSchemaDigest{{Name: "t2", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}})
	f, _ := SchemaFingerprint([]toolSchemaDigest{{Name: "t1", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}})
	if e == f {
		t.Fatal("工具名不同应改变指纹")
	}
	// 集合顺序无关：同两工具换顺序 ⇒ 同指纹。
	g1, _ := SchemaFingerprint([]toolSchemaDigest{
		{Name: "a", Description: "1", Parameters: json.RawMessage(`{}`)},
		{Name: "b", Description: "2", Parameters: json.RawMessage(`{}`)},
	})
	g2, _ := SchemaFingerprint([]toolSchemaDigest{
		{Name: "b", Description: "2", Parameters: json.RawMessage(`{}`)},
		{Name: "a", Description: "1", Parameters: json.RawMessage(`{}`)},
	})
	if g1 != g2 {
		t.Fatal("集合顺序无关性破坏")
	}
}

func TestSchemaFingerprintAugmentInputs(t *testing.T) {
	tools := []actool.CoreTool{
		fakeTool{name: "Bash", desc: "run", schema: map[string]any{"type": "object", "properties": map[string]any{"cmd": map[string]any{"type": "string"}}}},
		fakeTool{name: "Read", desc: "read", schema: map[string]any{"type": "object"}},
	}
	// map 遍历无序，但规范化必须吃掉 map 顺序 ⇒ 两次结果恒等。
	fp1, n1, err := AugmentToolsFingerprint(tools, nil)
	if err != nil || n1 != 2 {
		t.Fatalf("fp1: %v n=%d", err, n1)
	}
	fp2, _, err := AugmentToolsFingerprint(tools, nil)
	if err != nil || fp1 != fp2 {
		t.Fatalf("无变化两次指纹应相同: %s vs %s (%v)", fp1, fp2, err)
	}
	// 增删一个工具 ⇒ 指纹变化（卡面验收 #1）。
	fpAdd, _, _ := AugmentToolsFingerprint(append(tools, fakeTool{name: "Grep", desc: "grep", schema: map[string]any{"type": "object"}}), nil)
	if fpAdd == fp1 {
		t.Fatal("增工具应改变指纹")
	}
	// 描述差一个字符 ⇒ 指纹变化。
	tools[0] = fakeTool{name: "Bash", desc: "run2", schema: tools[0].InputSchema()}
	fpDesc, _, _ := AugmentToolsFingerprint(tools, nil)
	if fpDesc == fp1 {
		t.Fatal("描述变化应改变指纹")
	}
}

func TestSchemaFingerprintUnlockBoundary(t *testing.T) {
	tools := []actool.CoreTool{fakeTool{name: "Bash", desc: "run", schema: map[string]any{"type": "object"}}}
	fpLocked, _, err := AugmentToolsFingerprint(tools, actool.NewUnlockSet())
	if err != nil {
		t.Fatal(err)
	}
	// 解锁一个 skill-gated MCP 工具 ⇒ 指纹变化（卡面验收 #2 前半）。
	fpUnlocked, _, err := AugmentToolsFingerprint(tools, actool.NewUnlockSet("mcp__nmap__scan"))
	if err != nil {
		t.Fatal(err)
	}
	if fpLocked == fpUnlocked {
		t.Fatal("解锁状态应参与指纹")
	}
	// 解锁集合顺序无关。
	fpUnlocked2, _, _ := AugmentToolsFingerprint(tools, actool.NewUnlockSet("mcp__x__a", "mcp__x__b"))
	fpUnlocked3, _, _ := AugmentToolsFingerprint(tools, actool.NewUnlockSet("mcp__x__b", "mcp__x__a"))
	if fpUnlocked2 != fpUnlocked3 {
		t.Fatal("解锁集合顺序不应改变指纹")
	}
	// seedUnlockFromHistory 重放 ⇒ 与直接解锁一致（卡面验收 #2 后半）。
	msgs := []llm.Message{llm.UserText("开工"), {Role: llm.RoleAssistant, Content: []llm.ContentBlock{{
		Type:  llm.BlockToolUse,
		Name:  "Skill",
		Input: json.RawMessage(`{"name":"recon-skill"}`),
	}}}}
	replayed := actool.NewUnlockSet()
	seedUnlockFromHistory(msgs, func(skill string) {
		// 平台侧 Skill→MCP 的映射不在这里展开；重放路径只证明「同一解锁集合
		// ⇒ 同一指纹」。直接解锁等价集合。
		replayed.Add("mcp__nmap__scan")
	})
	fpReplay, _, err := AugmentToolsFingerprint(tools, replayed)
	if err != nil {
		t.Fatal(err)
	}
	if fpReplay != fpUnlocked {
		t.Fatalf("重放解锁后的指纹应与直接解锁一致:\n%s\n%s", fpReplay, fpUnlocked)
	}
}

func TestFingerprintAssemblyHitMissAndGen(t *testing.T) {
	clearWarnSeen(t)
	key := "schemafp-hitmiss"
	tools := func() []actool.CoreTool {
		return []actool.CoreTool{fakeTool{name: "Bash", desc: "run", schema: map[string]any{"type": "object"}}}
	}
	schemaFPs.invalidate() // 隔离其他用例留下的 seen
	fingerprintAssembly(key, tools(), nil)
	fingerprintAssembly(key, tools(), nil)
	st := SnapshotSchemaFingerprintStats()[key]
	if st.Hits != 1 || st.Misses != 1 {
		t.Fatalf("首轮未命中+次轮命中: hits=%d misses=%d", st.Hits, st.Misses)
	}
	if st.ToolsCount != 1 || len(st.FP8) != 8 {
		t.Fatalf("观测应带 tools_count 与前 8 位指纹: %+v", st)
	}
	// 工具面变化 ⇒ 未命中。
	changed := []actool.CoreTool{fakeTool{name: "Bash", desc: "run-v2", schema: map[string]any{"type": "object"}}}
	fingerprintAssembly(key, changed, nil)
	st = SnapshotSchemaFingerprintStats()[key]
	if st.Misses != 2 || st.Hits != 1 {
		t.Fatalf("描述变化后应未命中: hits=%d misses=%d", st.Hits, st.Misses)
	}
	// InvalidateAssembly() ⇒ generation +1 ⇒ 下一轮必为未命中（卡面验收 #1 尾）。
	InvalidateAssembly()
	fingerprintAssembly(key, changed, nil)
	st = SnapshotSchemaFingerprintStats()[key]
	if st.Misses != 3 {
		t.Fatalf("InvalidateAssembly 后应未命中: hits=%d misses=%d", st.Hits, st.Misses)
	}
	// gen 未变 + 工具面复原 ⇒ 再命中。
	fingerprintAssembly(key, changed, nil)
	if st = SnapshotSchemaFingerprintStats()[key]; st.Hits != 2 {
		t.Fatalf("同代同面应命中: hits=%d misses=%d", st.Hits, st.Misses)
	}
}
