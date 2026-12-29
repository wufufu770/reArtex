package server

// ---------- auditor 合并闸裁决岗（方案 v4.1 §3）----------
//
// internal/sod 的合并闸管线把「模糊动作」交到这里；本文件负责把请求变成一次
// 快模型裁决：
//   - 并发闸 cap 2（复用 normalizer 的 sema 形态；排队在超时闸之外）；
//   - 同 (tool, payload_digest, scope_digest) 裁决缓存——同字节重试零成本；
//   - 模型走 role_policy 的 `auditor` lane（快模型），未配置回活动 profile；
//   - 输出是严格 JSON 工具调用（sod_auditor_verdict），malformed 直接按错误
//     返回（由种类 fallback 兜底，绝不猜）；
//   - suggest_category 落建议队列（best-effort），采纳后沉淀为种类行。
//
// 与 normalizer 的关系：规整器退役（enforce 态不再调用），本岗是链内唯一的
// LLM 裁决阶段。裁决可用性故障不再等于硬墙——链侧按种类 fallback（默认转
// 人工 ask）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/internal/sodpolicy"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// ---------- 并发闸（形态照抄 normalizerSema）----------

// cap 6（v6 B1 提量）：快模型批量裁决吞吐 ≈ 20+ 次/分钟，覆盖渗透峰值。
var auditorSema = make(chan struct{}, 6)

// ---------- 失败分类与有界重试（SD-5）----------
//
// 一次抖动不再等于一次拒绝。auditor 是链内唯一的 LLM 阶段，网关偶发 5xx、
// 首字节超时、以及输出形态抖动（tool_uses 少一个/多一个、JSON 少个逗号）都属
// 「可能只是抖了」；而 provider 不可用（配置问题）与 verdict 非法（理解问题）
// 重试也没有对象——重试只会把同一份输出再要一遍。
//
// 口径：
//   - 最大尝试 2（首发 + 1 次重试）；
//   - 单次上限 90s 不变（30s 已被实证不够：网关默认开思考）；
//   - 总预算 120s（外层 context.WithTimeout）：第二次只能用剩余额度，
//     不允许「90s × 2 = 180s」这种累加；
//   - 只在快速失败时重试（首败耗时 < 20s）：慢失败重试等于把 90s 变 180s，
//     而 worker 在单次裁决上等 3 分钟没有意义；
//   - 退避 600ms + 0~300ms 抖动：6 路并发槽同时重试时错开，不一起撞网关；
//   - 排队等槽时调用方取消、调用方 ctx 已取消/超时 —— 不重试（结构上在重试
//     循环之前就返回了）。
//
// 失败仍返回 error（链侧既有 auditorFallback 按种类兜底，默认转人工 ask），
// 只有成功才入缓存：本卡不改任何判决语义，也不把失败改成放行。

// auditorFailureKind 是一次尝试失败的分类（重试决策与观测共用）。
type auditorFailureKind string

const (
	auditorFailNone     auditorFailureKind = "" // 成功
	auditorFailProvider auditorFailureKind = "provider_unavailable"
	auditorFailStream   auditorFailureKind = "stream"          // 流式失败/网关错误/超时
	auditorFailShape    auditorFailureKind = "tool_uses"       // tool_uses 不是恰好 1 个契约调用
	auditorFailParse    auditorFailureKind = "json_parse"      // 工具入参不是合法 JSON
	auditorFailVerdict  auditorFailureKind = "verdict_invalid" // verdict 不在 pass|deny|ask
)

// retryable 给出该失败是否值得再试一次（与耗时无关的那一半判据）。
func (k auditorFailureKind) retryable() bool {
	switch k {
	case auditorFailStream, auditorFailShape, auditorFailParse:
		return true
	}
	return false
}

// auditorRetryPolicy 是有界重试的全部参数（值语义，测试可整体替换）。
type auditorRetryPolicy struct {
	MaxAttempts      int           // 最大尝试次数（首发 + 重试）
	AttemptBudget    time.Duration // 单次尝试上限
	TotalBudget      time.Duration // 外层总预算（含退避）
	BackoffBase      time.Duration // 重试前基线退避
	BackoffJitter    time.Duration // 额外随机抖动上限（0..jitter）
	RetryIfFailUnder time.Duration // 只有「首败耗时 < 此值」才重试
}

// auditorDefaultRetryPolicy 是生产取值：2 次 / 90s / 120s / 600ms+300ms / 20s。
func auditorDefaultRetryPolicy() auditorRetryPolicy {
	return auditorRetryPolicy{
		MaxAttempts:      2,
		AttemptBudget:    90 * time.Second,
		TotalBudget:      120 * time.Second,
		BackoffBase:      600 * time.Millisecond,
		BackoffJitter:    300 * time.Millisecond,
		RetryIfFailUnder: 20 * time.Second,
	}
}

// backoff 返回两次尝试之间要等的时长：基线 + [0, jitter] 的均匀抖动。
func (p auditorRetryPolicy) backoff() time.Duration {
	d := p.BackoffBase
	if p.BackoffJitter > 0 {
		d += time.Duration(rand.Int63n(int64(p.BackoffJitter) + 1))
	}
	return d
}

// auditorAttemptFn 执行一次尝试并把失败归类（成功时 kind 为 auditorFailNone）。
type auditorAttemptFn func(actx context.Context, attempt int) (sod.AuditorVerdict, auditorFailureKind, error)

// runAuditorAttempts 跑有界重试，返回最后一次尝试的结果（失败即 error）。
//
// 预算是「整条调用」的：bctx 以 TotalBudget 起算，每次尝试从 bctx 派生
// AttemptBudget 的子 ctx ⇒ 第二次尝试只能用剩余额度；剩余不够一次退避时直接
// 放弃，不再白等。调用方 ctx 取消/超时一律不重试。
func runAuditorAttempts(ctx context.Context, pol auditorRetryPolicy, fn auditorAttemptFn) (sod.AuditorVerdict, error) {
	if err := ctx.Err(); err != nil {
		return sod.AuditorVerdict{}, fmt.Errorf("auditor 调用前调用方已取消: %w", err)
	}
	bctx, cancel := context.WithTimeout(ctx, pol.TotalBudget)
	defer cancel()

	var lastErr error
	for attempt := 1; attempt <= pol.MaxAttempts; attempt++ {
		if attempt > 1 && bctx.Err() != nil {
			break // 总预算已耗完：不再发起新尝试
		}
		actx, acancel := context.WithTimeout(bctx, pol.AttemptBudget)
		startedAt := time.Now()
		v, kind, err := fn(actx, attempt)
		acancel()
		if err == nil {
			return v, nil
		}
		lastErr = err
		if !kind.retryable() || attempt >= pol.MaxAttempts {
			break
		}
		if time.Since(startedAt) >= pol.RetryIfFailUnder {
			break // 慢失败不重试（把 90s 变 180s 没有意义）
		}
		if ctx.Err() != nil {
			break // 调用方已取消/超时
		}
		wait := pol.backoff()
		if dl, ok := bctx.Deadline(); ok && time.Until(dl) <= wait {
			break // 预算不够一次退避
		}
		t := time.NewTimer(wait)
		select {
		case <-bctx.Done():
			t.Stop()
			return sod.AuditorVerdict{}, lastErr
		case <-t.C:
		}
	}
	return sod.AuditorVerdict{}, lastErr
}

// auditorSuggestCapAdjust / auditorSuggestCategory 是裁决里两条可选建议的形状。
type auditorSuggestCapAdjust struct {
	Category     string `json:"category"`
	SuggestedCap int    `json:"suggested_cap"`
	Reason       string `json:"reason"`
}

type auditorSuggestCategory struct {
	Name    string `json:"name"`
	Pattern string `json:"pattern"`
	Action  string `json:"action"`
	Reason  string `json:"reason"`
}

// auditorParsed 是一次成功解析的结果（裁决 + 可选建议）。
type auditorParsed struct {
	Verdict    sod.AuditorVerdict
	SuggestCap *auditorSuggestCapAdjust
	SuggestCat *auditorSuggestCategory
}

// ---------- 裁决缓存 ----------

type auditorCacheEntry struct {
	verdict sod.AuditorVerdict
	at      time.Time
}

type auditorCache struct {
	mu      sync.Mutex
	entries map[string]auditorCacheEntry
	// AUDIT-CACHE-FIFO-1：确定性 FIFO 淘汰序（替代随机 map 遍历删除），
	// 不增熵、命中率稳定；仅用于容量满时老化，裁决语义与 key/TTL 逐字不变。
	order []string
}

const auditorCacheMax = 4096

func newAuditorCache() *auditorCache {
	return &auditorCache{entries: map[string]auditorCacheEntry{}, order: make([]string, 0, 64)}
}

func (c *auditorCache) key(req sod.AuditorRequest) string {
	return req.ToolName + "\x00" + req.PayloadDigest + "\x00" + req.ScopeDigest
}

func (c *auditorCache) get(k string) (sod.AuditorVerdict, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok {
		return sod.AuditorVerdict{}, false
	}
	// 范围一变（scope_digest 进键）自然失效；这里只做 TTL 兜底。
	if time.Since(e.at) > 30*time.Minute {
		delete(c.entries, k)
		return sod.AuditorVerdict{}, false
	}
	e.verdict.DecidedBy = "cache"
	return e.verdict, true
}

func (c *auditorCache) put(k string, v sod.AuditorVerdict) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[k]; !exists {
		c.order = append(c.order, k)
	}
	c.entries[k] = auditorCacheEntry{verdict: v, at: time.Now()}
	// 容量满时按插入序淘汰最旧项；TTL 已删除的占位序项直接跳过。
	for len(c.entries) > auditorCacheMax && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if _, ok := c.entries[oldest]; ok {
			delete(c.entries, oldest)
		}
	}
	// 防止长期 TTL 删除导致 order 无界增长。
	if len(c.order) > auditorCacheMax*2 {
		kept := c.order[len(c.order)-auditorCacheMax:]
		c.order = append(make([]string, 0, auditorCacheMax), kept...)
	}
}

// ---------- 裁决岗 ----------

// auditorPrompt 是裁决岗的系统提示词（内置兜底；DB 可覆盖，见 auditorPromptOf）。
const auditorPrompt = `你是渗透测试平台的审计裁决岗（auditor）。平台把一次待裁决的工具调用交给你，你的职责：判断这次调用是否【有利于漏洞挖掘且在授权范围内】，据此给出裁决。

裁决哲学（v6，用户拍板）：
- **渗透测试的绝大部分动作都该放行**：探测、扫描、枚举、指纹、目录遍历（低速率）、爬取、情报查询、漏洞探测 payload——只要目标是授权范围内或公开情报源，一律 pass。
- **只有三类必须 ask（人工确认）**：① 对目标系统的写入（上传/创建资源/改配置）；② 爆破类（登录爆破/高速率暴破）；③ 授权边界变更（root_domain/公司级扩权）。删除/破坏类到不了你这里（锁定基线硬拦）。
- **deny 只用于**：明显与任务无关的乱窜（探测平台自身、无关第三方）、以及有凭据外传/数据外泄痕迹的调用。
- exploit_relevance 字段：判断该调用对漏洞挖掘的相关度（high=直接探测/验证漏洞面，medium=信息收集铺垫，none=与挖掘无关）——none 且不在情报源语义里的调用才考虑 deny。

原则（按序）：
1. 锁定基线（删除/破坏、平台凭据、平台自身配置）永远到不了你这里。
2. 不确定就 ask，但「不确定」的门槛是三类人工动作之外的真实疑点——不要把正常的渗透探测当成疑点。
3. deny 必须给可读理由与改道建议。
4. 高危疑似（凭据外传、破坏征兆、平台内省）→ anomaly_flag=true 并说明。
5. 反复裁决同一形状时用 suggest_category 沉淀为拦截种类。

输出契约：恰好一次 sod_auditor_verdict 工具调用。verdict 只能是 pass|deny|ask；reason 用中文一句话；pass 时 target_hint 给出目标；exploit_relevance 填 high|medium|none。`

// auditorVerdictSchema 是裁决的工具调用契约。
func auditorVerdictSchema() llm.ToolSchema {
	return llm.ToolSchema{
		Name:        "sod_auditor_verdict",
		Description: "提交一次审计裁决",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"verdict":           map[string]any{"type": "string", "enum": []string{"pass", "deny", "ask"}},
				"reason_code":       map[string]any{"type": "string"},
				"reason":            map[string]any{"type": "string"},
				"category":          map[string]any{"type": "string"},
				"target_hint":       map[string]any{"type": "string"},
				"exploit_relevance": map[string]any{"type": "string", "enum": []string{"high", "medium", "none"}},
				"anomaly_flag":      map[string]any{"type": "boolean"},
				"anomaly_reason":    map[string]any{"type": "string"},
				"suggest_cap_adjust": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"category":      map[string]any{"type": "string"},
						"suggested_cap": map[string]any{"type": "integer"},
						"reason":        map[string]any{"type": "string"},
					},
				},
				"suggest_category": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":    map[string]any{"type": "string"},
						"pattern": map[string]any{"type": "string"},
						"action":  map[string]any{"type": "string", "enum": []string{"hard_deny", "ask", "auditor", "pass"}},
						"reason":  map[string]any{"type": "string"},
					},
				},
			},
			"required": []string{"verdict", "reason"},
		},
	}
}

// auditorCategoriesSummary 把种类表压成提示词摘要行（v4.1 §10-F4e：控制 prompt 体积）。
func (s *Server) auditorCategoriesSummary() string {
	cats, _ := s.sodCategoriesSnapshot()
	if len(cats) == 0 {
		return "（种类表为空——全部调用由你裁量）"
	}
	var b strings.Builder
	for _, c := range cats {
		if !c.Enabled {
			continue
		}
		marker := ""
		if c.Locked {
			marker = "🔒"
		}
		fmt.Fprintf(&b, "%s%s：动作=%s", marker, c.Name, c.Action)
		if c.CapPerTask > 0 {
			fmt.Fprintf(&b, "（每任务上限 %d）", c.CapPerTask)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// sodAuditorAdjudicator 是装配进 ChainDeps.Adjudicator 的裁决入口。
func (s *Server) sodAuditorAdjudicator(ctx context.Context, req sod.AuditorRequest) (sod.AuditorVerdict, error) {
	s.auditorCacheOnce.Do(func() {
		if s.auditorCache == nil {
			s.auditorCache = newAuditorCache()
		}
	})
	k := s.auditorCache.key(req)
	if v, ok := s.auditorCache.get(k); ok {
		return v, nil
	}

	pol := auditorDefaultRetryPolicy()

	select {
	case auditorSema <- struct{}{}:
		defer func() { <-auditorSema }()
	case <-ctx.Done():
		// 等槽期间调用方已取消：不重试（重试也无槽可用）。
		return sod.AuditorVerdict{}, fmt.Errorf("等待 auditor 并发槽时调用方取消: %w", ctx.Err())
	}

	prov, ok := s.auditorProvider()
	if !ok || prov == nil {
		// 没有可重试的对象（provider 根本没解析出来）⇒ 立即返回，不浪费预算。
		// 但仍然留痕：否则「auditor 一直不可用」与「auditor 从未被调用」在账面
		// 上无法区分；attempt=0 表示这次调用没走到模型。
		return sod.AuditorVerdict{}, s.auditorAttemptFailed(req, auditorFailProvider, 0, pol.MaxAttempts,
			errors.New("auditor 模型不可用"), 0)
	}

	// 任务上下文（goal/类别）——查不到就从简。
	goal := ""
	if t, ok := s.m.Task(fmt.Sprintf("%d", req.TaskID)); ok && t != nil {
		goal = trunc(t.Goal, 200)
	}
	userPayload, _ := json.Marshal(map[string]any{
		"tool":           req.ToolName,
		"payload":        req.PayloadPreview,
		"reason":         req.Reason,
		"task_id":        req.TaskID,
		"task_goal":      goal,
		"category_table": s.auditorCategoriesSummary(),
	})

	temp := 0.0
	llmReq := llm.CompletionRequest{
		System:   []string{s.auditorPromptText()},
		Messages: []llm.Message{llm.UserText(string(userPayload))},
		Tools:    []llm.ToolSchema{auditorVerdictSchema()},
		// 4096（v9-batch1e）：网关默认开思考，1024 会被 thinking 吃光（同规整器教训）
		MaxTokens:   4096,
		Temperature: &temp,
		// 同 normalizer（v9-batch1e）：不强制 disabled，避免网关禁思考空响应。
	}
	// AUDITOR-SESSION-CACHE-1：在重试闭包内注入稳定 session id，保持唯一入口
	// runAuditorAttempts(ctx, pol, ...) 的既有白盒契约与重试预算不变。
	out, err := runAuditorAttempts(ctx, pol, func(actx context.Context, attempt int) (sod.AuditorVerdict, auditorFailureKind, error) {
		return s.auditorAttempt(transcript.WithSessionID(actx, "auditor"), prov, req, llmReq, pol, attempt)
	})
	if err != nil {
		// 失败仍上抛（不缓存、不改成放行）：链侧既有 auditorFallback 按种类兜底，
		// 默认转人工 ask。本卡只把「一次抖动」变成「再试一次」。
		return sod.AuditorVerdict{}, err
	}
	if out.Reason == "" {
		out.Reason = "（auditor 未给理由）"
	}
	s.auditorCache.put(k, out)
	return out, nil
}

// auditorAttempt 是一次尝试：一次模型调用 + 输出解析；成功时顺带落建议队列。
// 失败一律 log + llm_records（带 attempt），并返回分类供重试决策。
func (s *Server) auditorAttempt(actx context.Context, prov llm.Provider, req sod.AuditorRequest, llmReq llm.CompletionRequest, pol auditorRetryPolicy, attempt int) (sod.AuditorVerdict, auditorFailureKind, error) {
	// 重入标记：auditor 自己的模型调用不得再进链（每次尝试都带，重试也不例外）。
	actx = sod.WithReentrancy(actx)
	started := time.Now()
	acc := llm.NewAccumulator()
	var streamErr error
	for ev, err := range prov.Stream(actx, llmReq) {
		if err != nil {
			streamErr = err
			break
		}
		acc.Add(ev)
	}
	latency := int(time.Since(started) / time.Millisecond)
	if streamErr == nil {
		streamErr = actx.Err()
	}
	if streamErr != nil {
		return sod.AuditorVerdict{}, auditorFailStream, s.auditorAttemptFailed(req, auditorFailStream,
			attempt, pol.MaxAttempts, fmt.Errorf("auditor 模型调用失败: %w", streamErr), latency)
	}
	parsed, kind, perr := auditorParseVerdict(acc.Message())
	if perr != nil {
		return sod.AuditorVerdict{}, kind, s.auditorAttemptFailed(req, kind, attempt, pol.MaxAttempts, perr, latency)
	}
	parsed.Verdict.LatencyMs = latency
	s.recordAuditorLLM(req, parsed.Verdict, latency, attempt, pol.MaxAttempts)
	s.queueAuditorSuggestions(req, parsed)
	return parsed.Verdict, auditorFailNone, nil
}

// auditorParseVerdict 把一次模型输出解析成裁决（纯函数，便于打桩验收）。
// 三类「输出形态」失败此前完全静默（tool_uses 缺失/多余、JSON 解析失败、
// verdict 非法）：这里只负责分类与造错，日志与账目由 auditorAttemptFailed 统一补。
func auditorParseVerdict(msg llm.Message) (auditorParsed, auditorFailureKind, error) {
	uses := msg.ToolUses()
	if len(uses) != 1 || uses[0].Name != "sod_auditor_verdict" {
		return auditorParsed{}, auditorFailShape, fmt.Errorf("auditor 输出不合规（tool_uses=%d）", len(uses))
	}
	var raw struct {
		Verdict          string                   `json:"verdict"`
		ReasonCode       string                   `json:"reason_code"`
		Reason           string                   `json:"reason"`
		ExploitRelevance string                   `json:"exploit_relevance"`
		Category         string                   `json:"category"`
		TargetHint       string                   `json:"target_hint"`
		AnomalyFlag      bool                     `json:"anomaly_flag"`
		AnomalyReason    string                   `json:"anomaly_reason"`
		SuggestCapAdjust *auditorSuggestCapAdjust `json:"suggest_cap_adjust"`
		SuggestCategory  *auditorSuggestCategory  `json:"suggest_category"`
	}
	if err := json.Unmarshal(uses[0].Input, &raw); err != nil {
		return auditorParsed{}, auditorFailParse, fmt.Errorf("auditor JSON 解析失败: %w", err)
	}
	verdict := strings.ToLower(strings.TrimSpace(raw.Verdict))
	if verdict != "pass" && verdict != "deny" && verdict != "ask" {
		return auditorParsed{}, auditorFailVerdict, fmt.Errorf("auditor verdict 非法: %q", raw.Verdict)
	}
	out := sod.AuditorVerdict{
		Verdict:          verdict,
		ExploitRelevance: strings.TrimSpace(raw.ExploitRelevance),
		ReasonCode:       firstNonEmptyStr(raw.ReasonCode, "auditor_"+verdict),
		Reason:           strings.TrimSpace(raw.Reason),
		Category:         strings.TrimSpace(raw.Category),
		TargetHint:       strings.TrimSpace(raw.TargetHint),
		AnomalyFlag:      raw.AnomalyFlag,
		AnomalyReason:    strings.TrimSpace(raw.AnomalyReason),
		DecidedBy:        "auditor",
	}
	return auditorParsed{Verdict: out, SuggestCap: raw.SuggestCapAdjust, SuggestCat: raw.SuggestCategory}, auditorFailNone, nil
}

// queueAuditorSuggestions 落建议队列（best-effort；v4.1 §3 观察建议循环）。
// 只在裁决成功时调用一次——与缓存同口径：失败不产生建议。
func (s *Server) queueAuditorSuggestions(req sod.AuditorRequest, p auditorParsed) {
	if p.SuggestCap != nil && p.SuggestCap.Category != "" {
		sc := p.SuggestCap
		cap := sc.SuggestedCap
		if cap < 0 {
			cap = 0
		}
		if cap > 500 {
			cap = 500
		}
		name := fmt.Sprintf("[cap] %s → %d", sc.Category, cap)
		evidence := []map[string]any{{
			"task_id": req.TaskID, "tool": req.ToolName,
			"payload_digest": req.PayloadDigest, "preview": req.PayloadPreview,
		}}
		if err := s.m.pg.CreateSodCategorySuggestion(name, "cap", sc.Reason, "pass", sc.Reason, evidence); err != nil {
			log.Printf("[auditor] cap 建议落库失败（忽略）: %v", err)
		}
	}
	if p.SuggestCat != nil && p.SuggestCat.Name != "" {
		sc := p.SuggestCat
		action := sc.Action
		if action != sodpolicy.CategoryActionHardDeny && action != sodpolicy.CategoryActionAsk &&
			action != sodpolicy.CategoryActionAuditor && action != sodpolicy.CategoryActionPass {
			action = sodpolicy.CategoryActionPass
		}
		evidence := []map[string]any{{
			"task_id": req.TaskID, "tool": req.ToolName,
			"payload_digest": req.PayloadDigest, "preview": req.PayloadPreview,
		}}
		if err := s.m.pg.CreateSodCategorySuggestion(sc.Name, "custom", sc.Pattern, action, sc.Reason, evidence); err != nil {
			log.Printf("[auditor] 建议落库失败（忽略）: %v", err)
		}
	}
}

// recordNormalizerFailure 是 ChainDeps.OnNormalizerEvent 的落点（方案 v9.2
// §3.5-F3）：规整器失败补记 llm_records（worker=normalizer，与 auditor 治理线
// 同口径）。此前该通道只落 sod 的 reason_code——llm_records 里规整线一片空白，
// 「malformed 有多少、都长什么样」无法从账面回答。失败不吞，落库失败也忽略。
func (s *Server) recordNormalizerFailure(ev sod.NormalizerEvent) {
	body, _ := json.Marshal(map[string]any{
		"kind": ev.Kind, "tool": ev.ToolName, "task_id": ev.TaskID,
	})
	if err := s.m.pg.InsertLLMRecord(&db.LLMRecord{
		Worker: "normalizer", Model: "normalizer-lane", Status: "error",
		Error: trunc(ev.Detail, 200), LatencyMs: int(ev.LatencyMs),
		RawResponse: string(body),
	}); err != nil {
		log.Printf("[sod] 规整器失败记录落库失败（忽略）: %v", err)
	}
}

// auditorAttemptFailed 记录一次失败尝试：日志 + llm_records（带 attempt），
// 并原样返回错误供上抛。此前 tool_uses 缺失、JSON 解析失败、verdict 非法三类
// 只 return error——不 log、不记账，出问题时账面完全看不见。
func (s *Server) auditorAttemptFailed(req sod.AuditorRequest, kind auditorFailureKind, attempt, maxAttempts int, cause error, latencyMs int) error {
	log.Printf("[auditor] 第 %d/%d 次尝试失败（kind=%s，可重试=%v）: %v",
		attempt, maxAttempts, kind, kind.retryable(), cause)
	s.recordAuditorFailure(req, kind, attempt, maxAttempts, cause, latencyMs)
	return cause
}

// recordAuditorFailure 把失败的裁决调用也记进 llm_records（不然黑盒）。
// kind/attempt/attempts 一并入账：重试救回多少次、哪种失败最常出现才查得出来。
func (s *Server) recordAuditorFailure(req sod.AuditorRequest, kind auditorFailureKind, attempt, maxAttempts int, cause error, latencyMs int) {
	if s.m == nil || s.m.pg == nil {
		// 没有库时只留日志：记账失败不得把裁决流程打崩（provider 不可用这条
		// 分支以前不触库，加了记账后必须有这层兜底）。
		return
	}
	body, _ := json.Marshal(map[string]any{
		"tool": req.ToolName, "reason": req.Reason, "error": cause.Error(),
		"kind": string(kind), "attempt": attempt, "attempts": maxAttempts,
	})
	if err := s.m.pg.InsertLLMRecord(&db.LLMRecord{
		Worker: "auditor", Model: "auditor-lane", Status: "error",
		Error: trunc(cause.Error(), 200), LatencyMs: latencyMs,
		RawResponse: string(body),
	}); err != nil {
		log.Printf("[auditor] llm_records 落库失败（忽略）: %v", err)
	}
}

// recordAuditorLLM 把裁决调用记进 llm_records（可观测性：v4 §5-1 的教训）。
func (s *Server) recordAuditorLLM(req sod.AuditorRequest, v sod.AuditorVerdict, latencyMs, attempt, maxAttempts int) {
	// llm_records 的口径是模型通道审计；auditor 通道记 worker=auditor。
	// 失败不吞——但也不影响裁决。
	body, _ := json.Marshal(map[string]any{
		"tool": req.ToolName, "verdict": v.Verdict, "reason": v.Reason,
		"reason_code": v.ReasonCode, "anomaly": v.AnomalyFlag,
		"attempt": attempt, "attempts": maxAttempts,
	})
	err := s.m.pg.InsertLLMRecord(&db.LLMRecord{
		Worker: "auditor", Model: "auditor-lane", Status: "ok",
		LatencyMs: latencyMs, RawResponse: string(body),
	})
	if err != nil {
		log.Printf("[auditor] llm_records 落库失败（忽略）: %v", err)
	}
}

// auditorPromptText 取裁决提示词：DB 提示词目录优先（CurrentPrompt，与
// 规整器 sodNormalizerPrompt 同机制），回落内置。
func (s *Server) auditorPromptText() string {
	if ag, err := s.m.pg.GetAgentByKey(sodpolicy.AuditorAgentKey); err == nil && ag != nil {
		if body, err := s.m.pg.CurrentPrompt(ag.ID); err == nil && strings.TrimSpace(body) != "" {
			return body
		}
	}
	return auditorPrompt
}

// auditorProvider 解析 auditor lane 的 provider（形态照抄 sodProviderFunc：
// lane 优先 → 活动 profile → engine 全局 provider；复用同一 provider 缓存，
// 不另造限流器）。
func (s *Server) auditorProvider() (llm.Provider, bool) {
	if pol, ok := s.roleLanePolicy("auditor"); ok {
		// 必须带 lane 的 primary_model 解析（E1 变体）：不带模型的 providerForProfile
		// 会落 profile 默认模型——实测重推理模型不吐 tool_use，auditor 裁决全部
		// 解析失败（tool_uses=0）→ 每次都转人工。
		if prov, _, pok := s.providerForProfileModel(pol.PrimaryID, pol.PrimaryModel); pok && prov != nil {
			return prov, true
		}
		log.Printf("[role-policy] auditor lane 的 profile #%d(%s) 不可用，回退活动 profile", pol.PrimaryID, pol.PrimaryModel)
	}
	if p, err := s.m.pg.ActiveProfile(); err == nil && p != nil {
		if prov, _, ok := s.providerForProfile(p.ID); ok && prov != nil {
			return prov, true
		}
	}
	s.cfgMu.Lock()
	prov := s.llmProv
	s.cfgMu.Unlock()
	return prov, prov != nil
}

func firstNonEmptyStr(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
