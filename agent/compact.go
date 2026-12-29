package agent

// compact（H-07，0.15.203）—— legacy 会话消息历史的并行上下文压缩。
//
// 与既有机器的分界（卡面原话：两者对象不同，不合并、不互相调用）：
//   - cold_digest.Compactor：探索图（exploration graph）冷热分层压缩，planner
//     轮次触发——不是对话压缩，本文件不碰；
//   - norma compaction.Compactor：压缩【策略与触发】的宿主（阈值/微压缩/保留
//     尾部/续跑前导/skill 重注入）——本文件不重写策略，只替换其【摘要函数】：
//     内置 ProviderSummarizer 是一次全量 LLM 摘要（同步串行），本文件改为
//     「轮次块切分 → 并行块摘要 → 确定性合并」。
//
// 触发（75%）：compactionConfig 的 AutoCompactRatio 默认提到 compactTriggerRatio
// （norma 语义：显式比例只能提前触发、不能推后——env ARTEX_COMPACT_TRIGGER_RATIO
// 仍可再提前）；占用口径沿用 norma count（lastInputTokens 优先、估算兜底），
// 卡面「需核实」的口径问题以此为准（与现有窗口机制同源）。
// 「最近 2 轮原文保留」映射 norma KeepRecent（默认 8 条消息 ≈ 2~4 轮原文）。
//
// verbatim 三样（卡面）：活跃发现、工具输出摘要（digest 非全文）、用户约束原文
// ——逐块摘要以 JSON 产出这三分量（prompt 明示原样摘录），合并在代码里确定性
// 拼接（不经 LLM 二次改写——verbatim 由合并层结构性保证）。
// 失败块（超时/重试耗尽/输出不可解析）：该块原文截断摘要保留（不丢信息，只是
// 不压缩）。
//
// 稳定段衔接（G-02）：本文件只动消息历史的摘要段——系统提示词稳定段在压缩中
// 原样保留（norma autoCompact 的 compactContinuationPreamble/reinjectSkills 在
// 策略层处理）；压缩归零的缓存命中只发生在消息前缀，prompt 稳定段不受影响。

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/blobstore"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

const (
	// compactTriggerRatio 上下文占用 ≥75% 触发压缩（compactionConfig 默认值；
	// norma 语义：显式比例只能把触发点提前，不能推后）。
	compactTriggerRatio = 0.75
	// compactParallelism 并行摘要的块数上限。
	compactParallelism = 3
	// compactBlockTimeout 单块摘要超时。
	compactBlockTimeout = 30 * time.Second
	// compactMaxBackoff 单块失败指数退避重试次数（仍败 ⇒ 原文摘要保留）。
	compactMaxBackoff = 2
	// compactBlockTurns 每块包含的轮次数（块 = 连续轮次，并行单位）。
	compactBlockTurns = 4
	// compactFailedDigestCap 失败块原文摘要的截断上限（兜底不丢关键信息的
	// 折中：整块原文塞回摘要等于没压缩）。
	compactFailedDigestCap = 2000

	// arch/1.5 净释放门槛：必须 netSaved>0 且（释放比例 ≥25% 或净省 ≥2,000 tokens）
	// 才允许替换上下文；否则拒绝替换 + 标记本轮压缩无效 + 确定性裁剪回退。
	compactMinReleaseRatio  = 0.25
	compactMinReleaseTokens = 2000
	// 确定性回退：保留最近 K 轮原文，更早大输出全部转 blob_ref（复用 1.1/1.2）。
	compactFallbackKeepTurns    = 2
	compactBlobRefMinBytes      = 8192
	compactBlobRefMinLines      = 200
	compactFallbackPreviewRunes = 400
	// tool_use.Input 结构化裁剪上限：保证回放时的 input 始终是合法 JSON 对象与有效 UTF-8。
	compactToolUseValueRunes    = 120
	compactToolUseMaxDepth      = 8
	compactToolUseMaxArrayItems = 16
	compactFidelityMaxEntries   = 512
)

// CompactReport 是一次压缩事件的度量（压缩前后 token、保留条目数、块统计、
// 净释放门槛判定与保真误报告警）——经 meter 回调外泄（G-08 消费）。
type CompactReport struct {
	BeforeTokens     int      `json:"before_tokens"`
	AfterTokens      int      `json:"after_tokens"`
	NetSaved         int      `json:"net_saved"`
	ReleaseRatio     float64  `json:"release_ratio"`
	PinnedTokens     int      `json:"pinned_tokens"`
	KeptItems        int      `json:"kept_items"` // verbatim 保留条目数（约束+发现+摘要）
	Blocks           int      `json:"blocks"`
	FailedBlocks     int      `json:"failed_blocks"`
	Rejected         bool     `json:"rejected"` // 净释放门槛未达标 ⇒ 拒绝替换
	Invalid          bool     `json:"invalid"`  // 标记「本轮压缩无效」
	InvalidReason    string   `json:"invalid_reason,omitempty"`
	Fallback         string   `json:"fallback,omitempty"` // deterministic_trim
	FidelityWarnings []string `json:"fidelity_warnings,omitempty"`
}

// compactEstimateTokens 是压缩前后【唯一】的 token 估算函数
// （统一口径：norma compaction.EstimateTokens 的 chars/4 × 4/3，与 norma count 同形）。
func compactEstimateTokens(msgs []llm.Message) int {
	return compaction.EstimateTokens(msgs) * 4 / 3
}

// compactFidelityTracker 有界记录保真告警/误报（仅观测，不参与任何拦截）。
var compactFidelityTracker struct {
	mu       sync.Mutex
	warnings int
	samples  []string
}

func recordCompactFidelityWarnings(ws []string) {
	if len(ws) == 0 {
		return
	}
	compactFidelityTracker.mu.Lock()
	defer compactFidelityTracker.mu.Unlock()
	compactFidelityTracker.warnings += len(ws)
	for _, w := range ws {
		if len(compactFidelityTracker.samples) >= compactFidelityMaxEntries {
			break
		}
		compactFidelityTracker.samples = append(compactFidelityTracker.samples, w)
	}
}

// CompactFidelityObservations 返回保真告警累计数与有界样本（仅告警+记录误报）。
func CompactFidelityObservations() (int, []string) {
	compactFidelityTracker.mu.Lock()
	defer compactFidelityTracker.mu.Unlock()
	out := append([]string(nil), compactFidelityTracker.samples...)
	return compactFidelityTracker.warnings, out
}

// compactSummary 是单块的压缩产物：三样 verbatim 保留，其余改写（卡面骨架）。
type compactSummary struct {
	BlockID         string   `json:"block_id"`
	ActiveFindings  []string `json:"active_findings"`  // 活跃发现，verbatim
	ToolDigests     []string `json:"tool_digests"`     // 工具输出摘要，非全文
	UserConstraints []string `json:"user_constraints"` // 用户约束原文，verbatim
	Narrative       string   `json:"narrative"`        // 其余内容的改写摘要
}

// splitIntoBlocks 把消息历史按轮次切块：一轮 = user 消息起到下一条 user 消息
// 前；每 compactBlockTurns 轮合一块。开头没有 user 消息的残余消息（如系统注入）
// 归入第一块。
func splitIntoBlocks(msgs []llm.Message) [][]llm.Message {
	if len(msgs) == 0 {
		return nil
	}
	// 先切轮：每轮一条消息下标区间。
	var turns [][]llm.Message
	cur := []llm.Message{}
	firstTurnSeen := false
	for _, m := range msgs {
		if m.Role == llm.RoleUser && len(cur) > 0 && firstTurnSeen {
			turns = append(turns, cur)
			cur = []llm.Message{m}
			continue
		}
		if m.Role == llm.RoleUser {
			firstTurnSeen = true
		}
		cur = append(cur, m)
	}
	if len(cur) > 0 {
		turns = append(turns, cur)
	}
	// 轮合并成块（compactBlockTurns 轮/块）。
	var blocks [][]llm.Message
	for i := 0; i < len(turns); i += compactBlockTurns {
		end := i + compactBlockTurns
		if end > len(turns) {
			end = len(turns)
		}
		var b []llm.Message
		for _, t := range turns[i:end] {
			b = append(b, t...)
		}
		blocks = append(blocks, b)
	}
	return blocks
}

// blockDigest 是失败块的兜底产物：原文按块截断保留（信息不丢，只是没压缩）。
func blockDigest(blockID string, msgs []llm.Message) compactSummary {
	var sb strings.Builder
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockText {
				sb.WriteString(b.Text)
				sb.WriteString("\n")
			}
		}
	}
	s := sb.String()
	if len(s) > compactFailedDigestCap {
		s = s[:compactFailedDigestCap] + "\n…[原文超长截断]"
	}
	return compactSummary{BlockID: blockID,
		Narrative: "[本块摘要失败，原文摘要保留] " + s}
}

// compactBlockPrompt 是单块摘要请求的指令（JSON 产出，三样 verbatim 明示）。
const compactBlockPrompt = `以下是会话历史中的一个连续块。请输出严格的 JSON（不要 markdown 代码栅栏）概括该块：
{"block_id":"%s","active_findings":[已确认的发现/结论，逐条原样摘录],"tool_digests":[工具调用的输出摘要，每条不超过2行，不要全文],"user_constraints":[用户的明确要求/约束，逐条原样摘录不改写],"narrative":"其余过程的一句话概述"}
没有对应内容的数组留空。active_findings 与 user_constraints 必须逐字保留原文。`

// summarizeBlock 请求单块摘要并解析：超时 + 指数退避重试 compactMaxBackoff 次；
// 调用成功但输出不可解析视同失败。ok=false ⇒ 调用方落原文摘要。
func summarizeBlock(ctx context.Context, prov llm.Provider, blockID string, msgs []llm.Message, timeout time.Duration) (compactSummary, bool) {
	// 待摘要的历史必须随请求送出——此前 msgs 参数未进入 req.Messages，模型只能
	// 拿到「概括块 B1」的指令而无原文，产出空洞摘要并被快照机制掩盖为成功。
	reqMsgs := make([]llm.Message, 0, len(msgs)+1)
	reqMsgs = append(reqMsgs, msgs...)
	reqMsgs = append(reqMsgs, llm.UserText(fmt.Sprintf(compactBlockPrompt, blockID)))
	req := llm.CompletionRequest{
		Messages: reqMsgs,
		Thinking: "disabled", // 摘要不需要思考；也避免触发 H-06 剥参路径
	}
	for attempt := 0; attempt <= compactMaxBackoff; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(1<<(attempt-1)) * 500 * time.Millisecond) // 0.5s/1s 指数退避
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		msg, _, _, err := prov.Complete(cctx, req)
		cancel()
		if err != nil {
			log.Printf("[compact] 块 %s 摘要失败（第 %d 次）: %v", blockID, attempt+1, err)
			continue
		}
		cs, perr := parseBlockSummary(blockID, messageText(msg))
		if perr == nil {
			return cs, true
		}
		log.Printf("[compact] 块 %s 摘要输出不可解析: %v", blockID, perr)
	}
	return compactSummary{}, false
}

// messageText 拼接助手消息里的全部 text 块（摘要 JSON 所在）。
func messageText(m llm.Message) string {
	var sb strings.Builder
	for _, b := range m.Content {
		if b.Type == llm.BlockText {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}

// parseBlockSummary 从模型输出提取 compactSummary（容忍代码栅栏/前后杂文本）。
func parseBlockSummary(blockID, out string) (compactSummary, error) {
	s := out
	if i := strings.Index(s, "{"); i >= 0 {
		s = s[i:]
	}
	if j := strings.LastIndex(s, "}"); j >= 0 {
		s = s[:j+1]
	}
	var cs compactSummary
	if err := json.Unmarshal([]byte(s), &cs); err != nil {
		return cs, err
	}
	cs.BlockID = blockID
	return cs, nil
}

// summarizeBlocksParallel 并行块摘要：并行度 compactParallelism；单块失败落
// 原文摘要（结果按块号回填，保持块序——与输入顺序对齐）。
func summarizeBlocksParallel(ctx context.Context, prov llm.Provider, blocks [][]llm.Message, timeout time.Duration) []compactSummary {
	out := make([]compactSummary, len(blocks))
	sem := make(chan struct{}, compactParallelism)
	var wg sync.WaitGroup
	for i, b := range blocks {
		wg.Add(1)
		go func(i int, b []llm.Message) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			blockID := fmt.Sprintf("B%d", i+1)
			// P2-15：子 goroutine panic 必须就地隔离并回退确定性摘要，
			// 否则未捕获的 goroutine panic 会直接终止整个服务进程。
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[compact] 块 %s 摘要 panic（已隔离）: %v", blockID, r)
					out[i] = blockDigest(blockID, b)
				}
			}()
			if cs, ok := summarizeBlock(ctx, prov, blockID, b, timeout); ok {
				out[i] = cs
			} else {
				out[i] = blockDigest(blockID, b)
			}
		}(i, b)
	}
	wg.Wait()
	return out
}

// MergeSummary 确定性合并各块产物：三样 verbatim 分节拼接（不改写字符串），
// narrative 按块序串联。这就是交给 norma compaction 的摘要文本。
func MergeSummary(summaries []compactSummary) string {
	var constraints, findings, digests []string
	var narratives []string
	for _, cs := range summaries {
		constraints = append(constraints, cs.UserConstraints...)
		findings = append(findings, cs.ActiveFindings...)
		digests = append(digests, cs.ToolDigests...)
		narratives = append(narratives, fmt.Sprintf("[%s] %s", cs.BlockID, cs.Narrative))
	}
	var sb strings.Builder
	sb.WriteString("[并行压缩历史摘要]\n")
	if len(constraints) > 0 {
		sb.WriteString("## 用户约束（原文保留）\n")
		for _, s := range constraints {
			sb.WriteString("- " + s + "\n")
		}
	}
	if len(findings) > 0 {
		sb.WriteString("## 活跃发现（原文保留）\n")
		for _, s := range findings {
			sb.WriteString("- " + s + "\n")
		}
	}
	if len(digests) > 0 {
		sb.WriteString("## 工具输出摘要\n")
		for _, s := range digests {
			sb.WriteString("- " + s + "\n")
		}
	}
	if len(narratives) > 0 {
		sb.WriteString("## 分块叙事\n")
		for _, s := range narratives {
			sb.WriteString(s + "\n")
		}
	}
	return sb.String()
}

// ParallelSummarizer 产出 norma compaction.Summarizer：块切分 → 并行块摘要 →
// 确定性合并；meter 回调报压缩事件（nil 安全）。
// arch/1.5：before/after 改用同一个 compactEstimateTokens，并计入重钉的 PinnedConstraints；
// 摘要字面量保真仅告警+记录误报，不参与拦截（决策②）。
func ParallelSummarizer(prov llm.Provider, meter func(CompactReport)) compaction.Summarizer {
	return func(ctx context.Context, msgs []llm.Message) (string, error) {
		if prov == nil {
			return "", fmt.Errorf("compact: 无 provider 可用")
		}
		blocks := splitIntoBlocks(msgs)
		if len(blocks) == 0 {
			return "", fmt.Errorf("compact: 空历史无可压缩")
		}
		pinMsg := llm.UserText(pinnedConstraintsForContext(ctx).Render())
		beforeMsgs := append([]llm.Message{pinMsg}, msgs...)
		before := compactEstimateTokens(beforeMsgs)
		summaries := summarizeBlocksParallel(ctx, prov, blocks, compactBlockTimeout)
		merged := MergeSummary(summaries)
		failed, kept := 0, 0
		for _, cs := range summaries {
			if strings.HasPrefix(cs.Narrative, "[本块摘要失败") {
				failed++
			}
			kept += len(cs.UserConstraints) + len(cs.ActiveFindings) + len(cs.ToolDigests)
		}
		after := compactEstimateTokens([]llm.Message{pinMsg, llm.UserText(merged)})
		netSaved := before - after
		ratio := 0.0
		if before > 0 {
			ratio = float64(netSaved) / float64(before)
		}
		warnings := compactFidelityWarnings(ctx, merged)
		report := CompactReport{
			BeforeTokens: before, AfterTokens: after, NetSaved: netSaved, ReleaseRatio: ratio,
			PinnedTokens: compactEstimateTokens([]llm.Message{pinMsg}),
			KeptItems:    kept, Blocks: len(blocks), FailedBlocks: failed,
			FidelityWarnings: warnings,
		}
		if meter != nil {
			meter(report)
		}
		log.Printf("[compact] 并行压缩完成：块=%d 失败=%d verbatim保留=%d 统一估算 %d→%d tokens（净省 %d，%.1f%%，钉死 %d）",
			len(blocks), failed, kept, before, after, netSaved, ratio*100, report.PinnedTokens)
		return merged, nil
	}
}

// enableParallelCompact 把并行块摘要 Compactor 挂上 opts（noa 未启用时；noa
// 成功时 opts.Compactor 已被 noa 占用、opts.Compaction 已清空——本函数不动）。
// opts.Compaction 同时清空：agentcore 对 Compactor/Compaction 并存会告警。
func enableParallelCompact(opts *agentcore.Options, prov llm.Provider, meter func(CompactReport)) {
	enableParallelCompactSnap(opts, prov, meter, nil)
}

// enableParallelCompactSnap 是 enableParallelCompact 的 H-12（0.15.209）扩展：
// savePreCompact 非 nil 时包一层 snapshotCompactor——压缩实际发生（输出比输入
// 条数少）时先把压缩前原始 msgs 存 pre_compact 快照；**存失败即拒绝本轮压缩**
// （返回原 msgs / 不压缩——「无快照不压缩」强制语义，卡面验收 1）。
func enableParallelCompactSnap(opts *agentcore.Options, prov llm.Provider, meter func(CompactReport), savePreCompact func([]llm.Message) error) {
	enablePinnedCompactSnap(opts, prov, meter, savePreCompact, nil)
}

// enablePinnedCompactSnap 是 arch/1.5 的压缩净释放校验接线：
// ParallelSummarizer → snapshotCompactor（无快照不压缩）→ compactReleaseGuard
// （before/after 统一口径 + 净释放门槛 + 未达标拒绝替换并确定性裁剪回退）。
// loadSnapshot 非 nil 时保真锚点从 pre_compact 快照取（仅告警，不拦截）。
func enablePinnedCompactSnap(opts *agentcore.Options, prov llm.Provider, meter func(CompactReport),
	savePreCompact func([]llm.Message) error, loadSnapshot func() (*db.ContextSnapshot, error)) {
	if opts == nil || opts.Compaction == nil || prov == nil || opts.Compactor != nil {
		return
	}
	cfg := *opts.Compaction
	inner := compaction.New(cfg, ParallelSummarizer(prov, meter))
	opts.Compaction = nil
	var comp harness.Compactor = inner
	if savePreCompact != nil {
		comp = &snapshotCompactor{inner: comp, save: savePreCompact}
	}
	opts.Compactor = &compactReleaseGuard{inner: comp, meter: meter, loadSnapshot: loadSnapshot}
}

// compactReleaseGuard 在 norma Compactor 外层做净释放门槛校验（不改 Tier-0 策略源码）。
// before（含重钉的 PinnedConstraints）与 after 用同一个 compactEstimateTokens 口径；
// 保真校验仅告警+记录误报，不参与拦截（决策②）。
type compactReleaseGuard struct {
	inner        harness.Compactor
	meter        func(CompactReport)
	loadSnapshot func() (*db.ContextSnapshot, error)
}

func (g *compactReleaseGuard) IsOverflow(err error) bool {
	if g == nil || g.inner == nil {
		return false
	}
	return g.inner.IsOverflow(err)
}

func compactOccurred(before, after []llm.Message) bool {
	return len(after) != len(before) || llm.LastBoundaryIndex(after) > llm.LastBoundaryIndex(before)
}

func compactFidelityWarnings(ctx context.Context, summary string) []string {
	var snap *db.ContextSnapshot
	if g, ok := ctx.Value(pinnedLoadSnapshotKey{}).(func() (*db.ContextSnapshot, error)); ok && g != nil {
		if s, err := g(); err == nil {
			snap = s
		}
	}
	if snap == nil {
		return nil
	}
	return CheckCompactFidelity(ExtractPreCompactAnchors(snap), summary)
}

type pinnedLoadSnapshotKey struct{}

// WithPreCompactSnapshotLoader 把 pre_compact 快照读取器挂到 ctx（供保真告警取锚点）。
func WithPreCompactSnapshotLoader(ctx context.Context, load func() (*db.ContextSnapshot, error)) context.Context {
	return context.WithValue(ctx, pinnedLoadSnapshotKey{}, load)
}

func (g *compactReleaseGuard) evaluate(ctx context.Context, beforeMsgs, candidate []llm.Message) (CompactReport, bool) {
	pin := pinnedConstraintsForContext(ctx)
	pinMsg := llm.UserText(pin.Render())
	beforeAPI := llm.MessagesForAPI(beforeMsgs)
	afterAPI := llm.MessagesForAPI(candidate)
	if strings.TrimSpace(messageText(pinMsg)) != "" {
		beforeAPI = append([]llm.Message{pinMsg}, beforeAPI...)
		afterAPI = append([]llm.Message{pinMsg}, afterAPI...)
	}
	before := compactEstimateTokens(beforeAPI)
	after := compactEstimateTokens(afterAPI)
	netSaved := before - after
	ratio := 0.0
	if before > 0 {
		ratio = float64(netSaved) / float64(before)
	}
	summary := ""
	for _, m := range candidate {
		summary += messageText(m) + "\n"
	}
	warnings := compactFidelityWarnings(ctx, summary)
	if g.loadSnapshot != nil {
		if snap, err := g.loadSnapshot(); err == nil {
			warnings = CheckCompactFidelity(ExtractPreCompactAnchors(snap), summary)
		}
	}
	if len(warnings) > 0 {
		recordCompactFidelityWarnings(warnings)
		log.Printf("[compact] WARN 保真告警（仅告警+记录误报，不拦截）: %s", strings.Join(warnings, "；"))
	}
	accepted := netSaved > 0 && (ratio >= compactMinReleaseRatio || netSaved >= compactMinReleaseTokens)
	return CompactReport{
		BeforeTokens: before, AfterTokens: after, NetSaved: netSaved, ReleaseRatio: ratio,
		PinnedTokens:     compactEstimateTokens([]llm.Message{pinMsg}),
		FidelityWarnings: warnings,
	}, accepted
}

func (g *compactReleaseGuard) rejectReport(r CompactReport, reason string, fallback string) CompactReport {
	r.Rejected, r.Invalid, r.InvalidReason, r.Fallback = true, true, reason, fallback
	log.Printf("[compact] 本轮压缩无效（净释放门槛未达标）：%s；估算 %d→%d（净省 %d，%.1f%%），回退=%s",
		reason, r.BeforeTokens, r.AfterTokens, r.NetSaved, r.ReleaseRatio*100, fallback)
	return r
}

func (g *compactReleaseGuard) Pre(ctx context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message {
	if g == nil || g.inner == nil {
		return msgs
	}
	out := g.inner.Pre(ctx, msgs, lastInputTokens)
	if !compactOccurred(msgs, out) {
		return out
	}
	report, accepted := g.evaluate(ctx, msgs, out)
	if accepted {
		if g.meter != nil {
			g.meter(report)
		}
		return out
	}
	reason := fmt.Sprintf("netSaved=%d, ratio=%.1f%%（门槛：netSaved>0 且 ratio≥%.0f%% 或 netSaved≥%d）",
		report.NetSaved, report.ReleaseRatio*100, compactMinReleaseRatio*100, compactMinReleaseTokens)
	fallback := compactDeterministicFallback(ctx, msgs, report.BeforeTokens, reason)
	fb := "none"
	if compactOccurred(msgs, fallback) {
		fb = "deterministic_trim"
	}
	if g.meter != nil {
		g.meter(g.rejectReport(report, reason, fb))
	}
	return fallback
}

func (g *compactReleaseGuard) Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	if g == nil || g.inner == nil {
		return msgs, false
	}
	out, ok := g.inner.Reactive(ctx, msgs)
	if !ok || !compactOccurred(msgs, out) {
		return msgs, false
	}
	report, accepted := g.evaluate(ctx, msgs, out)
	if accepted {
		if g.meter != nil {
			g.meter(report)
		}
		return out, true
	}
	reason := fmt.Sprintf("reactive netSaved=%d, ratio=%.1f%%", report.NetSaved, report.ReleaseRatio*100)
	fallback := compactDeterministicFallback(ctx, msgs, report.BeforeTokens, reason)
	if !compactOccurred(msgs, fallback) {
		if g.meter != nil {
			g.meter(g.rejectReport(report, reason, "none"))
		}
		return msgs, false
	}
	if g.meter != nil {
		g.meter(g.rejectReport(report, reason, "deterministic_trim"))
	}
	return fallback, true
}

// compactDeterministicFallback 是净释放未达标时的确定性裁剪回退：
// 保留最近 K 轮原文；更早消息中的大输出（>8KB 或 >200 行）全部转 blob_ref
// （统一 BlobStore 可用时 Put 落盘并给 read_artifact_slice 指针），其余早文本有界截断。
// 插入 compact_boundary 后，API 视图只保留回退说明 + 最近 K 轮，保证确定性净释放。
func compactDeterministicFallback(ctx context.Context, msgs []llm.Message, beforeTok int, reason string) []llm.Message {
	keepFrom := compactRecentTurnsStart(msgs, compactFallbackKeepTurns)
	if keepFrom <= 0 || keepFrom >= len(msgs) {
		return msgs
	}
	taskID := RunInfoFrom(ctx).TaskID
	if r, ok := pinnedReaderFromContext(ctx).(*pinnedDBReader); ok && r != nil && r.taskID > 0 {
		taskID = r.taskID
	}
	earlier := make([]llm.Message, 0, keepFrom+3)
	for _, m := range msgs[:keepFrom] {
		if llm.IsBoundaryMarker(m) {
			earlier = append(earlier, m)
			continue
		}
		blocks := make([]llm.ContentBlock, 0, len(m.Content))
		for _, b := range m.Content {
			blocks = append(blocks, compactTrimBlocks(taskID, b)...)
		}
		if len(blocks) > 0 {
			earlier = append(earlier, llm.Message{Role: m.Role, Content: blocks})
		}
	}
	earlier = append(earlier,
		llm.BoundaryMessage(llm.BoundaryMeta{Trigger: "rejected_fallback", PreTokens: beforeTok, MessagesSummarized: keepFrom}),
		llm.UserText(fmt.Sprintf("【本轮压缩无效】%s。已回退确定性裁剪：保留最近 %d 轮原文，更早大输出全部转 blob_ref；"+
			"PinnedConstraints 与剩余预算由系统动态尾块确定性重建。", reason, compactFallbackKeepTurns)),
	)
	return append(earlier, msgs[keepFrom:]...)
}

func compactRecentTurnsStart(msgs []llm.Message, keepTurns int) int {
	turns := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == llm.RoleUser {
			turns++
			if turns >= keepTurns {
				return i
			}
		}
	}
	return 0
}

// compactTrimBlocks 对单个块做确定性裁剪。P1-11：过大的 tool_use.Input 不得按字节
// 硬截断（会产出非法 JSON 并切碎 UTF-8，破坏 Anthropic/OpenAI 序列化）；除返回合法
// JSON 的 tool_use 块外，还追加一条带 blob_ref 指针的可读摘要文本块。
func compactTrimBlocks(taskID int64, b llm.ContentBlock) []llm.ContentBlock {
	if b.Type != llm.BlockToolUse || len(b.Input) <= compactFallbackPreviewRunes {
		return []llm.ContentBlock{compactTrimBlock(taskID, b)}
	}
	trimmed, note := compactTrimToolUseInput(taskID, b)
	b.Input = trimmed
	out := []llm.ContentBlock{b}
	if note != "" {
		out = append(out, llm.TextBlock(note))
	}
	return out
}

func compactTrimBlock(taskID int64, b llm.ContentBlock) llm.ContentBlock {
	switch b.Type {
	case llm.BlockToolResult:
		text := ""
		for _, cb := range b.Content {
			text += cb.Text + "\n"
		}
		b.Content = []llm.ContentBlock{llm.TextBlock(compactSpillText(taskID, text))}
	case llm.BlockText, llm.BlockThinking:
		b.Text = compactSpillText(taskID, b.Text)
	case llm.BlockToolUse:
		if len(b.Input) > compactFallbackPreviewRunes {
			b.Input, _ = compactTrimToolUseInput(taskID, b)
		}
	}
	return b
}

// compactTrimToolUseInput 先 json.Unmarshal 再按结构裁剪，最后 json.Marshal，
// 保证 tool_use.Input 是合法 JSON 对象且 UTF-8 有效；原始大输入整体经 1.1/1.2
// blobRefForLargeOutput 落统一 BlobStore，摘要指针由 compactTrimBlocks 写入文本块。
func compactTrimToolUseInput(taskID int64, b llm.ContentBlock) (json.RawMessage, string) {
	raw := b.Input
	ref := blobRefForLargeOutput(taskID, string(raw))
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return json.RawMessage("{}"), fmt.Sprintf("[tool_use %s/%s 原始输入非合法 JSON，%d 字节；已置 {} 保合法结构；%s]",
			b.Name, b.ID, len(raw), ref)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return json.RawMessage("{}"), fmt.Sprintf("[tool_use %s/%s 原始输入非 JSON 对象，%d 字节；已置 {} 保合法结构；%s]",
			b.Name, b.ID, len(raw), ref)
	}
	keys := compactSortedKeys(m)
	out := make(map[string]any, len(keys))
	truncated := false
	for _, k := range keys {
		cv := compactTrimToolInputValue(taskID, m[k], 0)
		trial := make(map[string]any, len(out)+1)
		for tk, tv := range out {
			trial[tk] = tv
		}
		trial[k] = cv
		enc, err := json.Marshal(trial)
		if err != nil || len(enc) > compactFallbackPreviewRunes {
			truncated = true
			break
		}
		out[k] = cv
	}
	if truncated {
		out["_compact_truncated"] = true
	}
	enc, err := json.Marshal(out)
	if err != nil || !json.Valid(enc) || !utf8.Valid(enc) {
		return json.RawMessage("{}"), fmt.Sprintf("[tool_use %s/%s 输入裁剪失败，%d 字节；已置 {} 保合法结构；%s]",
			b.Name, b.ID, len(raw), ref)
	}
	return json.RawMessage(enc), fmt.Sprintf("[tool_use %s/%s 输入确定性裁剪：%d→%d 字节；%s]",
		b.Name, b.ID, len(raw), len(enc), ref)
}

func compactTrimToolInputValue(taskID int64, v any, depth int) any {
	switch x := v.(type) {
	case nil, bool, json.Number:
		return x
	case string:
		lines := strings.Count(x, "\n") + 1
		if len(x) >= compactBlobRefMinBytes || lines > compactBlobRefMinLines {
			return blobRefForLargeOutput(taskID, x)
		}
		if len([]rune(x)) > compactToolUseValueRunes {
			return clipRunes(x, compactToolUseValueRunes) + "…[确定性裁剪]"
		}
		return x
	case map[string]any:
		if depth >= compactToolUseMaxDepth {
			return "[…[确定性裁剪：嵌套过深]]"
		}
		if enc, err := json.Marshal(x); err == nil &&
			(len(enc) >= compactBlobRefMinBytes || strings.Count(string(enc), "\n")+1 > compactBlobRefMinLines) {
			return blobRefForLargeOutput(taskID, string(enc))
		}
		out := make(map[string]any, len(x))
		for _, k := range compactSortedKeys(x) {
			out[k] = compactTrimToolInputValue(taskID, x[k], depth+1)
		}
		return out
	case []any:
		if depth >= compactToolUseMaxDepth {
			return "[…[确定性裁剪：嵌套过深]]"
		}
		if enc, err := json.Marshal(x); err == nil &&
			(len(enc) >= compactBlobRefMinBytes || strings.Count(string(enc), "\n")+1 > compactBlobRefMinLines) {
			return blobRefForLargeOutput(taskID, string(enc))
		}
		out := make([]any, 0, len(x))
		for i, item := range x {
			if i >= compactToolUseMaxArrayItems {
				out = append(out, "[…[确定性裁剪]]")
				break
			}
			out = append(out, compactTrimToolInputValue(taskID, item, depth+1))
		}
		return out
	default:
		return "[…[确定性裁剪]]"
	}
}

func compactSortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func compactSpillText(taskID int64, text string) string {
	lines := strings.Count(text, "\n") + 1
	if len(text) >= compactBlobRefMinBytes || lines > compactBlobRefMinLines {
		return blobRefForLargeOutput(taskID, text)
	}
	if len([]rune(text)) > compactFallbackPreviewRunes {
		return clipRunes(text, compactFallbackPreviewRunes) + "…[确定性裁剪]"
	}
	return text
}

func blobRefForLargeOutput(taskID int64, text string) string {
	sum := sha256.Sum256([]byte(text))
	if blobSpillStore != nil && taskID > 0 {
		if ref, err := blobSpillStore.Put(taskID, []byte(text)); err == nil {
			return fmt.Sprintf("[blob_ref %s，%d 字节；原文已卸载，按 read_artifact_slice 回读]",
				blobstore.FormatRef(ref), len(text))
		}
	}
	return fmt.Sprintf("[blob_ref sha256:%x，%d 字节；统一 BlobStore 不可用，仅留哈希与 80 字预览：%s]",
		sum, len(text), clipRunes(text, 80))
}

// snapshotCompactor 包装 norma Compactor：压缩实际发生时先存压缩前原始历史。
// Pre 每请求都会被 harness 调用（harness/query.go:416）；「发生了压缩」的判定
// 用输出条数 < 输入条数（norma 压缩只做裁剪/合并，条数只会变少）。inner 用
// harness.Compactor 接口——测试可注入受控替身。
type snapshotCompactor struct {
	inner harness.Compactor
	save  func([]llm.Message) error
}

func (w *snapshotCompactor) Pre(ctx context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message {
	out := w.inner.Pre(ctx, msgs, lastInputTokens)
	if w.save != nil && len(out) < len(msgs) {
		if err := w.save(msgs); err != nil {
			log.Printf("[snapshot] pre_compact 快照失败，拒绝本轮压缩（无快照不压缩）: %v", err)
			return msgs
		}
	}
	return out
}

func (w *snapshotCompactor) Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	out, ok := w.inner.Reactive(ctx, msgs)
	if ok && w.save != nil {
		if err := w.save(msgs); err != nil {
			log.Printf("[snapshot] pre_compact 快照失败，拒绝本轮反应式压缩: %v", err)
			return msgs, false
		}
	}
	return out, ok
}

func (w *snapshotCompactor) IsOverflow(err error) bool { return w.inner.IsOverflow(err) }

// ---------- 1C 三层上下文分工宿主侧旋钮（不动 third_party/norma） ----------
//
// 三层分工（只调触发水位与持久化分工，不改 norma 策略源码）：
//  1. microCompact：norma 内置 microThreshold = effectiveWindow * 0.6，宿主通过
//     收紧传给 norma 的 effectiveWindow 把触发点【提前】（绝不推后）；
//  2. autoCompact：AutoCompactRatio 只能提前触发（min 语义），由 lane/任务类别
//     配置表 + 有界 settings 旋钮决定，永不高于显式 ARTEX_COMPACT_TRIGGER_RATIO；
//  3. scratchpad：runDir 下有界 note + record_progress 进度回执（不注入 system，
//     保证 1B 断点前缀逐字节稳定）。
//
// 一键回滚（任一处显式 off 即回基线）：ARTEX_CONTEXT_KNOBS=off（或 0/false/no）
// 直接关闭；=on（或 1/true/yes）仍查 settings context_knobs_enabled，显式 off 关闭，
// 无 PG / 读失败 / 值非法则 fail-safe 保守回落 off；env 未设置时仅 settings 显式 on 才开，
// 默认关闭零行为回归。关闭后 compactionConfig 原样返回、scratchpad 不写。
// 所有阈值只按 lane / 任务类别，绝不按模型名硬编码。
const (
	contextKnobsEnableEnv    = "ARTEX_CONTEXT_KNOBS"
	contextKnobsSettingKey   = "context_knobs_enabled"
	contextMicroRatioSetting = "context_micro_compact_ratio"
	contextAutoRatioSetting  = "context_auto_compact_ratio"
	contextScratchpadSetting = "context_scratchpad_enabled"

	contextMicroRatioFloor = 0.25
	contextMicroRatioCeil  = 0.60 // norma 内置 0.6：只能提前，不能推后
	contextAutoRatioFloor  = 0.25
	contextAutoRatioCeil   = 0.95
	contextSummaryReserve  = 20000 // 与 norma reservedForSummary(MaxOutputTokens=0) 对齐
	contextNormaMicroSlope = 0.6   // 与 norma microThreshold = effectiveWindow * 6 / 10 对齐

	contextScratchpadFile     = "context-scratchpad.md"
	contextScratchpadMaxBytes = 8192
	contextLayerMaxEntries    = 1024
	contextLayerTTL           = 24 * time.Hour

	contextLayerMicroClear = "micro_clear"
	contextLayerCompaction = "compaction"
	contextLayerHandoff    = "handoff"

	// norma microCompact 的清除标记（third_party/norma/compaction/compaction.go）；
	// 仅用于只读计数，不改 norma 源码。
	normaMicroClearedMessage = "[Old tool result content cleared]"
)

// contextKnobScope 是一次 run 的旋钮作用域，PG 为 nil 时仅用源码常量。
type contextKnobScope struct {
	Lane     string // worker | planner | mainagent | chat
	Category string // 任务类别（asset_collection / edge_exploration / ""）
	PG       *db.DB // 可选 settings 有界读取
	RunDir   string // 可选 scratchpad 落点
}

// contextKnobProfile 是三层分工的源码常量配置。
type contextKnobProfile struct {
	MicroRatio float64 // microCompact 相对基线的触发比（≤0.6 只能提前）
	AutoRatio  float64 // autoCompact 相对基线的触发比
	Scratchpad bool    // 是否写 runDir scratchpad note
}

// normalizeContextCategory 把任务类别名归一成旋钮白名单；未知类别走 lane 默认档。
func normalizeContextCategory(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "asset_collection", "资产收集", "asset-collection":
		return "asset_collection"
	case "edge_exploration", "偏锋探索", "edge-exploration":
		return "edge_exploration"
	default:
		return ""
	}
}

// workerCategoryFromDiscipline 由宿主已拼好的任务类别纪律段反推归一类别名
// （server/task_llm.go 的 workerCategoryDiscipline 是唯一来源，不新增 DB 读）。
func workerCategoryFromDiscipline(d string) string {
	if strings.Contains(d, "资产收集") {
		return "asset_collection"
	}
	if strings.Contains(d, "偏锋探索") {
		return "edge_exploration"
	}
	return ""
}

// defaultContextKnobProfile 按 lane + 任务类别给出源码常量旋钮（无模型名分支）。
func defaultContextKnobProfile(lane, category string) contextKnobProfile {
	switch lane {
	case "worker":
		switch normalizeContextCategory(category) {
		case "asset_collection": // 资产收集：工具输出多，早清微压缩、早做摘要
			return contextKnobProfile{MicroRatio: 0.45, AutoRatio: 0.68, Scratchpad: true}
		case "edge_exploration": // 偏锋探索：假设/证伪证据需更长保留
			return contextKnobProfile{MicroRatio: 0.48, AutoRatio: 0.72, Scratchpad: true}
		default:
			return contextKnobProfile{MicroRatio: 0.50, AutoRatio: 0.72, Scratchpad: true}
		}
	case "planner":
		return contextKnobProfile{MicroRatio: 0.50, AutoRatio: 0.70, Scratchpad: true}
	case "mainagent":
		return contextKnobProfile{MicroRatio: 0.50, AutoRatio: 0.75, Scratchpad: true}
	case "chat":
		return contextKnobProfile{MicroRatio: 0.50, AutoRatio: 0.75, Scratchpad: true}
	default: // 未知 lane 保持基线，不擅自收紧
		return contextKnobProfile{MicroRatio: contextMicroRatioCeil, AutoRatio: compactTriggerRatio, Scratchpad: false}
	}
}

func readBoundedBoolSetting(pg *db.DB, key string, def bool) bool {
	if pg == nil {
		return def
	}
	raw, ok, err := pg.GetSetting(key)
	if err != nil {
		log.Printf("[context-knobs] settings %s 读取失败，回落默认 %v: %v", key, def, err)
		return def
	}
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	default:
		log.Printf("[context-knobs] settings %s=%q 非法，回落默认 %v", key, raw, def)
		return def
	}
}

func readBoundedFloatSetting(pg *db.DB, key string, def, lo, hi float64) float64 {
	if pg == nil {
		return def
	}
	raw, ok, err := pg.GetSetting(key)
	if err != nil {
		log.Printf("[context-knobs] settings %s 读取失败，回落默认 %v: %v", key, def, err)
		return def
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return def
	}
	v, perr := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if perr != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		log.Printf("[context-knobs] settings %s=%q 非法，回落默认 %v", key, raw, def)
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// contextKnobsEnabled 是总开关：默认 off（零回归），任一处显式 off 即一键回滚。
//   - ARTEX_CONTEXT_KNOBS=off（或 0/false/no）⇒ 直接 false，不读 settings；
//   - ARTEX_CONTEXT_KNOBS=on（或 1/true/yes）⇒ 仍查 settings context_knobs_enabled：
//     显式 off 则 false；无 PG、读失败或值非法时 fail-safe 保守回落 false（回基线）；
//     settings 未配置（无该行）则不由 settings 阻断，由 env 打开；
//   - env 未设置/非法 ⇒ 保持原逻辑：仅 settings 显式 on 才 true，其余 false。
func contextKnobsEnabled(scope contextKnobScope) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(contextKnobsEnableEnv))) {
	case "0", "false", "off", "no":
		return false
	case "1", "true", "on", "yes":
		if scope.PG == nil {
			return false
		}
		raw, ok, err := scope.PG.GetSetting(contextKnobsSettingKey)
		if err != nil {
			log.Printf("[context-knobs] settings %s 读取失败，env 显式 on 按 fail-safe 回落 off: %v", contextKnobsSettingKey, err)
			return false
		}
		if !ok {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "on", "yes":
			return true
		case "0", "false", "off", "no":
			return false
		default:
			log.Printf("[context-knobs] settings %s=%q 非法，env 显式 on 按 fail-safe 回落 off", contextKnobsSettingKey, raw)
			return false
		}
	}
	if scope.PG != nil {
		return readBoundedBoolSetting(scope.PG, contextKnobsSettingKey, false)
	}
	return false
}

// effectiveWindowFromConfig 是 norma compaction.Config 的 effectiveWindow 公式
// 的宿主只读镜像（Config.MaxOutputTokens=0 ⇒ reserve 20000）。
func effectiveWindowFromConfig(cfg *compaction.Config) int {
	if cfg == nil || cfg.ContextWindow <= 0 {
		return 0
	}
	reserve := cfg.MaxOutputTokens
	if reserve <= 0 || reserve > 20000 {
		reserve = contextSummaryReserve
	}
	return cfg.ContextWindow - reserve
}

func bufferForEffectiveWindow(ew int) int {
	switch {
	case ew >= 800000:
		return 50000
	case ew >= 400000:
		return 30000
	default:
		return 13000
	}
}

// contextKnobThresholds 按 norma 同口径还原 micro/auto 触发水位（只读诊断）。
func contextKnobThresholds(cfg *compaction.Config) (microTok, autoTok int) {
	ew := effectiveWindowFromConfig(cfg)
	if ew <= 0 {
		return 0, 0
	}
	microTok = int(float64(ew) * contextNormaMicroSlope)
	autoTok = ew - bufferForEffectiveWindow(ew)
	if cfg.AutoCompactRatio > 0 && cfg.AutoCompactRatio < 1 {
		if t := int(float64(ew) * cfg.AutoCompactRatio); t > 0 && t < autoTok {
			autoTok = t
		}
	}
	return microTok, autoTok
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// resolveContextKnobThresholds 把 lane/类别旋钮换算成 norma 可直接消费的
// ContextWindow + AutoCompactRatio，保证 micro/auto 均不晚于基线水位。
func resolveContextKnobThresholds(windowTokens int, prof contextKnobProfile, autoCeil float64) (contextWindow int, autoRatio float64) {
	if windowTokens <= 0 {
		windowTokens = defaultWindowK * 1000
	}
	baseEff := windowTokens - contextSummaryReserve
	if baseEff < 1000 {
		baseEff = 1000
	}
	baseCfg := compactionConfig(windowTokens)
	_, baselineAutoTok := contextKnobThresholds(baseCfg)

	microRatio := clampFloat(prof.MicroRatio, contextMicroRatioFloor, contextMicroRatioCeil)
	effTarget := int(float64(baseEff) * (microRatio / contextNormaMicroSlope))
	effTarget = max(effTarget, int(float64(baseEff)*contextMicroRatioFloor))
	effTarget = min(effTarget, baseEff)
	maxAutoTok := effTarget - bufferForEffectiveWindow(effTarget)
	if maxAutoTok <= 0 {
		maxAutoTok = effTarget / 2
	}

	targetAutoRatio := clampFloat(prof.AutoRatio, contextAutoRatioFloor, contextAutoRatioCeil)
	desiredAutoTok := int(float64(baseEff) * targetAutoRatio)
	if autoCeil > 0 && autoCeil < 1 {
		desiredAutoTok = min(desiredAutoTok, int(float64(baseEff)*autoCeil))
	}
	desiredAutoTok = min(desiredAutoTok, baselineAutoTok, maxAutoTok)
	if desiredAutoTok <= 0 {
		desiredAutoTok = min(maxAutoTok, baselineAutoTok)
	}
	autoRatio = clampFloat(float64(desiredAutoTok)/float64(effTarget), 0.01, contextAutoRatioCeil)
	return effTarget + contextSummaryReserve, autoRatio
}

// contextKnobCompactionConfig 是 1C 压缩入口：开关 off ⇒ 基线原样；
// 开关 on ⇒ 按 lane/类别 + 有界 settings 提前 micro/auto 触发水位。
func contextKnobCompactionConfig(windowTokens int, scope contextKnobScope) *compaction.Config {
	base := compactionConfig(windowTokens)
	if !contextKnobsEnabled(scope) {
		return base
	}
	prof := defaultContextKnobProfile(scope.Lane, scope.Category)
	prof.MicroRatio = readBoundedFloatSetting(scope.PG, contextMicroRatioSetting, prof.MicroRatio, contextMicroRatioFloor, contextMicroRatioCeil)
	prof.AutoRatio = readBoundedFloatSetting(scope.PG, contextAutoRatioSetting, prof.AutoRatio, contextAutoRatioFloor, contextAutoRatioCeil)
	prof.Scratchpad = readBoundedBoolSetting(scope.PG, contextScratchpadSetting, prof.Scratchpad)
	cw, ar := resolveContextKnobThresholds(windowTokens, prof, base.AutoCompactRatio)
	return &compaction.Config{ContextWindow: cw, AutoCompactRatio: ar,
		KeepRecent: base.KeepRecent, MaxOutputTokens: base.MaxOutputTokens}
}

// ---------- 三层事件计数 + runDir scratchpad（有界、纯观测） ----------

type contextLayerCounts struct {
	MicroClear int
	Compaction int
	Handoff    int
}

type contextLayerEntry struct {
	counts contextLayerCounts
	seenAt time.Time
}

var contextLayerTracker struct {
	mu sync.Mutex
	m  map[string]contextLayerEntry
}

// recordContextLayerEvent 记一次 micro_clear / compaction / handoff 事件。
// 进程内账本有界（TTL + 容量 FIFO），失败不影响任何请求判定。
func recordContextLayerEvent(key, kind string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	now := time.Now()
	contextLayerTracker.mu.Lock()
	defer contextLayerTracker.mu.Unlock()
	if contextLayerTracker.m == nil {
		contextLayerTracker.m = make(map[string]contextLayerEntry)
	}
	for k, e := range contextLayerTracker.m {
		if now.Sub(e.seenAt) > contextLayerTTL {
			delete(contextLayerTracker.m, k)
		}
	}
	e := contextLayerTracker.m[key]
	e.seenAt = now
	switch kind {
	case contextLayerMicroClear:
		e.counts.MicroClear++
	case contextLayerCompaction:
		e.counts.Compaction++
	case contextLayerHandoff:
		e.counts.Handoff++
	default:
		return
	}
	if _, exists := contextLayerTracker.m[key]; !exists && len(contextLayerTracker.m) >= contextLayerMaxEntries {
		oldest, oldestAt := "", time.Time{}
		for k, v := range contextLayerTracker.m {
			if oldest == "" || v.seenAt.Before(oldestAt) {
				oldest, oldestAt = k, v.seenAt
			}
		}
		if oldest != "" {
			delete(contextLayerTracker.m, oldest)
		}
	}
	contextLayerTracker.m[key] = e
}

// contextLayerCountsOf 返回某会话键的累计三层事件计数。
func contextLayerCountsOf(key string) contextLayerCounts {
	contextLayerTracker.mu.Lock()
	defer contextLayerTracker.mu.Unlock()
	return contextLayerTracker.m[strings.TrimSpace(key)].counts
}

// writeContextScratchpad 在 runDir 落一份有界 scratchpad note（best-effort）：
// 持久化进度以 record_progress 为准，本文件只是三层分工的宿主侧观测锚点，
// 不注入 system prompt（保证 1B 缓存断点逐字节稳定）。
func writeContextScratchpad(scope contextKnobScope, counts contextLayerCounts) {
	if !contextKnobsEnabled(scope) || !defaultContextKnobProfile(scope.Lane, scope.Category).Scratchpad ||
		strings.TrimSpace(scope.RunDir) == "" {
		return
	}
	prof := defaultContextKnobProfile(scope.Lane, scope.Category)
	prof.MicroRatio = readBoundedFloatSetting(scope.PG, contextMicroRatioSetting, prof.MicroRatio, contextMicroRatioFloor, contextMicroRatioCeil)
	prof.AutoRatio = readBoundedFloatSetting(scope.PG, contextAutoRatioSetting, prof.AutoRatio, contextAutoRatioFloor, contextAutoRatioCeil)
	prof.Scratchpad = readBoundedBoolSetting(scope.PG, contextScratchpadSetting, prof.Scratchpad)
	if !prof.Scratchpad {
		return
	}
	body := fmt.Sprintf("# 三层上下文分工 scratchpad（只读观测）\n"+
		"- 稳定段/动态段：systemWithCachePrefixDiagnosed 标注，断点后无逐请求易变内容\n"+
		"- 持久化进度：record_progress（activity 表，压缩后仍可回读）\n"+
		"- 旋钮：lane=%s category=%s micro=%.2f auto=%.2f\n"+
		"- 事件计数：micro_clear=%d compaction=%d handoff=%d\n",
		scope.Lane, normalizeContextCategory(scope.Category), prof.MicroRatio, prof.AutoRatio,
		counts.MicroClear, counts.Compaction, counts.Handoff)
	if len(body) > contextScratchpadMaxBytes {
		body = body[:contextScratchpadMaxBytes]
	}
	path := filepath.Join(scope.RunDir, contextScratchpadFile)
	tmp := path + ".tmp"
	// P1-6：RunDir 由 agentcred.ChownToAgent 交给 UID 65534，agent 可预置
	// context-scratchpad.md.tmp 软链指向任意 root 可写文件。O_EXCL|O_NOFOLLOW
	// 在 fd 级拒绝已存在文件与软链；写失败一律保留现场，不再 os.Remove(tmp)。
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|openNoFollow, 0o600)
	if err != nil {
		log.Printf("[context-knobs] scratchpad 临时文件安全打开失败（best-effort）: %v", err)
		return
	}
	fi, err := f.Stat()
	// P2-32：仅在确认 .tmp 仍是本进程创建的 root 属主普通文件时清理，
	// 避免预置软链/第三方文件被 os.Remove 株连，同时消除永久 EEXIST。
	cleanupTmp := func() {
		if lfi, lerr := os.Lstat(tmp); lerr == nil && contextScratchpadOwnerOK(lfi) && os.SameFile(fi, lfi) {
			_ = os.Remove(tmp)
		}
	}
	if err != nil || !contextScratchpadOwnerOK(fi) {
		_ = f.Close()
		cleanupTmp()
		log.Printf("[context-knobs] scratchpad 临时文件校验失败（best-effort）: fi=%v err=%v", fi, err)
		return
	}
	if n, err := f.Write([]byte(body)); err != nil || n != len(body) {
		_ = f.Close()
		cleanupTmp()
		log.Printf("[context-knobs] scratchpad 写入失败（best-effort）: n=%d err=%v", n, err)
		return
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		cleanupTmp()
		log.Printf("[context-knobs] scratchpad 落盘同步失败（best-effort）: %v", err)
		return
	}
	if err := f.Close(); err != nil {
		cleanupTmp()
		log.Printf("[context-knobs] scratchpad 关闭失败（best-effort）: %v", err)
		return
	}
	// rename 前复核终态路径：拒绝 agent 预置的软链/目录/非 root 属主文件。
	// 选 Lstat 复核而非 root 专属 0700 子目录：保持 scratchpad 落点与既有
	// 观测/测试一致；且 rename 本身不跟随软链，复核后的残余竞态只替换目录项。
	if fi, err := os.Lstat(path); err == nil {
		if !contextScratchpadOwnerOK(fi) {
			log.Printf("[context-knobs] scratchpad 终态路径校验失败，拒绝 rename（best-effort）: mode=%v", fi.Mode())
			return
		}
	} else if !os.IsNotExist(err) {
		log.Printf("[context-knobs] scratchpad 终态路径 Lstat 失败，拒绝 rename（best-effort）: %v", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("[context-knobs] scratchpad 原子替换失败（best-effort）: %v", err)
	}
}

// contextScratchpadOwnerOK 校验 fd/Lstat 指向的是普通文件，且 root 运行时属主为 root。
// 非 root 部署下无法以 root 身份写他人文件，跳过属主检查以免误拒自身创建的文件。
func contextScratchpadOwnerOK(fi os.FileInfo) bool {
	if fi == nil || !fi.Mode().IsRegular() {
		return false
	}
	if os.Geteuid() != 0 {
		return true
	}
	return contextScratchpadOwnerIsRoot(fi)
}

// contextLayerCompactor 包裹任意 norma/harness Compactor，仅从前后消息数组
// 差分计数三层事件（micro_clear / compaction），不改策略与任何请求字节。
type contextLayerCompactor struct {
	inner      harness.Compactor
	sessionKey string
}

func countMicroCleared(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type != llm.BlockToolResult {
				continue
			}
			if len(b.Content) == 1 && b.Content[0].Type == llm.BlockText &&
				b.Content[0].Text == normaMicroClearedMessage {
				n++
			}
		}
	}
	return n
}

func (c *contextLayerCompactor) account(before, after []llm.Message) {
	if c == nil {
		return
	}
	if countMicroCleared(after) > countMicroCleared(before) {
		recordContextLayerEvent(c.sessionKey, contextLayerMicroClear)
	}
	if llm.LastBoundaryIndex(after) > llm.LastBoundaryIndex(before) {
		recordContextLayerEvent(c.sessionKey, contextLayerCompaction)
	}
}

func (c *contextLayerCompactor) Pre(ctx context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message {
	out := c.inner.Pre(ctx, msgs, lastInputTokens)
	c.account(msgs, out)
	return out
}

func (c *contextLayerCompactor) Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	out, ok := c.inner.Reactive(ctx, msgs)
	c.account(msgs, out)
	if ok && llm.LastBoundaryIndex(out) <= llm.LastBoundaryIndex(msgs) {
		recordContextLayerEvent(c.sessionKey, contextLayerCompaction)
	}
	return out, ok
}

func (c *contextLayerCompactor) IsOverflow(err error) bool { return c.inner.IsOverflow(err) }

// attachContextLayerCompactor 以与 agentcore.NewSession 完全相同的构造包一层
// 只读 compactor 记账，不变更压缩策略（Compactor 优先 / Compaction 内置）。
func attachContextLayerCompactor(opts *agentcore.Options, sessionKey string) {
	if opts == nil {
		return
	}
	var inner harness.Compactor
	switch {
	case opts.Compactor != nil:
		inner = opts.Compactor
	case opts.Compaction != nil && opts.Provider != nil:
		inner = compaction.New(*opts.Compaction, compaction.ProviderSummarizer(opts.Provider, opts.MaxTokens, opts.NonStreaming))
		opts.Compaction = nil
	default:
		return
	}
	// NOA 等实现了 harness.ContextView 的 compactor 依赖请求投影接管；
	// 包一层只读记账会丢失 ContextView 断言，导致用户开启 NOA 后视图投影
	// 与归档压缩被静默禁用。此处保持原 compactor 不变（NOA 自带记账）。
	if _, ok := inner.(harness.ContextView); ok {
		return
	}
	// arch/1.5：planner/worker/mainagent 的 norma 内置 Compactor 同样必须过
	// 净释放门槛与确定性裁剪回退；chat lane 已由 enablePinnedCompactSnap 挂过 guard。
	if _, already := inner.(*compactReleaseGuard); !already {
		if _, isNorma := inner.(*compaction.Compactor); isNorma {
			inner = &compactReleaseGuard{inner: inner}
		}
	}
	opts.Compactor = &contextLayerCompactor{inner: inner, sessionKey: strings.TrimSpace(sessionKey)}
}
