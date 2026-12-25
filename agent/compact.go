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
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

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
)

// CompactReport 是一次压缩事件的度量（压缩前后 token、保留条目数、块统计）
// ——经 meter 回调外泄（chat 侧记 log；卡面「供 G-08 消费」的观测点）。
type CompactReport struct {
	BeforeTokens int
	AfterTokens  int
	KeptItems    int // verbatim 保留条目数（约束+发现+摘要）
	Blocks       int
	FailedBlocks int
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
func ParallelSummarizer(prov llm.Provider, meter func(CompactReport)) compaction.Summarizer {
	return func(ctx context.Context, msgs []llm.Message) (string, error) {
		if prov == nil {
			return "", fmt.Errorf("compact: 无 provider 可用")
		}
		blocks := splitIntoBlocks(msgs)
		if len(blocks) == 0 {
			return "", fmt.Errorf("compact: 空历史无可压缩")
		}
		before := compaction.EstimateTokens(msgs) * 4 / 3
		summaries := summarizeBlocksParallel(ctx, prov, blocks, compactBlockTimeout)
		merged := MergeSummary(summaries)
		failed, kept := 0, 0
		for _, cs := range summaries {
			if strings.HasPrefix(cs.Narrative, "[本块摘要失败") {
				failed++
			}
			kept += len(cs.UserConstraints) + len(cs.ActiveFindings) + len(cs.ToolDigests)
		}
		after := len(merged) / 4 // 合并文本的粗略 token 口径（~4 chars/token）
		if meter != nil {
			meter(CompactReport{BeforeTokens: before, AfterTokens: after,
				KeptItems: kept, Blocks: len(blocks), FailedBlocks: failed})
		}
		log.Printf("[compact] 并行压缩完成：块=%d 失败=%d verbatim保留=%d 估算 %d→%d tokens",
			len(blocks), failed, kept, before, after)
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
	if opts == nil || opts.Compaction == nil || prov == nil || opts.Compactor != nil {
		return
	}
	cfg := *opts.Compaction
	inner := compaction.New(cfg, ParallelSummarizer(prov, meter))
	opts.Compaction = nil
	if savePreCompact == nil {
		opts.Compactor = inner
		return
	}
	opts.Compactor = &snapshotCompactor{inner: inner, save: savePreCompact}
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
