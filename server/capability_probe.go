// 模型无关能力契约的证明式探测与只读视图（D 组 4A，0.18.258）。
//
// 与 server/thinking_fallback.go 同一条「证明式写入」语义：
//   - 只在真实 400 参数拒绝或真实响应证据出现后，才往 model_capabilities 写行；
//     探测失败（DB 故障、错误体不可判、信号不足）一律只记日志，不改变当前请求的
//     参数、结果或错误返回；
//   - 能力判定完全依据响应/错误体里的字段名与 usage/signature 证据，**不按模型名
//     硬编码策略**，不读 thinkingRegistry，不参与 Tier-0 判定；
//   - 本文件是纯观察者：newCapabilityProbeProvider 包装 llm.Provider 时只旁路抄录
//     证明，不剥离参数、不重试、不改流；父会话负责在 provider 链与路由总表接线。
//
// 契约事实极性见 db/model_capabilities.go：probe_400 = 该特性被网关拒收（其中
// reasoning_unsupported 即「推理参数不受支持」这一负向事实）；probe_response =
// 该特性在真实响应中得到证实。

package server

import (
	"context"
	"database/sql"
	"errors"
	"iter"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// capabilityProof 是一条待落库的能力证明；Evidence 只存命中的标记名，不存原始
// 错误体或响应体（避免把 URL/凭据/用户内容写进日志或数据库）。
type capabilityProof struct {
	Capability string
	Provenance string
	Evidence   string
}

// capabilityRejectionMarkers 把真实 400 错误体里的参数名映射到能力白名单。
// 排序即判定顺序（先具体后一般）；不出现任何模型名或模型名 pattern。
var capabilityRejectionMarkers = []struct {
	Capability string
	Markers    []string
}{
	{db.CapabilityReasoningUnsupported, []string{
		"reasoning_effort", "output_config.effort", "reasoning_budget",
		"thinking_budget", "budget_tokens", "reasoning", "thinking",
	}},
	{db.CapabilityCacheControl, []string{
		"cache_control", "cache_creation_input_tokens", "cache_read_input_tokens", "prompt_cache",
	}},
	{db.CapabilityStructuredOutput, []string{
		"json_schema", "response_format", "structured_output",
	}},
	{db.CapabilityParallelToolUse, []string{
		"parallel_tool_calls", "parallel_tool_use", "disable_parallel_tool_use",
	}},
	{db.CapabilityPreserveThinking, []string{
		"preserve_thinking", "thought_signature", "thinking_signature",
	}},
}

var (
	cacheUsageProofRe    = regexp.MustCompile(`"(?:cache_read_input_tokens|cache_creation_input_tokens|cached_tokens)"\s*:\s*[1-9]`)
	thinkingBlockProofRe = regexp.MustCompile(`"type"\s*:\s*"thinking"`)
	thinkingSigProofRe   = regexp.MustCompile(`"signature"\s*:\s*"[^"]+"`)
)

// isStatus400Error 复用 thinking_fallback.go 的 norma 状态码正则，仅认 400。
func isStatus400Error(err error) bool {
	if err == nil {
		return false
	}
	m := status400Re.FindStringSubmatch(err.Error())
	return m != nil && m[1] == "00"
}

// classifyCapabilityProof 从真实 400 / 真实响应体中抽取能力证明。
// 返回顺序稳定、无重复；证据不足时返回空切片（绝不按模型名猜测）。
func classifyCapabilityProof(err error, responseBody []byte) []capabilityProof {
	var out []capabilityProof
	seen := map[string]bool{}
	add := func(capability, provenance, evidence string) {
		key := capability + "|" + provenance
		if seen[key] || !db.ValidCapabilityProofPair(capability, provenance) {
			return
		}
		seen[key] = true
		out = append(out, capabilityProof{Capability: capability, Provenance: provenance, Evidence: evidence})
	}

	if isStatus400Error(err) {
		lowered := strings.ToLower(err.Error())
		for _, g := range capabilityRejectionMarkers {
			for _, marker := range g.Markers {
				if strings.Contains(lowered, marker) {
					add(g.Capability, db.ProvenanceProbe400, marker)
					break
				}
			}
		}
		return out
	}

	if err == nil && len(responseBody) > 0 {
		if cacheUsageProofRe.Match(responseBody) {
			add(db.CapabilityCacheControl, db.ProvenanceProbeResponse, "cache_usage")
		}
		if thinkingBlockProofRe.Match(responseBody) && thinkingSigProofRe.Match(responseBody) {
			add(db.CapabilityPreserveThinking, db.ProvenanceProbeResponse, "thinking_signature")
		}
	}
	return out
}

// ApplyCapabilityProbeResult 把一次真实探测的原始错误/响应分类并证明式落库。
// 返回写入的契约条数与首个落库错误；该函数不改变调用方任何请求行为。
func ApplyCapabilityProbeResult(pg *db.DB, profile, endpoint, model string, err error, responseBody []byte) (int, error) {
	if pg == nil {
		return 0, nil
	}
	proofs := classifyCapabilityProof(err, responseBody)
	written := 0
	var firstErr error
	for _, p := range proofs {
		if e := pg.RecordProvenModelCapability(profile, endpoint, model, p.Capability, p.Provenance); e != nil {
			if firstErr == nil {
				firstErr = e
			}
			log.Printf("[capability_probe] 证明落库失败（capability=%s provenance=%s）: %v", p.Capability, p.Provenance, e)
			continue
		}
		written++
	}
	return written, firstErr
}

// capabilityProbeProvider 是 llm.Provider 的只读观察包装：透传 Complete/Stream
// 的一切参数、事件与错误，仅从真实 400 与真实响应中抄录能力证明。
type capabilityProbeProvider struct {
	inner                    llm.Provider
	pg                       *db.DB
	profile, endpoint, model string
}

// newCapabilityProbeProvider 构造证明式探测观察者（供父会话接入 provider 链）。
// inner 为 nil 时返回 nil，不改变既有构造语义。
func newCapabilityProbeProvider(inner llm.Provider, pg *db.DB, profile, endpoint, model string) llm.Provider {
	if inner == nil {
		return nil
	}
	return &capabilityProbeProvider{inner: inner, pg: pg, profile: profile, endpoint: endpoint, model: model}
}

// 证明式写入去重账：同一 (profile, endpoint, model, capability, provenance)
// 在 TTL 内只写一次，避免观察者接入 provider 热链后每次 LLM 调用都 upsert。
// 纯观测缓存，不参与任何能力判定；失败不写缓存，下轮可重试。
type capabilityProofKey struct {
	profile, endpoint, model, capability, provenance string
}

const (
	capabilityProofMemoTTL = 10 * time.Minute
	capabilityProofMemoMax = 4096
)

var (
	capabilityProofMemoMu   sync.Mutex
	capabilityProofMemo     = map[capabilityProofKey]time.Time{}
	capabilityProofInflight = map[capabilityProofKey]bool{} // 在途写独占，消除 Seen→写库→Mark 竞态
)

func capabilityProofSeenLocked(k capabilityProofKey, now time.Time) bool {
	at, ok := capabilityProofMemo[k]
	return ok && now.Sub(at) < capabilityProofMemoTTL
}

func capabilityProofSeen(k capabilityProofKey, now time.Time) bool {
	capabilityProofMemoMu.Lock()
	defer capabilityProofMemoMu.Unlock()
	return capabilityProofSeenLocked(k, now)
}

func capabilityProofMarkLocked(k capabilityProofKey, now time.Time) {
	if len(capabilityProofMemo) >= capabilityProofMemoMax {
		for key, at := range capabilityProofMemo {
			if now.Sub(at) >= capabilityProofMemoTTL {
				delete(capabilityProofMemo, key)
			}
		}
		for len(capabilityProofMemo) >= capabilityProofMemoMax {
			var oldest capabilityProofKey
			var oldestAt time.Time
			for key, at := range capabilityProofMemo {
				if oldestAt.IsZero() || at.Before(oldestAt) {
					oldest, oldestAt = key, at
				}
			}
			delete(capabilityProofMemo, oldest)
		}
	}
	capabilityProofMemo[k] = now
}

func capabilityProofMark(k capabilityProofKey, now time.Time) {
	capabilityProofMemoMu.Lock()
	defer capabilityProofMemoMu.Unlock()
	capabilityProofMarkLocked(k, now)
}

// capabilityProofClaim 在同一把锁下完成「判重 + 占位」：TTL 内或已有在途写时
// 直接返回 false；否则标记在途并返回 done(success)，由调用方无论成功失败都调用
// done 释放占位（仅成功才写去重账，失败下轮可重试）。并发同 key 只会有一个写者。
func capabilityProofClaim(k capabilityProofKey, now time.Time) (bool, func(bool)) {
	capabilityProofMemoMu.Lock()
	if capabilityProofInflight[k] || capabilityProofSeenLocked(k, now) {
		capabilityProofMemoMu.Unlock()
		return false, nil
	}
	capabilityProofInflight[k] = true
	capabilityProofMemoMu.Unlock()
	return true, func(success bool) {
		capabilityProofMemoMu.Lock()
		defer capabilityProofMemoMu.Unlock()
		delete(capabilityProofInflight, k)
		if success {
			capabilityProofMarkLocked(k, now)
		}
	}
}

func (p *capabilityProbeProvider) record(proofs ...capabilityProof) {
	if p.pg == nil || len(proofs) == 0 {
		return
	}
	now := time.Now()
	for _, proof := range proofs {
		if !db.ValidCapabilityProofPair(proof.Capability, proof.Provenance) {
			continue
		}
		key := capabilityProofKey{p.profile, p.endpoint, p.model, proof.Capability, proof.Provenance}
		claimed, done := capabilityProofClaim(key, now)
		if !claimed {
			continue
		}
		// 单语句写库判重：在途占位管进程内并发，PK 冲突条款管跨进程 / 多实例并发；
		// 仅当行不存在或已过期时才真正写入并返回 1，活动证明不重复写。
		if err := p.pg.EnsureModelCapabilities(); err != nil {
			log.Printf("[capability_probe] 能力契约表未就绪（capability=%s provenance=%s）: %v",
				proof.Capability, proof.Provenance, err)
			done(false)
			continue
		}
		var inserted int
		err := p.pg.QueryRow(`INSERT INTO model_capabilities
			(profile, endpoint, model, capability, provenance, last_verified, expires)
			VALUES ($1,$2,$3,$4,$5, now(), $6)
			ON CONFLICT (profile, endpoint, model, capability) DO UPDATE
				SET provenance=EXCLUDED.provenance, last_verified=now(), expires=EXCLUDED.expires
				WHERE model_capabilities.expires IS NULL OR model_capabilities.expires <= now()
			RETURNING 1`,
			p.profile, p.endpoint, p.model, proof.Capability, proof.Provenance,
			now.Add(db.DefaultModelCapabilityTTL)).Scan(&inserted)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[capability_probe] 证明落库失败（capability=%s provenance=%s evidence=%s）: %v",
				proof.Capability, proof.Provenance, proof.Evidence, err)
			done(false)
			continue
		}
		done(true)
	}
}

func (p *capabilityProbeProvider) observeError(err error) {
	if err == nil || p.pg == nil {
		return
	}
	p.record(classifyCapabilityProof(err, nil)...)
}

func (p *capabilityProbeProvider) observeResponse(msg llm.Message, usage llm.Usage) {
	if p.pg == nil {
		return
	}
	if usage.CacheReadTokens > 0 || usage.CacheWriteTokens > 0 {
		p.record(capabilityProof{Capability: db.CapabilityCacheControl, Provenance: db.ProvenanceProbeResponse, Evidence: "usage.cache_tokens"})
	}
	for _, b := range msg.Content {
		if (b.Type == llm.BlockThinking && b.Signature != "") || b.ThoughtSignature != "" {
			p.record(capabilityProof{Capability: db.CapabilityPreserveThinking, Provenance: db.ProvenanceProbeResponse, Evidence: "message.signature"})
			return
		}
	}
}

// Complete 原样透传，失败时只按真实 400 记一条负向证明。
func (p *capabilityProbeProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	msg, finish, usage, err := p.inner.Complete(ctx, req)
	if err != nil {
		p.observeError(err)
	} else {
		p.observeResponse(msg, usage)
	}
	return msg, finish, usage, err
}

// Stream 逐事件原样透传；仅在流结束后按 usage / signature 证据记正向证明，
// 或首事件前真实 400 记负向证明。任何观测动作都不打断流、不重放。
func (p *capabilityProbeProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		var usage llm.Usage
		signatureSeen := false
		for ev, err := range p.inner.Stream(ctx, req) {
			if err != nil {
				p.observeError(err)
			} else {
				usage.MergeEcho(ev.Usage)
				if ev.Type == llm.SEThinkingSignature || ev.Type == llm.SEToolUseSignature {
					signatureSeen = true
				}
			}
			if !yield(ev, err) {
				return
			}
		}
		if signatureSeen {
			p.record(capabilityProof{Capability: db.CapabilityPreserveThinking, Provenance: db.ProvenanceProbeResponse, Evidence: "stream.signature"})
		}
		if usage.CacheReadTokens > 0 || usage.CacheWriteTokens > 0 {
			p.record(capabilityProof{Capability: db.CapabilityCacheControl, Provenance: db.ProvenanceProbeResponse, Evidence: "stream.cache_tokens"})
		}
	}
}

// registerCapabilityRoutes 由父会话在 server/server.go 路由总表接线。
// 只暴露只读 GET，不接受任何写入/清除请求（写入只走证明式探测路径）。
func (s *Server) registerCapabilityRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/settings/model-capabilities", s.getModelCapabilities)
}

// getModelCapabilities 是 GET /api/settings/model-capabilities 的只读 handler：
// 支持按 profile/endpoint/model/capability 过滤，并回显能力白名单。
func (s *Server) getModelCapabilities(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	capability := q.Get("capability")
	if capability != "" && !db.ValidModelCapability(capability) {
		writeErr(w, 400, "未知 capability: "+capability)
		return
	}
	rows, err := pg.ModelCapabilities(q.Get("profile"), q.Get("endpoint"), q.Get("model"), capability)
	if err != nil {
		writeErr(w, 500, "读取模型能力契约失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"capabilities": rows,
		"whitelist":    db.ModelCapabilityWhitelist(),
		"provenances":  db.ModelCapabilityProvenances(),
	})
}
