package agent

// arch/1.4 三段式上下文固化——canonical 核心工具 schema 与 prefixHash。
//
// prefixHash = sha256(system_prompt(稳定段) + canonical_core_tools_schema)
//   - system_prompt 只取缓存断点之前的稳定段（动态尾块不参与）；
//   - canonical_core_tools_schema = SchemaFingerprint(按字典序核心工具的
//     Name/Description/规范化 InputSchema + 排序后的 deferred 名单块)，
//     复用 agent/schemafingerprint.go 的规范化口径，任意输入顺序 ⇒ 同一指纹；
//   - 同任务内 schema 漂移（即使工具名集合一字未变）立即改变 prefixHash ⇒
//     WARN + 有界计数 + observePrefixSignature 归因，由 llm_prefix_usage 旁写。
//   - 纯观测：不改任何请求字节、缓存控制头或安全判定；schema 序列化失败走
//     fail-closed 的确定性错误摘要，绝不退化成「只按工具名哈希」的弱指纹。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/agentcore"
	actool "github.com/Autumn-27/norma/tool"
)

// deferredBoundaryKey 是 deferred 名单在 canonical schema 指纹里的伪工具名：
// 脱ferred 名单块进缓存前缀（既有 cache 友好点），解锁不改 tools 数组也不改
// 名单块；名单本身变动必然改变 prefixHash。
const deferredBoundaryKey = "__deferred_tools__"

// canonicalCoreTools 返回按名称字典序稳定序列化的核心工具集（nil/空名剔除；
// 同名时按单工具 canonical schema 摘要定序，保证与输入顺序完全无关）。
// 不原地改动输入切片。
func canonicalCoreTools(tools []actool.CoreTool) []actool.CoreTool {
	out := make([]actool.CoreTool, 0, len(tools))
	for _, t := range tools {
		if t != nil && t.Name() != "" {
			out = append(out, t)
		}
	}
	type namedTool struct {
		tool   actool.CoreTool
		digest string
	}
	items := make([]namedTool, 0, len(out))
	for _, t := range out {
		items = append(items, namedTool{tool: t, digest: singleToolSchemaDigest(t)})
	}
	sort.Slice(items, func(i, j int) bool {
		ni, nj := items[i].tool.Name(), items[j].tool.Name()
		if ni != nj {
			return ni < nj
		}
		return items[i].digest < items[j].digest
	})
	out = out[:0]
	for _, it := range items {
		out = append(out, it.tool)
	}
	return out
}

// singleToolSchemaDigest 算单工具的规范化 schema 摘要（同名工具的输入序无关定序用）。
func singleToolSchemaDigest(t actool.CoreTool) string {
	raw, err := json.Marshal(t.InputSchema())
	if err != nil {
		return "schema-error:" + sha256Hex(err.Error())
	}
	fp, err := SchemaFingerprint([]toolSchemaDigest{{Name: t.Name(), Description: t.Description(), Parameters: raw}})
	if err != nil {
		return "schema-error:" + sha256Hex(err.Error())
	}
	return fp
}

// canonicalCoreToolsSchema 复用 SchemaFingerprint 算核心工具 schema 面 +
// deferred 名单的确定性 SHA-256 指纹（工具名 + 描述 + 规范化参数 JSON Schema）。
func canonicalCoreToolsSchema(tools []actool.CoreTool, deferred []string) (string, error) {
	canon := canonicalCoreTools(tools)
	digests := make([]toolSchemaDigest, 0, len(canon)+1)
	for _, t := range canon {
		raw, err := json.Marshal(t.InputSchema())
		if err != nil {
			return "", fmt.Errorf("工具 %s schema 序列化失败: %w", t.Name(), err)
		}
		digests = append(digests, toolSchemaDigest{Name: t.Name(), Description: t.Description(), Parameters: raw})
	}
	if len(deferred) > 0 {
		names := append([]string(nil), deferred...)
		sort.Strings(names)
		b, err := json.Marshal(names)
		if err != nil {
			return "", err
		}
		digests = append(digests, toolSchemaDigest{Name: deferredBoundaryKey, Parameters: b})
	}
	return SchemaFingerprint(digests)
}

// canonicalSchemaOrSentinel 是 fail-closed 的 schema 指纹入口：不可规范化时
// 返回带错误标记的确定性摘要（不与任何正常 schema 指纹同形），绝不退回只哈希名称。
func canonicalSchemaOrSentinel(tools []actool.CoreTool, deferred []string) string {
	fp, err := canonicalCoreToolsSchema(tools, deferred)
	if err != nil {
		return "schema-error:" + sha256Hex(err.Error())
	}
	return fp
}

// prefixHashWithSchema 计算「稳定 system prompt + canonical 核心工具 schema」的 SHA-256。
func prefixHashWithSchema(stable []string, tools []actool.CoreTool, deferred []string) string {
	return sha256Hex(strings.Join(stable, "\n\n") + "\x00" + canonicalSchemaOrSentinel(tools, deferred))
}

// prefixHashFromReport 用诊断报告里的稳定段原文算含 schema 的 prefixHash，
// 与 prefixHashWithSchema 完全同口径（动态段不参与）。
func prefixHashFromReport(rep cachePrefixReport, tools []actool.CoreTool, deferred []string) string {
	return sha256Hex(rep.stableText + "\x00" + canonicalSchemaOrSentinel(tools, deferred))
}

// ---------- 同任务漂移阈值（≥1 次即 WARN + 计数） ----------

const (
	prefixDriftWarnThreshold = 1 // 零容忍：同会话键出现 ≥1 次确定性 prefixHash 漂移即 WARN
	prefixDriftMaxEntries    = 1024
	prefixDriftTTL           = 24 * time.Hour
)

type prefixDriftEntry struct {
	count  int
	seenAt time.Time
}

var prefixDriftTracker struct {
	mu        sync.Mutex
	counts    map[string]prefixDriftEntry
	lastSweep time.Time
}

// recordPrefixDrift 为同一会话键累加确定性漂移次数（TTL + 容量 FIFO 有界，
// 对齐 MEM-MAP-BOUND 纪律），返回累计次数。
func recordPrefixDrift(key, reason string) int {
	key = strings.TrimSpace(key)
	if key == "" {
		return 0
	}
	now := time.Now()
	prefixDriftTracker.mu.Lock()
	defer prefixDriftTracker.mu.Unlock()
	if prefixDriftTracker.counts == nil {
		prefixDriftTracker.counts = make(map[string]prefixDriftEntry)
	}
	if len(prefixDriftTracker.counts) >= prefixDriftMaxEntries*3/4 ||
		now.Sub(prefixDriftTracker.lastSweep) >= prefixStabilitySweepInterval {
		for k, e := range prefixDriftTracker.counts {
			if now.Sub(e.seenAt) > prefixDriftTTL {
				delete(prefixDriftTracker.counts, k)
			}
		}
		prefixDriftTracker.lastSweep = now
	}
	e := prefixDriftTracker.counts[key]
	if len(prefixDriftTracker.counts) >= prefixDriftMaxEntries && e.count == 0 {
		oldest, oldestAt := "", time.Time{}
		for k, v := range prefixDriftTracker.counts {
			if oldest == "" || v.seenAt.Before(oldestAt) {
				oldest, oldestAt = k, v.seenAt
			}
		}
		if oldest != "" {
			delete(prefixDriftTracker.counts, oldest)
		}
	}
	e.count++
	e.seenAt = now
	_ = reason // 原因码由 observePrefixSignature 统一归类并旁写 llm_prefix_usage
	prefixDriftTracker.counts[key] = e
	return e.count
}

// prefixDriftCount 读取同会话键累计漂移次数（只观测）。
func prefixDriftCount(key string) int {
	prefixDriftTracker.mu.Lock()
	defer prefixDriftTracker.mu.Unlock()
	return prefixDriftTracker.counts[strings.TrimSpace(key)].count
}

// resetPrefixDriftTracker 仅供定向测试隔离进程内计数。
func resetPrefixDriftTracker() {
	prefixDriftTracker.mu.Lock()
	defer prefixDriftTracker.mu.Unlock()
	prefixDriftTracker.counts = nil
	prefixDriftTracker.lastSweep = time.Time{}
}

// warnPrefixDriftIfNeeded 在达到漂移阈值时打一条 WARN（只记账不改请求）。
func warnPrefixDriftIfNeeded(lane, key, reason string) {
	if reason == db.PrefixInvalidationUnobserved {
		return
	}
	n := recordPrefixDrift(key, reason)
	if n >= prefixDriftWarnThreshold {
		log.Printf("[prefix-stability] WARN lane=%s key=%s prefixHash(含 schema) 漂移归因=%s 累计=%d（只记账不改请求）", lane, key, reason, n)
	}
}

// prefixObservationWithTools 是 prefixObservationFor 的带工具面入口：把 schema
// 并入 PrefixHash/ToolsHash，并对同任务漂移执行阈值告警与计数。
func prefixObservationWithTools(ctx context.Context, lane string, rep cachePrefixReport, opts *agentcore.Options, extraReason string) llmrec.PrefixObservation {
	obs := llmrec.PrefixObservation{
		BreakpointHash:     rep.LayoutHash,
		PrefixFingerprint:  rep.PrefixHash,
		InvalidationReason: db.PrefixInvalidationUnobserved,
	}
	var tools []actool.CoreTool
	var deferred []string
	if opts != nil {
		tools, deferred = opts.Tools, opts.DeferredTools
	}
	obs.PrefixFingerprint = prefixHashFromReport(rep, tools, deferred)
	sig := prefixSignature{
		PrefixHash: obs.PrefixFingerprint,
		LayoutHash: rep.LayoutHash,
		ToolsHash:  canonicalSchemaOrSentinel(tools, deferred),
	}
	if opts != nil {
		sig.Thinking = opts.Thinking
		sig.Effort = opts.ReasoningEffort
	}
	if extraReason == llmrec.PrefixInvalidationContextSlim {
		sig.ContextSlim = true
	}
	key := prefixSessionKey(ctx)
	obs.InvalidationReason = observePrefixSignature(key, sig, extraReason)
	counts := contextLayerCountsOf(key)
	obs.MicroClear, obs.Compaction, obs.Handoff = counts.MicroClear, counts.Compaction, counts.Handoff
	if !rep.Stable {
		log.Printf("[prefix-stability] lane=%s 断点前缀含逐请求易变内容（只告警不改请求）：%s", lane, strings.Join(rep.Leaks, "; "))
	}
	if obs.InvalidationReason != db.PrefixInvalidationUnobserved {
		warnPrefixDriftIfNeeded(lane, key, obs.InvalidationReason)
		log.Printf("[prefix-stability] lane=%s 前缀失效归因=%s（只记账不改请求）", lane, obs.InvalidationReason)
	}
	return obs
}
