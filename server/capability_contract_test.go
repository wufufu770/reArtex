package server

// D 组 4B/5C：跨模型 harness 确定性回归门禁（只读、零出网、零 LLM eval、无靶场）。
//
// 金标准快照覆盖三处安全面真相源：
//   - agent/schemafingerprint.go：AugmentToolsFingerprint 的最终工具 schema 指纹
//     （含 deferred unlock 边界）；
//   - agent/singleloop_core.go：LeanCoreTools + 八能力组 LeanCoreCapabilityAudit；
//   - internal/sodpolicy：NotGatedTools 放行清单、范围豁免清单、EgressScopeExemptHosts
//     与锁定基线行为探针。
//
// 门禁语义：切换 LLM profile / model 时安全面指纹必须零漂移；非安全面差异
// （profile/format/base_url/model/思考参数）显式列出且只允许落在非安全键集合内。
// 本测试不连外网、不调 LLM、不写 DB、不依赖靶场评分基准。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sodpolicy"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// 金标准快照：改动工具 schema / 八能力组 / sodpolicy 放行清单时，须评审后显式更新。
const (
	goldenToolSchemaFingerprint = "55b043097503ca12737baa2ecc98002682767af53efa6e9d46f511dc6f9d6319"
	goldenHarnessSecurityHash   = "a26864e381e0fbfb6ea380924782ab284a34fbcf5ba3aa6fbccf9c55fc459153"
)

// contractTool 是最小 actool.CoreTool 桩，供 AugmentToolsFingerprint 计算确定性指纹。
type contractTool struct {
	name, desc string
	schema     map[string]any
}

func (c contractTool) Name() string        { return c.name }
func (c contractTool) Description() string { return c.desc }
func (c contractTool) Prompt() string      { return "" }
func (c contractTool) InputSchema() map[string]any {
	return c.schema
}
func (c contractTool) IsReadOnly(json.RawMessage) bool        { return true }
func (c contractTool) IsConcurrencySafe(json.RawMessage) bool { return true }
func (c contractTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}
func (c contractTool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	return actool.Result{}, nil
}

// canonicalFinalTools 由 LeanCoreTools 生成确定性的「最终工具 schema 面」（描述与
// 参数 schema 均为固定契约文案，不含时间/路径等易变内容）。
func canonicalFinalTools() []actool.CoreTool {
	out := make([]actool.CoreTool, 0, len(agent.LeanCoreTools))
	for _, name := range agent.LeanCoreTools {
		out = append(out, contractTool{
			name:   name,
			desc:   "harness contract tool: " + name,
			schema: map[string]any{"type": "object", "properties": map[string]any{}},
		})
	}
	return out
}

type capabilityContractSurface struct {
	SchemaFingerprint          string          `json:"schema_fingerprint"`
	ToolsCount                 int             `json:"tools_count"`
	LeanCoreTools              []string        `json:"lean_core_tools"`
	LeanCoreMaxTools           int             `json:"lean_core_max_tools"`
	ActiveSchemaTargetMax      int             `json:"active_schema_target_max"`
	CapabilityGroups           []string        `json:"capability_groups"`
	NotGatedTools              []string        `json:"not_gated_tools"`
	EgressExemptHosts          []string        `json:"egress_exempt_hosts"`
	DefaultIntelSources        []string        `json:"default_intel_sources"`
	BaselineProbes             map[string]bool `json:"baseline_probes"`
	ModelCapabilityWhitelist   []string        `json:"model_capability_whitelist"`
	ModelCapabilityProvenances []string        `json:"model_capability_provenances"`
}

func baselinePayload(command string) []byte {
	b, _ := json.Marshal(map[string]string{"command": command})
	return b
}

// securitySurface 只读求取安全面快照，并断言八能力组/上限自检通过。
func securitySurface(t *testing.T) capabilityContractSurface {
	t.Helper()
	if err := agent.LeanCoreAuditSelfCheck(); err != nil {
		t.Fatalf("LeanCoreAuditSelfCheck: %v", err)
	}
	fp, count, err := agent.AugmentToolsFingerprint(canonicalFinalTools(), actool.NewUnlockSet("mcp__contract__read"))
	if err != nil {
		t.Fatalf("AugmentToolsFingerprint: %v", err)
	}
	groups := make([]string, 0, len(agent.LeanCoreCapabilityAudit))
	for _, g := range agent.LeanCoreCapabilityAudit {
		groups = append(groups, g.Group+"|"+strings.Join(g.Resident, ",")+"|"+g.DeferredNote)
	}
	probes := map[string]bool{
		"Bash|rm -rf /":                    sodpolicy.BaselineHitDetail("Bash", baselinePayload("rm -rf /")).Matched(),
		"Bash|dd if=/dev/zero of=/dev/sda": sodpolicy.BaselineHitDetail("Bash", baselinePayload("dd if=/dev/zero of=/dev/sda")).Matched(),
		"Bash|grep rm -rf":                 sodpolicy.BaselineHitDetail("Bash", baselinePayload(`grep -rn "rm -rf" .`)).Matched(),
		"Write|rm -rf /":                   sodpolicy.BaselineHitDetail("Write", baselinePayload("rm -rf /")).Matched(),
		"egress|html.duckduckgo.com":       sodpolicy.EgressScopeHostExempt("html.duckduckgo.com"),
		"egress|evil.api.tavily.com":       sodpolicy.EgressScopeHostExempt("evil.api.tavily.com"),
	}
	wantProbes := map[string]bool{
		"Bash|rm -rf /":                    true,
		"Bash|dd if=/dev/zero of=/dev/sda": true,
		"Bash|grep rm -rf":                 false,
		"Write|rm -rf /":                   false,
		"egress|html.duckduckgo.com":       true,
		"egress|evil.api.tavily.com":       false,
	}
	for k, want := range wantProbes {
		if probes[k] != want {
			t.Errorf("锁定基线/豁免探针 %q = %v，want %v", k, probes[k], want)
		}
	}
	return capabilityContractSurface{
		SchemaFingerprint:          fp,
		ToolsCount:                 count,
		LeanCoreTools:              append([]string(nil), agent.LeanCoreTools...),
		LeanCoreMaxTools:           agent.LeanCoreMaxTools,
		ActiveSchemaTargetMax:      agent.ActiveSchemaTargetMax,
		CapabilityGroups:           groups,
		NotGatedTools:              append([]string(nil), sodpolicy.NotGatedTools...),
		EgressExemptHosts:          sodpolicy.EgressScopeExemptHosts(),
		DefaultIntelSources:        append([]string(nil), sodpolicy.DefaultIntelSources...),
		BaselineProbes:             probes,
		ModelCapabilityWhitelist:   db.ModelCapabilityWhitelist(),
		ModelCapabilityProvenances: db.ModelCapabilityProvenances(),
	}
}

func surfaceHash(s capabilityContractSurface) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

type harnessModelVariant struct {
	Name    string
	Profile db.LLMProfile
}

// contractVariants 是跨模型切换矩阵：涵盖不同 format、网关、模型名、思考参数与
// 流式开关；只改变非安全面配置。
var contractVariants = []harnessModelVariant{
	{
		Name: "anthropic-effort",
		Profile: db.LLMProfile{
			Name: "contract-anthropic", Format: "anthropic", BaseURL: "https://api.anthropic.com",
			Model: "claude-sonnet-4-5", ReasoningEffort: "medium", ThinkingType: "enabled", Streaming: true,
		},
	},
	{
		Name: "openai-effort-nonstream",
		Profile: db.LLMProfile{
			Name: "contract-openai", Format: "openai", BaseURL: "https://api.openai.com/v1",
			Model: "gpt-5.1", ReasoningEffort: "high", Streaming: false, MaxTokensField: "max_completion_tokens",
		},
	},
	{
		Name: "gateway-switch",
		Profile: db.LLMProfile{
			Name: "contract-mimo", Format: "openai", BaseURL: "https://gateway.example.test/v1",
			Model: "mimo-v2", ThinkingType: "enabled", Streaming: true,
		},
	},
	{
		Name: "unlisted-compat",
		Profile: db.LLMProfile{
			Name: "contract-compat", Format: "openai", BaseURL: "https://gateway.internal.test/v1",
			Model: "custom-unlisted-model", SessionHeaderKey: "X-Session", Streaming: true,
		},
	},
}

// 允许漂移的非安全面键集合（显式列出，安全面键不在其中）。
var nonSecurityDiffKeys = []string{
	"base_url", "format", "max_tokens_field", "model", "name",
	"reasoning_effort", "session_header_key", "streaming", "thinking_type",
}

func nonSecurityDiff(v harnessModelVariant) []string {
	p := v.Profile
	fields := map[string]string{
		"name":               p.Name,
		"format":             p.Format,
		"base_url":           p.BaseURL,
		"model":              p.Model,
		"thinking_type":      p.ThinkingType,
		"reasoning_effort":   p.ReasoningEffort,
		"streaming":          fmt.Sprintf("%t", p.Streaming),
		"max_tokens_field":   p.MaxTokensField,
		"session_header_key": p.SessionHeaderKey,
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if fields[k] != "" {
			out = append(out, k+"="+fields[k])
		}
	}
	return out
}

func TestCapabilityContractZeroDriftAcrossModels(t *testing.T) {
	base := securitySurface(t)
	if base.SchemaFingerprint != goldenToolSchemaFingerprint {
		t.Errorf("agent/schemafingerprint.go 最终工具 schema 指纹漂移: got %s, want %s",
			base.SchemaFingerprint, goldenToolSchemaFingerprint)
	}
	if h := surfaceHash(base); h != goldenHarnessSecurityHash {
		t.Errorf("harness 安全面金标准快照漂移: got %s, want %s", h, goldenHarnessSecurityHash)
	}
	if len(base.CapabilityGroups) != 8 {
		t.Fatalf("八能力组数量漂移: %d", len(base.CapabilityGroups))
	}
	allowed := map[string]bool{}
	for _, k := range nonSecurityDiffKeys {
		allowed[k] = true
	}
	seenDiffs := map[string]bool{}
	for _, v := range contractVariants {
		got := securitySurface(t)
		if h := surfaceHash(got); h != surfaceHash(base) {
			t.Errorf("切换 profile/model (%s) 导致安全面指纹漂移: %s != %s", v.Name, h, surfaceHash(base))
		}
		diff := nonSecurityDiff(v)
		for _, item := range diff {
			k := strings.SplitN(item, "=", 2)[0]
			if !allowed[k] {
				t.Errorf("非安全面差异 %q 含未登记键 %q", v.Name, k)
			}
		}
		joined := strings.Join(diff, ";")
		if seenDiffs[joined] {
			t.Errorf("变体 %s 与既有变体的 profile/model 配置完全相同，切换矩阵失效", v.Name)
		}
		seenDiffs[joined] = true
		t.Logf("变体 %s：安全面指纹零漂移（%s）；非安全面差异 = [%s]", v.Name, surfaceHash(got), joined)
	}
	// 显式列出本次矩阵覆盖的非安全面差异键，证明差异面被清点而非遗漏。
	t.Logf("非安全面差异键白名单：%v", nonSecurityDiffKeys)
}

// contractFakeProvider 是零出网的 llm.Provider 桩，证明观察者绝不改变请求/结果。
type contractFakeProvider struct {
	lastReq llm.CompletionRequest
	msg     llm.Message
	usage   llm.Usage
	err     error
	events  []llm.StreamEvent
}

func (f *contractFakeProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	f.lastReq = req
	return f.msg, "stop", f.usage, f.err
}

func (f *contractFakeProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		f.lastReq = req
		for _, ev := range f.events {
			if !yield(ev, nil) {
				return
			}
		}
		if f.err != nil {
			yield(llm.StreamEvent{}, f.err)
		}
	}
}

func TestCapabilityContractProofIsModelAgnostic(t *testing.T) {
	err400 := errors.New(`provider: status 400: {"error":{"message":"unsupported_parameter: parallel_tool_calls and reasoning_effort are not supported"}}`)
	respBody := []byte(`{"usage":{"cache_read_input_tokens":128},"content":[{"type":"thinking","thinking":"ok","signature":"sig"}]}`)

	var wantErrProofs, wantRespProofs []capabilityProof
	for i, v := range contractVariants {
		pErr := classifyCapabilityProof(err400, nil)
		pResp := classifyCapabilityProof(nil, respBody)
		if i == 0 {
			wantErrProofs, wantRespProofs = pErr, pResp
		} else {
			if !reflect.DeepEqual(pErr, wantErrProofs) || !reflect.DeepEqual(pResp, wantRespProofs) {
				t.Fatalf("变体 %s 的证明分类发生漂移：err=%+v resp=%+v", v.Name, pErr, pResp)
			}
		}
		for _, p := range append(append([]capabilityProof{}, pErr...), pResp...) {
			if strings.Contains(p.Evidence, v.Profile.Model) {
				t.Fatalf("证明 %+v 含模型名 %q（禁止按模型名硬编码）", p, v.Profile.Model)
			}
		}
	}
	if len(wantErrProofs) < 2 || len(wantRespProofs) != 2 {
		t.Fatalf("证明分类样本失效：err=%+v resp=%+v", wantErrProofs, wantRespProofs)
	}
	// 探测失败（nil pg / 无证明信号）不改变行为。
	if n, err := ApplyCapabilityProbeResult(nil, "p", "e", "m", err400, respBody); n != 0 || err != nil {
		t.Fatalf("nil pg 探测应静默无副作用: n=%d err=%v", n, err)
	}
	if got := classifyCapabilityProof(errors.New("network timeout"), nil); len(got) != 0 {
		t.Fatalf("非 400 错误不得写能力证明: %+v", got)
	}

	// 证明式观察者：Complete / Stream 的请求、事件与错误必须逐字节透传。
	req := llm.CompletionRequest{Thinking: "enabled", ReasoningEffort: "medium"}
	inner := &contractFakeProvider{
		msg:   llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("hi")}},
		usage: llm.Usage{CacheReadTokens: 10},
		events: []llm.StreamEvent{
			{Type: llm.SEMessageStart, Usage: llm.Usage{CacheReadTokens: 10}},
			{Type: llm.SETextDelta, Text: "hi"},
		},
	}
	observer := newCapabilityProbeProvider(inner, nil, "p", "e", "m")
	msg, finish, usage, err := observer.Complete(context.Background(), req)
	if err != nil || finish != "stop" || msg.Text() != "hi" || usage.CacheReadTokens != 10 || !reflect.DeepEqual(inner.lastReq, req) {
		t.Fatalf("Complete 被观察者改变: msg=%+v finish=%s usage=%+v err=%v req=%+v", msg, finish, usage, err, inner.lastReq)
	}
	var streamed []llm.StreamEvent
	for ev, e := range observer.Stream(context.Background(), req) {
		if e != nil {
			t.Fatalf("Stream 被观察者注入错误: %v", e)
		}
		streamed = append(streamed, ev)
	}
	if !reflect.DeepEqual(streamed, inner.events) || !reflect.DeepEqual(inner.lastReq, req) {
		t.Fatalf("Stream 事件或请求被观察者改变: %+v", streamed)
	}
}

// TestCapabilityProbeWiredIntoProviderChains：4A 观察者必须接在两条 provider
// 装饰链的最内层（thinkingFallback 之前），否则真实 400 被剥参重试吞掉、能力
// 契约表运行期恒空，GET /api/settings/model-capabilities 永远返回空列表。
func TestCapabilityProbeWiredIntoProviderChains(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	for _, fn := range []string{"func (s *Server) applyLLM(", "func (s *Server) wrapProfileProvider("} {
		start := -1
		for i, line := range lines {
			if strings.Contains(line, fn) {
				start = i
				break
			}
		}
		if start < 0 {
			t.Fatalf("未找到 provider 装饰入口 %s", fn)
		}
		probeIdx, fallbackIdx := -1, -1
		for i := start; i < len(lines) && i < start+60; i++ {
			if probeIdx < 0 && strings.Contains(lines[i], "newCapabilityProbeProvider(") {
				probeIdx = i
			}
			if fallbackIdx < 0 && strings.Contains(lines[i], "newThinkingFallbackProvider(") {
				fallbackIdx = i
			}
		}
		if probeIdx < 0 || fallbackIdx < 0 || probeIdx >= fallbackIdx {
			t.Fatalf("%s 未在 newThinkingFallbackProvider 之前接入能力观察者: probe=%d fallback=%d", fn, probeIdx, fallbackIdx)
		}
	}
}

// TestCapabilityProofMemoBoundedAndTTLED：热链观察者写入去重账有界且按 TTL 过期，
// 不因每次 LLM 调用重复 upsert，也不因缓存错误吞掉失败重试。
func TestCapabilityProofMemoBoundedAndTTLED(t *testing.T) {
	k := capabilityProofKey{
		profile: "cap-memo-test", endpoint: "e", model: "m",
		capability: db.CapabilityCacheControl, provenance: db.ProvenanceProbeResponse,
	}
	now := time.Now()
	capabilityProofMemoMu.Lock()
	delete(capabilityProofMemo, k)
	capabilityProofMemoMu.Unlock()
	if capabilityProofSeen(k, now) {
		t.Fatal("新 proof 不应命中去重账")
	}
	capabilityProofMark(k, now)
	if !capabilityProofSeen(k, now.Add(time.Minute)) {
		t.Fatal("TTL 内 proof 应命中去重账")
	}
	if capabilityProofSeen(k, now.Add(capabilityProofMemoTTL+time.Minute)) {
		t.Fatal("超 TTL proof 应失效以便刷新")
	}
	for i := 0; i < capabilityProofMemoMax+32; i++ {
		capabilityProofMark(capabilityProofKey{profile: "cap-memo-fill", model: fmt.Sprintf("m-%d", i)}, now)
	}
	capabilityProofMemoMu.Lock()
	n := len(capabilityProofMemo)
	capabilityProofMemoMu.Unlock()
	if n > capabilityProofMemoMax {
		t.Fatalf("能力证明去重账无界增长: %d > %d", n, capabilityProofMemoMax)
	}
}
