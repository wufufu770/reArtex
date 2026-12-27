package agent

// 命名警示：本文件是**知识图谱压缩**（探索图的冷节点 → digest 节点），**不是对话压缩**。
//
// 为什么专门说明：一个仓库里曾经有两个含义相反的 "compaction"：
//   - 本文件（旧名 agent/compaction.go）：改写**持久的知识图谱**，会调 AddDigest /
//     SupersedeDigests ⇒ 不可逆地改数据；
//   - third_party/norma/compaction：只改**模型看到的上下文**（历史仍在消息数组里，
//     只有边界之后的消息被送出）⇒ 非破坏。
//
// 名字混在一起会让后来者继承错误的保证（「压缩只是换个视图，用户的对话历史不会消失」
// 这句话对前者不成立）。故改名为 cold_digest.go，并在此写明区别。
//
// cold-digest §4/§5/§7: the Compactor ties the pure algorithms (coldgraph.go)
// to the store (db/digest.go) and the LLM. It runs in two modes:
//
//	maintain — cheap, synchronous, once per planner round: bump round_no,
//	           recompute hot/cold, stamp/clear cold_since_round (§2.3). This is
//	           the bookkeeping the planner does anyway; it never calls the LLM.
//	minor/major — background, off the planner hot path (§7): group cold nodes
//	           and compress each ≥2 block into a digest via the LLM. minor folds
//	           only the not-yet-covered cold set (tiered append); major re-derives
//	           the whole grouping from source and merges fragments (§5.1/§5.2),
//	           reusing bodies whose signature is unchanged (§5.3).
//
// Concurrency: one compaction per task at a time (mutex), ≥cooldown between runs,
// and a commit-time liveness recheck drops any member that revived while the body
// was being generated so a digest never covers a hot node.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
	"golang.org/x/sync/singleflight"
)

// Compactor performs background cold-node compaction for many explorations.
type Compactor struct {
	prov     llm.Provider
	model    string
	params   coldParams
	n, m     int           // minor / major thresholds (§7 N=20, M=8)
	cooldown time.Duration // min gap between compactions per task (§7 60s)
	maxDur   time.Duration // hard cap on one background compaction

	mu      sync.Mutex
	running map[int64]bool
	lastRun map[int64]time.Time
	// blockFails 记录每个块连续压缩失败的次数（COMPACT-1）：达到上限后本轮
	// 跳过该块，避免「毒丸块」在每轮都重试同一段内容。成员签名 → 次数。
	blockFails map[string]int
}

// COMPACT-1（0.18.102）：冷图压缩失败治理。此前 compress 失败只记一行日志：
// 空 body 不重试、所有块共享 5 分钟总预算（一个卡死的块能吃掉后面全部块）、
// 同一块下一轮继续重试。
const (
	// CARD-02：冷图压缩单块最多 1 次 LLM 尝试；同一 (model, provider 类型) 端点
	// 出现连续失败后即自学习降级到确定性兜底，不再对已证伪端点重复付费。
	// 不依赖 4A 能力表（生产可能无证明行），不按模型名硬编码策略。
	coldCompressBlockTimeout = 90 * time.Second
	// coldBlockMaxFailures 是同一块连续失败多少次后跳过（毒丸出队）。
	coldBlockMaxFailures = 1
	// coldEndpointFailsMax 是自学习失败计数账的有界容量。
	coldEndpointFailsMax = 256
	// coldEndpointCooldown 是 fail-fast 后的恢复探测冷却：避免一次瞬时抖动
	// 把端点永久标死（因 fail-fast 不再发请求就永远无法成功清零）。
	coldEndpointCooldown = 10 * time.Minute
	// coldDigestMaxTokens 是压缩请求的输出上限。1500 时 thinking 开启的模型常把
	// 预算吃光、返回空 body（内网实测 95% 空 body）。（COLD-DIGEST-1）
	coldDigestMaxTokens = 4000
	// coldFallbackMaxRunes 是确定性兜底摘要的长度上限。
	coldFallbackMaxRunes = 800
)

type coldEndpointFailState struct {
	count int
	at    time.Time
}

var (
	coldEndpointMu    sync.Mutex
	coldEndpointFails = map[string]coldEndpointFailState{}
)

// coldCompactionScopeKey 把本次压缩所属探索 ID 透传进 compress（不改动其公开
// 签名），使端点失败账按任务维度隔离。
type coldCompactionScopeKey struct{}

func withColdCompactionExpID(ctx context.Context, expID int64) context.Context {
	return context.WithValue(ctx, coldCompactionScopeKey{}, expID)
}

func coldCompactionExpIDFrom(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	id, ok := ctx.Value(coldCompactionScopeKey{}).(int64)
	return id, ok && id > 0
}

// coldEndpointKey 只取模型名与 provider 运行时类型做失败信号键（不是策略选择，
// 不按模型名分支行为）；同基础键用于兼容性入口，生产失败账再按任务/实例加维度。
func coldEndpointKey(model string, prov llm.Provider) string {
	return model + "|" + fmt.Sprintf("%T", prov)
}

// coldEndpointKeyFor 把失败信号隔离到当前探索/Compactor 实例维度：一个任务的
// 瞬时失败不再拖垮全进程同模型端点 10 分钟（爆炸半径限于本次压缩）。
func (c *Compactor) coldEndpointKeyFor(ctx context.Context) string {
	base := coldEndpointKey(c.model, c.prov)
	if expID, ok := coldCompactionExpIDFrom(ctx); ok {
		return base + "|exp" + strconv.FormatInt(expID, 10)
	}
	return base + "|inst" + fmt.Sprintf("%p", c)
}

func coldEndpointDegraded(key string, now time.Time) bool {
	coldEndpointMu.Lock()
	defer coldEndpointMu.Unlock()
	st, ok := coldEndpointFails[key]
	return ok && st.count > 0 && now.Sub(st.at) < coldEndpointCooldown
}

func coldEndpointMarkFailure(key string) {
	coldEndpointMu.Lock()
	defer coldEndpointMu.Unlock()
	if len(coldEndpointFails) >= coldEndpointFailsMax {
		coldEndpointFails = map[string]coldEndpointFailState{}
	}
	prev := coldEndpointFails[key]
	coldEndpointFails[key] = coldEndpointFailState{count: prev.count + 1, at: time.Now()}
}

func coldEndpointClearFailure(key string) {
	coldEndpointMu.Lock()
	defer coldEndpointMu.Unlock()
	delete(coldEndpointFails, key)
	// 传入基础键时（兼容既有清零入口）连同该端点下所有任务/实例分片一并清理；
	// 传入分片键时只精确清掉该分片，不波及其他任务的失败账。
	prefix := key + "|"
	for k := range coldEndpointFails {
		if strings.HasPrefix(k, prefix) {
			delete(coldEndpointFails, k)
		}
	}
}

// coldFallbackDigest 在压缩彻底失败时产出一段确定性摘要：按块成员顺序拼接
// 节点摘要并截断。宁可牺牲细节，也不让这一片永远压在冷区反复重试。
// 无任何可用摘要时返回空串（仍按失败处理）。
func coldFallbackDigest(b block, nodeByID map[int64]*db.Node) string {
	var sb strings.Builder
	for _, id := range b.Members {
		s := strings.TrimSpace(nodeSummary(nodeByID[id]))
		if s == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("；")
		}
		sb.WriteString(s)
		if len([]rune(sb.String())) >= coldFallbackMaxRunes {
			break
		}
	}
	out := []rune(sb.String())
	if len(out) > coldFallbackMaxRunes {
		out = out[:coldFallbackMaxRunes]
	}
	return string(out)
}

// NewCompactor builds a compactor. prov/model are used for the §4 body LLM call
// (same model the agent runs on, per §4). A nil Compactor is a safe no-op.
func NewCompactor(prov llm.Provider, model string) *Compactor {
	return &Compactor{
		prov:       prov,
		model:      model,
		params:     defaultColdParams(),
		n:          20,
		m:          8,
		cooldown:   60 * time.Second,
		maxDur:     5 * time.Minute,
		running:    map[int64]bool{},
		lastRun:    map[int64]time.Time{},
		blockFails: map[string]int{},
	}
}

// OnPlannerRound is the single entry the planner calls each wake-up. It bumps the
// round, maintains the cold stamps synchronously, then (if a threshold is hit and
// no compaction is running / cooling down) launches a background compaction that
// outlives this planner round.
func (c *Compactor) OnPlannerRound(ctx context.Context, ts *db.ExplorationStore) {
	if c == nil || c.prov == nil || ts == nil {
		return
	}
	round, uncompressed, activeDigests, err := c.maintain(ts)
	if err != nil {
		log.Printf("[compaction] maintain exp=%d: %v", ts.ID(), err)
		return
	}
	needMinor := uncompressed >= c.n
	needMajor := activeDigests >= c.m
	if !needMinor && !needMajor {
		return
	}
	if !c.tryStart(ts.ID()) {
		return // already running, or within cooldown —派生态最终一致，下轮再压
	}
	go func() {
		defer c.finish(ts.ID())
		bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.maxDur)
		defer cancel()
		// 压缩是裸 provider 调用（compress 里直接 prov.Complete），不经过 agentcore
		// 的会话循环，所以 ctx 上没有 session id；按 session-id 头做提示缓存/粘性
		// 路由的网关（opencode zen 缺 x-opencode-session 直接 400）就收不到该头。
		// 这里补一个按探索稳定的 id：同一探索的所有压缩请求共享它，既能带上头，
		// 也让 llmrec 能把这次调用的 token 归因回该探索（此前记不到）。
		bg = transcript.WithSessionID(bg, fmt.Sprintf("exp%d-compactor", ts.ID()))
		if needMajor {
			c.major(bg, ts)
		} else {
			c.minor(bg, ts)
		}
	}()
	_ = round
}

// maintain bumps round_no, recomputes hot/cold over the whole graph, and applies
// the cold_since_round stamp/clear ops (§2.3). Returns the new round plus the
// counts that drive the trigger: how many eligible-cold nodes are not yet covered
// (minor) and how many active digests exist (major).
func (c *Compactor) maintain(ts *db.ExplorationStore) (round int64, uncompressed, activeDigests int, err error) {
	round, err = ts.BumpRound()
	if err != nil {
		return
	}
	// G2（方案 v10 §15）：读图走 TTL 缓存（写回照旧 —— 下面的 stamp ops 决策在
	// 快照上算完照常落库，缓存只消除重复的全量读图）。
	g, _, err := loadColdGraphCached(ts)
	if err != nil {
		return
	}
	stamps, err := ts.ColdStamps()
	if err != nil {
		return
	}
	hot := g.hotSet()
	structCold := g.structuralCold(hot)
	ops := computeStampOps(structCold, stamps, round)
	if err = ts.ApplyStampOps(toDBStampOps(ops)); err != nil {
		return
	}
	applyStampsInPlace(stamps, ops)
	elig := g.eligibleCold(structCold, stamps, round, c.params)
	covered, err := ts.CoveredMembers()
	if err != nil {
		return
	}
	for id := range elig {
		if _, ok := covered[id]; !ok {
			uncompressed++
		}
	}
	ad, err := ts.ActiveDigests()
	if err != nil {
		return
	}
	activeDigests = len(ad)
	return
}

// minor folds the not-yet-covered eligible-cold set into new digest segments
// (tiered append, §5). Existing digests are untouched.
func (c *Compactor) minor(ctx context.Context, ts *db.ExplorationStore) {
	round, err := ts.RoundNo()
	if err != nil {
		return
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		return
	}
	stamps, err := ts.ColdStamps()
	if err != nil {
		return
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		return
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		return
	}
	hot := g.hotSet()
	elig := g.eligibleCold(g.structuralCold(hot), stamps, round, c.params)
	uncompressed := map[int64]bool{}
	for id := range elig {
		if _, ok := covered[id]; !ok {
			uncompressed[id] = true
		}
	}
	blocks := g.group(uncompressed, c.params)
	if len(blocks) == 0 {
		return // this batch has no ≥2 connected/shared-parent block — nothing to fold (§7)
	}
	for _, b := range blocks {
		if c.blockPoisoned(b) {
			log.Printf("[compaction] exp=%d block=%v 连续失败已达上限，本轮跳过（毒丸出队）", ts.ID(), b.Members)
			continue
		}
		c.foldBlock(ctx, ts, g, b, nodeByID, cvers, c.generationFor(b, nil))
	}
	// A minor may have pushed the segment count over M → merge in the same run.
	if ad, e := ts.ActiveDigests(); e == nil && len(ad) >= c.m {
		c.major(ctx, ts)
	}
}

// major re-derives the whole grouping from source over ALL eligible-cold nodes
// (§5.1 回源重压), then reconciles against the active digests by signature:
// unchanged blocks keep their digest (no LLM), stale digests are superseded, and
// new/changed blocks are compressed afresh. This is where tiered fragments of one
// direction merge and where "later became connected" blocks unify (§5.2).
func (c *Compactor) major(ctx context.Context, ts *db.ExplorationStore) {
	round, err := ts.RoundNo()
	if err != nil {
		return
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		return
	}
	stamps, err := ts.ColdStamps()
	if err != nil {
		return
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		return
	}
	active, err := ts.ActiveDigests()
	if err != nil {
		return
	}
	hot := g.hotSet()
	elig := g.eligibleCold(g.structuralCold(hot), stamps, round, c.params)
	blocks := g.group(elig, c.params)

	bySig := map[string]*db.Node{}
	for _, d := range active {
		sig, _ := digestSigGen(d)
		bySig[sig] = d
	}
	desired := map[string]bool{}
	var toCreate []block
	for _, b := range blocks {
		sig := blockSignature(b, cvers)
		desired[sig] = true
		if _, ok := bySig[sig]; ok {
			continue // unchanged → reuse the existing digest, skip LLM (§5.3)
		}
		toCreate = append(toCreate, b)
	}
	// Supersede stale digests FIRST (atomic drop of their covers edges) so a member
	// is never covered by both an old and a new digest (§5.1 one-member-one-digest).
	var stale []int64
	for _, d := range active {
		sig, _ := digestSigGen(d)
		if !desired[sig] {
			stale = append(stale, d.ID)
		}
	}
	if err := ts.SupersedeDigests(stale); err != nil {
		log.Printf("[compaction] supersede exp=%d: %v", ts.ID(), err)
	}
	for _, b := range toCreate {
		if c.blockPoisoned(b) {
			log.Printf("[compaction] exp=%d block=%v 连续失败已达上限，本轮跳过（毒丸出队）", ts.ID(), b.Members)
			continue
		}
		c.foldBlock(ctx, ts, g, b, nodeByID, cvers, c.generationFor(b, active))
	}
}

// blockKey 是块的身份：成员 id 排序后拼接（分组顺序不保证稳定）。
func blockKey(b block) string {
	ids := append([]int64(nil), b.Members...)
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var sb strings.Builder
	for _, id := range ids {
		sb.WriteString(strconv.FormatInt(id, 10))
		sb.WriteByte(',')
	}
	return sb.String()
}

// blockPoisoned 报告该块是否已连续失败到上限（本轮不再请求模型）。
func (c *Compactor) blockPoisoned(b block) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blockFails[blockKey(b)] >= coldBlockMaxFailures
}

// markBlockFailure 记一次失败并返回累计次数。
func (c *Compactor) markBlockFailure(b block) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blockFails == nil {
		c.blockFails = map[string]int{}
	}
	k := blockKey(b)
	c.blockFails[k]++
	return c.blockFails[k]
}

// clearBlockFailure 在成功后清零该块的失败计数。
func (c *Compactor) clearBlockFailure(b block) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.blockFails, blockKey(b))
}

// foldBlock compresses one block and writes its digest — with a commit-time
// liveness recheck (§ concurrency): between grouping and write the graph may have
// changed, so any member that has since gone hot (revived) is dropped from the
// covers set. If the block dissolves below K it is skipped.
func (c *Compactor) foldBlock(ctx context.Context, ts *db.ExplorationStore, g *coldGraph, b block, nodeByID map[int64]*db.Node, cvers map[int64]int, generation int) {
	// COMPACT-1：单块独立超时，避免一个卡死的块吃光整轮共享预算。
	blockCtx, cancel := context.WithTimeout(ctx, coldCompressBlockTimeout)
	blockCtx = withColdCompactionExpID(blockCtx, ts.ID())
	body, err := c.compress(blockCtx, g, b, nodeByID)
	cancel()
	if err != nil {
		fails := c.markBlockFailure(b)
		log.Printf("[compaction] compress exp=%d block=%v fails=%d: %v", ts.ID(), b.Members, fails, err)
		// COLD-DIGEST-1（0.18.134）：连续失败到上限后用确定性摘要兜底，让这一片
		// 不再无限重试，也不永远压在冷区（摘要就是成员节点原文的截断拼接）。
		if fails < coldBlockMaxFailures {
			return
		}
		fb := coldFallbackDigest(b, nodeByID)
		if fb == "" {
			return
		}
		log.Printf("[compaction] exp=%d block=%v 用确定性兜底摘要（%d 字符）", ts.ID(), b.Members, len([]rune(fb)))
		body = fb
		// 兜底摘要不是模型压缩成功：保留已达上限的 blockFails，使 blockPoisoned
		// 在后续轮次生效（毒丸出队），不再重复请求模型/重写兜底摘要。
	} else if body != "" {
		// 仅模型成功产出非空正文才清零连续失败计数。
		c.clearBlockFailure(b)
	} else {
		c.markBlockFailure(b)
		return
	}
	// Re-read fresh state and drop any member that revived while we compressed.
	fresh, _, err := loadColdGraph(ts)
	if err != nil {
		return
	}
	freshHot := fresh.hotSet()
	members := make([]int64, 0, len(b.Members))
	for _, mID := range b.Members {
		if !freshHot[mID] {
			members = append(members, mID)
		}
	}
	if len(members) < c.params.K {
		return // block revived out from under us — leave those nodes hot, don't fold
	}
	final := block{Members: members, Anchors: b.Anchors}
	payload := digestPayload(body, final, nodeByID, generation, blockSignature(final, cvers))
	if _, err := ts.AddDigest(payload, members); err != nil {
		log.Printf("[compaction] add digest exp=%d: %v", ts.ID(), err)
	}
}

// generationFor computes a digest's重摘代次 (§1): 1 for a fresh fold; for a major
// merge, max(generation) over the active digests that overlap this block's
// members, +1.
func (c *Compactor) generationFor(b block, active []*db.Node) int {
	if len(active) == 0 {
		return 1
	}
	memberSet := make(map[int64]bool, len(b.Members))
	for _, m := range b.Members {
		memberSet[m] = true
	}
	best := 0
	for _, d := range active {
		_, gen := digestSigGen(d)
		for _, m := range digestMemberIDs(d) {
			if memberSet[m] {
				if gen > best {
					best = gen
				}
				break
			}
		}
	}
	return best + 1
}

// tryStart acquires the per-task compaction lock, honoring the cooldown.
func (c *Compactor) tryStart(expID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[expID] {
		return false
	}
	if t, ok := c.lastRun[expID]; ok && time.Since(t) < c.cooldown {
		return false
	}
	c.running[expID] = true
	return true
}

func (c *Compactor) finish(expID int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running[expID] = false
	c.lastRun[expID] = time.Now()
}

// --- helpers: db ↔ coldgraph ---

// G2（方案 v10 §15）冷图读路径的进程内 TTL 缓存。
//
// 为什么需要它：全量读图（LIMIT 1<<30 的 Nodes+Edges + 建邻接表）在一个 planner
// 轮内最多发生两次（OnPlannerRound→maintain 一次 + graphOverviewData 一次），worker
// 每领一条意图又经 graphOverviewData 再来一次 —— 图越大这笔重复越贵。给「读出来的
// 图数据」加 TTL 缓存（键=explorationID，TTL 10s），三条读路径共享同一份 ≤10s 旧的
// 快照；singleflight 合并同一时刻的并发重建。
//
// 边界（刻意的）：
//   - maintain 的【写回】不经过缓存 —— BumpRound / ApplyStampOps 照跑，缓存只省
//     读图本身（决策照旧在快照上算，≤10s 的陈旧由 R=6 的去抖窗吸收）；
//   - 后台压缩（minor/major/foldBlock 的活性复查）仍走 loadColdGraph 直读 ——
//     那些位置的新鲜度是正确性要求（§并发 liveness recheck），不进缓存。
//
// 并发：coldGraph 建完后只读（所有方法都是纯计算、返回新 map），跨 goroutine 共享
// 安全；条目读写由 coldGraphMu 保护，singleflight 保证同 key 并发重建只跑一次。
const coldGraphCacheTTL = 10 * time.Second

type coldGraphCacheEntry struct {
	g    *coldGraph
	byID map[int64]*db.Node
	at   time.Time
}

var (
	coldGraphMu    sync.Mutex
	coldGraphCache = map[int64]*coldGraphCacheEntry{}
	coldGraphSF    singleflight.Group
)

// loadColdGraphCached 是 loadColdGraph 的 TTL 缓存版，供读路径使用。
func loadColdGraphCached(ts *db.ExplorationStore) (*coldGraph, map[int64]*db.Node, error) {
	key := ts.ID()
	if e := lookupColdGraph(key); e != nil {
		return e.g, e.byID, nil
	}
	v, err, _ := coldGraphSF.Do(strconv.FormatInt(key, 10), func() (any, error) {
		if e := lookupColdGraph(key); e != nil {
			// 排队期间已有并发调用方重建完：直接复用（double-check），不再读库。
			return e, nil
		}
		g, byID, err := loadColdGraph(ts)
		if err != nil {
			return nil, err // 读失败不缓存，照旧把错误交给调用方
		}
		e := &coldGraphCacheEntry{g: g, byID: byID, at: time.Now()}
		storeColdGraph(key, e)
		return e, nil
	})
	if err != nil {
		return nil, nil, err
	}
	e := v.(*coldGraphCacheEntry)
	return e.g, e.byID, nil
}

func lookupColdGraph(key int64) *coldGraphCacheEntry {
	coldGraphMu.Lock()
	defer coldGraphMu.Unlock()
	if e, ok := coldGraphCache[key]; ok && time.Since(e.at) < coldGraphCacheTTL {
		return e
	}
	return nil
}

func storeColdGraph(key int64, e *coldGraphCacheEntry) {
	coldGraphMu.Lock()
	defer coldGraphMu.Unlock()
	// 活跃探索数有限；存入时顺手清掉过期条目，避免长进程里 map 无界增长。
	for k, old := range coldGraphCache {
		if time.Since(old.at) >= coldGraphCacheTTL {
			delete(coldGraphCache, k)
		}
	}
	coldGraphCache[key] = e
}

// loadColdGraph reads the exploration's nodes + edges and builds the cold-graph
// view plus an id→node index (for summaries/payload during compression).
func loadColdGraph(ts *db.ExplorationStore) (*coldGraph, map[int64]*db.Node, error) {
	// Compaction must see the WHOLE graph, not the default row caps — pass a very
	// high limit so the LIMIT clause is effectively unbounded for real task sizes.
	const allRows = 1 << 30
	nodes, err := ts.Nodes(allRows)
	if err != nil {
		return nil, nil, err
	}
	edges, err := ts.Edges(allRows)
	if err != nil {
		return nil, nil, err
	}
	cgNodes := make([]cgNode, 0, len(nodes))
	byID := make(map[int64]*db.Node, len(nodes))
	for _, n := range nodes {
		cgNodes = append(cgNodes, cgNode{ID: n.ID, Kind: n.Kind, State: n.State})
		byID[n.ID] = n
	}
	cgEdges := make([]cgEdge, 0, len(edges))
	for _, e := range edges {
		cgEdges = append(cgEdges, cgEdge{From: e.From, Rel: e.Rel, To: e.To})
	}
	return newColdGraph(cgNodes, cgEdges), byID, nil
}

func toDBStampOps(ops []stampOp) []db.StampOp {
	out := make([]db.StampOp, len(ops))
	for i, o := range ops {
		out[i] = db.StampOp{ID: o.ID, Set: o.Set, Round: o.Round}
	}
	return out
}

// applyStampsInPlace folds the just-applied ops into the in-memory stamp map so
// eligibility can be computed immediately without a re-read.
func applyStampsInPlace(stamps map[int64]*int64, ops []stampOp) {
	for _, o := range ops {
		if o.Set {
			r := o.Round
			stamps[o.ID] = &r
		} else {
			stamps[o.ID] = nil
		}
	}
}

// --- helpers: digest payload ---

// digestPayload builds the digest node payload (cold-digest §1): the body, the
// member ids split by kind (restore cache; source of truth is the covers edges),
// the anchor ids, the generation, and the change-detection signature.
func digestPayload(body string, b block, nodeByID map[int64]*db.Node, generation int, signature string) map[string]any {
	var facts, intents []int64
	for _, m := range b.Members {
		if n := nodeByID[m]; n != nil && n.Kind == db.KindIntent {
			intents = append(intents, m)
		} else {
			facts = append(facts, m)
		}
	}
	return map[string]any{
		"body":       body,
		"member_ids": map[string]any{"facts": facts, "intents": intents},
		"anchor_ids": b.Anchors,
		"generation": generation,
		"signature":  signature,
	}
}

func digestSigGen(n *db.Node) (string, int) {
	var p struct {
		Signature  string `json:"signature"`
		Generation int    `json:"generation"`
	}
	_ = json.Unmarshal(n.Payload, &p)
	return p.Signature, p.Generation
}

func digestMemberIDs(n *db.Node) []int64 {
	var p struct {
		MemberIDs struct {
			Facts   []int64 `json:"facts"`
			Intents []int64 `json:"intents"`
		} `json:"member_ids"`
	}
	_ = json.Unmarshal(n.Payload, &p)
	return append(append([]int64{}, p.MemberIDs.Facts...), p.MemberIDs.Intents...)
}

// --- helpers: compression input + LLM (§4) ---

func nodeSummary(n *db.Node) string {
	if n == nil {
		return ""
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok {
			return s
		}
		if t, ok := p["text"].(string); ok {
			return t
		}
	}
	return ""
}

func nodeConfidence(n *db.Node) string {
	if n == nil {
		return ""
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if c, ok := p["confidence"].(string); ok {
			return c
		}
	}
	return ""
}

// buildCompressionInput renders the connected sub-graph for the §4 prompt:
// member nodes (summary + id + kind + state + confidence), the internal blood
// edges among members, and — for a §3.1 shared-parent group — the anchor parents
// as context ("共同父 #p"), which are NOT members.
func buildCompressionInput(g *coldGraph, b block, nodeByID map[int64]*db.Node) string {
	memberSet := make(map[int64]bool, len(b.Members))
	for _, m := range b.Members {
		memberSet[m] = true
	}
	var sb strings.Builder
	sb.WriteString("【成员节点（要压缩的）】：\n")
	for _, m := range b.Members {
		n := nodeByID[m]
		kind := "fact"
		if n != nil && n.Kind == db.KindIntent {
			kind = "intent"
		}
		state := ""
		if n != nil {
			state = n.State
		}
		line := fmt.Sprintf("- #%d [%s/%s] %s", m, kind, state, nodeSummary(n))
		if conf := nodeConfidence(n); conf != "" {
			line += fmt.Sprintf(" (confidence=%s)", conf)
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	// internal edges among members
	var edgeLines []string
	for _, m := range b.Members {
		for _, to := range g.children[m] {
			if memberSet[to] {
				edgeLines = append(edgeLines, fmt.Sprintf("- #%d 产出/派生→ #%d", m, to))
			}
		}
	}
	if len(edgeLines) > 0 {
		sb.WriteString("\n【成员之间的血缘边（父→子）】：\n")
		sort.Strings(edgeLines)
		sb.WriteString(strings.Join(edgeLines, "\n"))
		sb.WriteByte('\n')
	}
	if len(b.Anchors) > 0 {
		sb.WriteString("\n【共同父 / 上下文锚（不是成员，只用于理解这些结果从哪个意图探出）】：\n")
		for _, a := range b.Anchors {
			n := nodeByID[a]
			state := ""
			if n != nil {
				state = n.State
			}
			fmt.Fprintf(&sb, "- #%d [%s] %s\n", a, state, nodeSummary(n))
		}
	}
	return sb.String()
}

// compress runs the §4 body LLM call on one block. Uses the same model the agent
// runs on; thinking disabled (a pure summarization step).
//
// 0.15.9：不再硬编码 Thinking:"disabled"——MiniMax-M3.1-Flash 这类「必须
// adaptive thinking」的模型直接 400（invalid params, thinking.type="disabled"
// is not allowed）⇒ 压缩反复失败、上下文块永远压不动（实测靶场任务 exp=8/10
// 连续多块失败）。省下的那点输出 token 远抵不过压缩瘫痪。不带该字段 ⇒ 网关
// 按模型默认行为走（MiniMax=思考开；不支持该字段的模型不受影响）。
func (c *Compactor) compress(ctx context.Context, g *coldGraph, b block, nodeByID map[int64]*db.Node) (string, error) {
	req := llm.CompletionRequest{
		System:    []string{compressionSystemPrompt},
		Messages:  []llm.Message{llm.UserText(buildCompressionInput(g, b, nodeByID))},
		MaxTokens: coldDigestMaxTokens,
	}
	// CARD-02：已证伪端点直接 fail-fast（0 次 LLM 调用），由 foldBlock 落
	// 800 rune 确定性兜底摘要；其余端点只尝试 1 次，失败即自学习记数，成功清零。
	// 失败账按任务/Compactor 实例分片（基础键仅作兼容残留查询），避免跨任务污染；
	// 冷却期 coldEndpointCooldown=10min 后允许恢复探测，成功即清零。
	key := c.coldEndpointKeyFor(ctx)
	now := time.Now()
	if coldEndpointDegraded(key, now) || coldEndpointDegraded(coldEndpointKey(c.model, c.prov), now) {
		return "", fmt.Errorf("cold compress endpoint degraded (fail-fast)")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	msg, _, _, err := c.prov.Complete(ctx, req)
	if err != nil {
		coldEndpointMarkFailure(key)
		return "", err
	}
	body := strings.TrimSpace(msg.Text())
	if body == "" {
		coldEndpointMarkFailure(key)
		return "", fmt.Errorf("empty body from model")
	}
	coldEndpointClearFailure(key)
	return body, nil
}

// compressionSystemPrompt is the §4 body prompt.
const compressionSystemPrompt = `你在压缩一组【彼此关联】的探索节点，产出一段综合结论(body)，供规划者快速掌握"这一片已经探明了什么"。

输入是一个连通子图：
- 节点：每条是一个意图或事实的 summary（一句话），带 id、类型(intent/fact)、state、confidence(若有)。
- 关系：节点之间的血缘边（A 派生自 B / A 产出 B），说明它们如何串联。
- 若节点间没有直接血缘边、但同属一个上游意图（会另给出该上游意图作为"共同父 #p"），则按"这个意图（#p）探到了什么"来综合它们——共同父只是上下文锚、不是要压缩的成员。

据此写一段 body：
1. 综合、不罗列：顺着关系把因果串起来（哪个事实催生哪个意图、哪条意图产出了哪个结论），讲成"这一片探索得出了什么"，不要把每条 summary 抄一遍。
2. 保留区分度：彼此不同的结论分别说清，别揉成一句笼统的话。
3. 保留证据强度：带 confidence 的结论标出 observed / inferred；inferred 的否定/存疑结论要点明它只是推断、可复核，别写成定论。
4. 带上 id：每条结论后标注来源节点 id（如"…（#12,#28）"），让规划者能按 id 还原原节点。
5. 正向陈述、只写输入里有的：不脑补、不引入输入中没有的判断。
6. 长度随内容自适应：结论少就短，多且互不相同就写够——但整体显著短于所有输入 summary 的总和。

只输出 body 正文本身。`
