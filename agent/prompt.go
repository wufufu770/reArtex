package agent

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"text/template"
	"time"
)

// PromptOverride, if set, returns the stored system-prompt template for an agent
// key and whether one exists. The server wires it to the PG agent_prompts table.
// When nil or no override exists, agents use their built-in default prompt — so
// behavior is identical until a user edits a prompt in the UI.
var PromptOverride func(agentKey string) (string, bool)

// PromptSplitWarn, if set, is notified when a prompt template violates the
// stable/dynamic split contract and the renderer degrades instead of refusing
// (G-02：提示词损坏不能阻断会话，但必须可观测)。The server wires it to the
// audit chain; nil (tests / not yet wired) makes the warning a no-op.
var PromptSplitWarn func(agentKey, reason string)

// warnSeen 对同一 agentKey+原因 的降级告警做 1 小时去重——planner 每次图变都会
// 重渲提示词，一个持续违规的覆盖模板不该刷爆审计链。
var warnSeen sync.Map // "agentKey|reason" → time.Time

func emitPromptSplitWarn(agentKey, reason string) {
	if PromptSplitWarn == nil {
		return
	}
	k := agentKey + "|" + reason
	if v, ok := warnSeen.Load(k); ok {
		if t, ok := v.(time.Time); ok && time.Since(t) < time.Hour {
			return
		}
	}
	warnSeen.Store(k, time.Now())
	PromptSplitWarn(agentKey, reason)
}

// Prompt-variable structs — fields mirror each agent's catalog (docs §5a) so a
// user template referencing a catalog variable renders; referencing anything else
// fails template execution and falls back to the built-in default. The Now fields
// are kept for template compatibility, but G-02 stops populating them from call
// sites: {{.Now}} is now rendered ONLY into the dynamic tail segment (fresh
// nowStr() inside renderSystemSplit), never into the cacheable stable prefix.
type PlannerVars struct{ Goal, Scope, AssetSummary, DataDir, Now string }
type WorkerVars struct{ ProxyAddr, WorkerName, DataDir, Now string }
type MainVars struct{ Goal, AssetSummary, FindingsSummary, DataDir, Now string }
type GoalsVars struct{ EngagementDescription, DataDir, Now string }

// nowStr is the server-local wall-clock string exposed as the universal {{.Now}}
// prompt variable. G-02 moved it out of the stable system prefix: it is only
// evaluated when rendering the dynamic tail segment, so the stable prefix stays
// byte-identical across runs/turns and keeps hitting the provider prompt cache.
func nowStr() string { return time.Now().Format("2006-01-02 15:04:05 MST") }

// split 阶段的契约错误（降级路径，见 renderSystemSplit）。
var (
	errEmptyPrompt  = errors.New("prompt 模板为空")
	errNowNotInTail = errors.New("{{.Now}} 出现在模板非末段")
)

// splitParagraphs 按空行切段（纯字符串处理）：连续非空行算一段，段间以空行
// （空白行）分隔。纯空白段丢弃。
func splitParagraphs(tmpl string) []string {
	var out []string
	for _, p := range strings.Split(tmpl, "\n\n") {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// stripNowLines 删除包含 {{.Now}} 的行——违规模板的降级形态：整体当稳定段用，
// 时间信息放弃（宁可没有时间，也不让每次运行的时间戳进缓存前缀）。
func stripNowLines(tmpl string) string {
	var kept []string
	for _, ln := range strings.Split(tmpl, "\n") {
		if strings.Contains(ln, "{{.Now}}") {
			continue
		}
		kept = append(kept, ln)
	}
	return strings.Join(kept, "\n")
}

// splitStableDynamic 分离稳定段模板与动态段模板。约定：模板中的 {{.Now}} 只能
// 出现在最后一个段落（以空行分隔的最后一段）。
//   - 模板没用 {{.Now}}：整段即稳定段（内置模板均属此类——G-02 后内置模板不再
//     引用时间），动态段为空。
//   - 末段含 {{.Now}}：末段是动态段模板（由 renderNowLine 用新鲜时间渲染）。
//   - 非末段含 {{.Now}}：模板不合规 → errNowNotInTail，由调用方降级+告警。
func splitStableDynamic(tmpl string) (stableTmpl, dynTmpl string, err error) {
	paras := splitParagraphs(tmpl)
	if len(paras) == 0 {
		return "", "", errEmptyPrompt
	}
	last := paras[len(paras)-1]
	if !strings.Contains(last, "{{.Now}}") {
		if strings.Contains(tmpl, "{{.Now}}") {
			// {{.Now}} 在模板里、但最后一个非空段不带——即出现在中段：违规。
			return "", "", errNowNotInTail
		}
		// 模板根本没用 {{.Now}}：整段即稳定段，动态段为空。
		return tmpl, "", nil
	}
	for _, p := range paras[:len(paras)-1] {
		if strings.Contains(p, "{{.Now}}") {
			return "", "", errNowNotInTail
		}
	}
	return strings.Join(paras[:len(paras)-1], "\n\n"), last, nil
}

// renderSystemSplit 替代各调用点的 renderSystem + nowStr() 直塞（G-02）：
// 返回 [stable, dynamic] 两段。stable 是可缓存的系统提示词主体（不含 {{.Now}}，
// 同一 agentKey + 同一模板 ⇒ 逐字不变 ⇒ provider prompt 缓存跨轮/跨 run 命中）；
// dynamic 只含时间行（每轮重算），调用方把它追加为缓存边界之外的最后一段。
//
// 本函数不让会话失败（降级非拒绝）：
//   - 模板违规（errNowNotInTail）→ 稳定段 = 去掉 {{.Now}} 行后的模板，动态段
//     丢弃，emitPromptSplitWarn 留痕；
//   - 稳定段渲染失败（越目录变量等）→ 沿用 renderSystem 的旧回退链：def 模板
//     → def 原文，绝不带半渲染的提示词上路；
//   - 动态段渲染失败 → 只丢动态段，稳定段不受影响，同样留痕。
//
// 返回的 warn 是首个降级原因（测试/调用方可断言；常规调用方可忽略）。
func renderSystemSplit(agentKey, def string, vars any) (stable, dynamic string, warn error) {
	tmpl := def
	if PromptOverride != nil {
		if t, ok := PromptOverride(agentKey); ok && t != "" {
			tmpl = t
		}
	}
	stableTmpl, dynTmpl, serr := splitStableDynamic(tmpl)
	if serr != nil {
		warn = serr
		emitPromptSplitWarn(agentKey, "prompt 稳定/动态分离降级: "+serr.Error())
		stableTmpl, dynTmpl = stripNowLines(tmpl), ""
	}
	stable, rerr := renderTmpl(stableTmpl, vars)
	if rerr != nil {
		// DB 模板坏了（如引用越目录变量）→ 回退代码默认模板，再不行回原文。
		if warn == nil {
			warn = rerr
		}
		stable, rerr = renderTmpl(def, vars)
		if rerr != nil {
			stable = def
		}
	}
	dynamic = ""
	if dynTmpl != "" {
		// 动态段只渲染时间行：nowStr() 只在这里调用，新鲜时间每轮重算。
		d, derr := renderTmpl(dynTmpl, map[string]any{"Now": nowStr()})
		if derr != nil {
			dwarn := fmt.Errorf("动态段渲染失败: %w", derr)
			if warn == nil {
				warn = dwarn
			}
			emitPromptSplitWarn(agentKey, "prompt 动态段渲染失败，已丢弃动态段: "+derr.Error())
		} else {
			dynamic = d
		}
	}
	return stable, dynamic, warn
}

// renderSystem 兼容包装：G-02 后渲染走 renderSystemSplit（稳定/动态两段），本
// 函数把两段按原顺序拼回整段文本，供仍需单字符串的旧调用面（含既有测试）使用。
func renderSystem(agentKey, def string, vars any) string {
	stable, dynamic, _ := renderSystemSplit(agentKey, def, vars)
	if dynamic == "" {
		return stable
	}
	return stable + "\n\n" + dynamic
}

func renderTmpl(tmpl string, vars any) (string, error) {
	t, err := template.New("p").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}
