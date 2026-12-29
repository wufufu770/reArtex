package server

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmpool"
	"github.com/Autumn-27/norma/llm"
)

// LLM 轮询(故障转移)的服务端接线。设计见 docs/LLM轮询设计.md：
//   - 全局激活配置这条路径(agent 未绑定、任务未 pin)才轮询;
//   - 绑定/pin 的路径默认独占该配置,失败即失败(可由 llm_pool_bind_fallback 打开兜底);
//   - 链序 = 激活配置 → 其余按 priority DESC,排除 pool_exclude 的;
//   - 熔断状态进程级共享(s.llmHealth),重建 pool 不清空。

const (
	// llmHealthMirrorQueueSize 是熔断状态镜像的待决队列上限（有界内存）。
	llmHealthMirrorQueueSize = 64
	// llmHealthMirrorOpTimeout 是单条镜像写的可取消超时。
	llmHealthMirrorOpTimeout = 5 * time.Second
)

// llmHealthMirrorJob 是一条熔断状态的持久化/清除操作。
type llmHealthMirrorJob struct {
	kind      string // "save" | "clear"
	health    db.LLMHealth
	profileID int64
	state     llmpool.State
	trip      bool   // save 后是否补一条 breaker_trip 留痕
	seq       uint64 // Registry 持锁分配的代际号：用于丢弃逆序旧镜像（C-P2-4）
}

// llmHealthMirror 用单条串行 worker 承接 DB 镜像写，并以单槽在飞闸门约束
// DB goroutine：待决队列有界，替代原先每个回调 detach 一个无上限 goroutine
// （DB 慢/挂起时会堆积）。ctx 可取消耗 worker；队列满时按代际号保留每个
// profile 的最新状态。lastSeq 只在 run() 这条 worker 上读写，无需加锁。
type llmHealthMirror struct {
	ctx     context.Context
	cancel  context.CancelFunc
	pg      *db.DB
	jobs    chan llmHealthMirrorJob
	lastSeq map[int64]uint64
	// inflight 单槽令牌：DB 方法不接 ctx，apply 超时返回后旧 goroutine 仍在飞；
	// 只有它完成释放令牌后才允许启动下一条 DB goroutine（在飞恒 ≤ 1）。
	inflight chan struct{}
	// drainMu 串行化 enqueue（含快路径入队与满队列 drain+回填），避免两个并发
	// enqueue 交错排空/回填导致淘汰最新代际状态；run() 只从 jobs 收，不碰此锁。
	drainMu sync.Mutex
}

func newLLMHealthMirror(pg *db.DB) *llmHealthMirror {
	ctx, cancel := context.WithCancel(context.Background())
	m := &llmHealthMirror{
		ctx:      ctx,
		cancel:   cancel,
		pg:       pg,
		jobs:     make(chan llmHealthMirrorJob, llmHealthMirrorQueueSize),
		inflight: make(chan struct{}, 1),
	}
	go m.run()
	return m
}

// Close 通过 ctx 取消 worker。进程级注册器随 Server 生命周期存活，未显式
// Close 时也只保留这一条常驻 goroutine。
func (m *llmHealthMirror) Close() { m.cancel() }

func (m *llmHealthMirror) enqueue(job llmHealthMirrorJob) {
	// C6-P2-2：整个入队过程持 drainMu，使满队列 drain+回填成为原子临界区，
	// 并发 enqueue 不再交错覆盖彼此的代际最优解；所有 channel 操作均非阻塞，
	// worker 亦不获取 drainMu，故不会与 run()/apply() 死锁。
	m.drainMu.Lock()
	defer m.drainMu.Unlock()
	select {
	case <-m.ctx.Done():
		return
	default:
	}
	select {
	case m.jobs <- job:
		return
	default:
	}
	// 队列满：从待决项中按 profile 保留代际号最大的操作（同代际保留较新入队项），
	// 再按代际号升序回队，避免淘汰掉较新的 clear 而留下旧 save（C-P2-4）。
	pending := make([]llmHealthMirrorJob, 0, cap(m.jobs))
drain:
	for {
		select {
		case j := <-m.jobs:
			pending = append(pending, j)
		default:
			break drain
		}
	}
	pending = append(pending, job)
	best := make(map[int64]int, len(pending))
	kept := make([]int, 0, len(pending))
	for i, j := range pending {
		if idx, ok := best[j.profileID]; !ok {
			best[j.profileID] = i
			kept = append(kept, i)
		} else if j.seq >= pending[idx].seq {
			best[j.profileID] = i
		}
	}
	// kept 按入队顺序生成；按 seq 稳定排序后，同 seq 仍保持先入队在前。
	sort.SliceStable(kept, func(a, b int) bool { return pending[kept[a]].seq < pending[kept[b]].seq })
	if len(kept) > cap(m.jobs) {
		kept = kept[len(kept)-cap(m.jobs):] // 淘汰最旧代际，同代际淘汰最早入队
	}
	for _, idx := range kept {
		select {
		case m.jobs <- pending[idx]:
		default:
			log.Printf("[llmpool] 熔断状态镜像队列满，丢弃操作: %s", pending[idx].kind)
		}
	}
}

func (m *llmHealthMirror) run() {
	// 无 DB 句柄时 apply 恒为 no-op：此时不消费 jobs，保留入队侧的满队列
	// 淘汰语义（有界队列契约），避免 worker 与入队循环竞速消费导致队列永久不满。
	if m.pg == nil {
		<-m.ctx.Done()
		return
	}
	for {
		select {
		case <-m.ctx.Done():
			return
		case job := <-m.jobs:
			m.apply(job)
		}
	}
}

// apply 在带超时的 ctx 下同步执行单条 DB 操作。DB 方法不接收 ctx，用
// goroutine + select 限定时长；inflight 单槽闸门保证在飞 DB goroutine 至多 1 个，
// 上一条超时未结束时直接丢弃本条，不叠加新的 DB goroutine。
func (m *llmHealthMirror) apply(job llmHealthMirrorJob) {
	if m.pg == nil {
		return
	}
	// C-P2-4：镜像回调在解锁 r.mu 后才入队，可能逆序到达（旧 save 排在新
	// clear 之后）。按持锁分配的代际号丢弃已被更新的操作，保证最终态不逆序。
	if job.seq > 0 {
		if m.lastSeq == nil {
			m.lastSeq = make(map[int64]uint64)
		}
		if job.seq <= m.lastSeq[job.profileID] {
			return // 已被更新代际覆盖，跳过
		}
		m.lastSeq[job.profileID] = job.seq
	}
	label := "落库"
	if job.kind == "clear" {
		label = "清除"
	}
	select {
	case m.inflight <- struct{}{}:
	default:
		log.Printf("[llmpool] 熔断状态%s丢弃：上一条 DB 操作超时仍未结束（在飞上限 1）", label)
		return
	}
	opCtx, cancel := context.WithTimeout(m.ctx, llmHealthMirrorOpTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		defer serverRecover("llmpool")()
		defer func() { <-m.inflight }() // 仅在 DB 操作真正结束后释放令牌
		switch job.kind {
		case "save":
			saveErr := m.pg.SaveLLMHealth(job.health)
			// G-10 熔断观测：OpenUntil 非零 = 这次失败触发了熔断（Trip 里
			// OpenUntil 只在开闸时设置）——记一条 trip 留痕（通道名/失败类别/
			// 冷却截止）。普通失败计数（未开闸）不逐条留痕：每次失败 persist 都
			// 会进来，只有开闸才算事件。
			if job.trip {
				recordBreakerTrip(m.pg, job.profileID, job.state)
			}
			done <- saveErr
		case "clear":
			clearErr := m.pg.ClearLLMHealth(job.profileID)
			// G-10 熔断观测：forget 只在 Pass 清掉一个【非干净】状态时触发
			//（失败/熔断后重新成功）——记一条恢复留痕。配对 trip 行的 trips
			// 数说明这次恢复前是否真开过闸（仅失败未开闸的恢复也可见，便于
			// 对账「抖动」通道）。
			recordBreakerRecover(m.pg, job.profileID)
			done <- clearErr
		default:
			done <- nil
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			log.Printf("[llmpool] 熔断状态%s失败: %v", label, err)
		}
	case <-opCtx.Done():
		log.Printf("[llmpool] 熔断状态%s超时/取消: %v（旧 DB 操作仍在飞，期间新操作将丢弃）", label, opCtx.Err())
	}
}

// newLLMHealthRegistry builds the process-wide circuit-breaker registry, mirroring
// state into PG so a cooling-off window survives a restart. Writes are async and
// best-effort — the in-memory copy is authoritative.
func newLLMHealthRegistry(pg *db.DB) *llmpool.Registry {
	reg, _ := newLLMHealthRegistryWithMirror(pg)
	return reg
}

// newLLMHealthRegistryWithMirror 同时返回镜像 worker，便于测试显式 Close。
func newLLMHealthRegistryWithMirror(pg *db.DB) (*llmpool.Registry, *llmHealthMirror) {
	if pg == nil {
		return llmpool.NewRegistry(nil, nil), nil
	}
	mirror := newLLMHealthMirror(pg)
	// fail-closed：启动恢复读库失败时，禁止 clear 抹掉库里可能仍有效的冷却窗，
	// 避免重启后放大对外部 LLM 配额的消耗。
	var restoreFailed atomic.Bool
	persist := func(id int64, st llmpool.State, seq uint64) {
		h := db.LLMHealth{ProfileID: id, Fails: st.Fails, Trips: st.Trips, LastError: st.LastError}
		if !st.OpenUntil.IsZero() {
			t := st.OpenUntil
			h.OpenUntil = &t
		}
		mirror.enqueue(llmHealthMirrorJob{
			kind: "save", health: h, profileID: id, state: st, seq: seq,
			trip: !st.OpenUntil.IsZero(),
		})
	}
	forget := func(id int64, seq uint64) {
		if restoreFailed.Load() {
			log.Printf("[llmpool] 熔断恢复读库失败期间拒绝清除配置 #%d 的持久化冷却窗（fail-closed）", id)
			return
		}
		mirror.enqueue(llmHealthMirrorJob{kind: "clear", profileID: id, seq: seq})
	}
	reg := llmpool.NewVersionedRegistry(persist, forget)
	// Restore only windows that haven't expired (LoadLLMHealth filters), so a
	// profile that finished cooling while we were down comes back healthy.
	rows, err := pg.LoadLLMHealth()
	if err != nil {
		restoreFailed.Store(true)
		log.Printf("[llmpool] 启动恢复熔断状态读库失败，保守保留持久化冷却窗/不清除既有状态（fail-closed，避免放大外部配额消耗）: %v", err)
	} else {
		for _, h := range rows {
			st := llmpool.State{Fails: h.Fails, Trips: h.Trips, LastError: h.LastError, LastAt: h.LastAt}
			if h.OpenUntil != nil {
				st.OpenUntil = *h.OpenUntil
			}
			reg.Restore(h.ProfileID, st)
			log.Printf("[llmpool] 恢复熔断状态: 配置 #%d 冷却至 %s", h.ProfileID, st.OpenUntil.Format(time.RFC3339))
		}
	}
	return reg, mirror
}

// poolMember builds one chain member from a profile, reusing the per-profile
// provider cache so every agent pointing at the same profile shares one provider
// (hence one rate limiter). Returns nil when the profile can't be built.
func (s *Server) poolMember(p *db.LLMProfile, rank int) *llmpool.Member {
	prov, cfg, ok := s.providerForProfileBare(p.ID)
	if !ok {
		return nil
	}
	return &llmpool.Member{
		ID: p.ID, Name: p.Name, Model: p.Model, Format: p.Format,
		Priority: p.Priority, Active: p.IsDefault, Rank: rank,
		WindowTokens: cfg.CompactionWindow(), Host: llmpool.HostOf(p.BaseURL), Prov: prov,
	}
}

// poolChain reads the failover chain from the DB. headID/headProv/headCfg describe
// the member that must lead the chain — the globally active profile on the normal
// path, or an explicitly bound one when bound-profile fallback is on. The head is
// passed in (rather than resolved through the cache) so applyLLM's already-built
// provider is reused instead of duplicated.
//
// Returns nil when failover is off or the chain has fewer than two usable members
// — callers then use the bare provider, which is byte-for-byte the old behavior.
func (s *Server) poolChain(headID int64, headProv llm.Provider, headCfg agent.Config) *llmpool.Pool {
	if s.m == nil || s.m.pg == nil || !s.m.LLMPoolEnabled() {
		return nil
	}
	profs, err := s.m.pg.PoolProfiles()
	if err != nil {
		log.Printf("[llmpool] 读取轮询链失败: %v", err)
		return nil
	}
	var head *db.LLMProfile
	for _, p := range profs {
		if p.ID == headID {
			head = p
			break
		}
	}
	if head == nil { // head excluded from the chain (bound + pool_exclude) — still leads
		if p, err := s.m.pg.ProfileByID(headID); err == nil && p != nil {
			head = p
		} else {
			return nil
		}
	}
	members := []*llmpool.Member{{
		ID: head.ID, Name: head.Name, Model: head.Model, Format: head.Format,
		Priority: head.Priority, Active: head.IsDefault, Rank: llmpool.RankActive,
		WindowTokens: headCfg.CompactionWindow(), Host: llmpool.HostOf(head.BaseURL), Prov: headProv,
	}}
	for _, p := range profs {
		if p.ID == headID {
			continue
		}
		// The globally active profile outranks the others when it isn't the head
		// (bound-fallback chains), so it stays the first fallback tried.
		rank := p.Priority
		if p.IsDefault {
			rank = llmpool.RankActive - 1
		}
		if m := s.poolMember(p, rank); m != nil {
			members = append(members, m)
		}
	}
	if len(members) < 2 {
		return nil // nothing to fail over to
	}
	pool := llmpool.New(members, s.llmHealth, s.credBreaker)
	// G-B：硬熔断（401/403 key 失效）→ 群播报+治理留痕（请轮换 key）。
	pool.OnFailover = func(fromName, toName, reason string) {
		log.Printf("[llmpool] G-E 留痕：%s → %s（%s）", fromName, toName, reason)
		if s.m == nil || s.m.pg == nil {
			return
		}
		_ = s.m.pg.InsertLLMRecord(&db.LLMRecord{Worker: "governance", Model: fromName, Status: "ok",
			RawResponse: fmt.Sprintf(`{"event":"failover","from":%q,"to":%q,"reason":%q}`, fromName, toName, reason)})
	}
	pool.OnHardTrip = func(memberName, errMsg, kind string) {
		// P2-4：上游错误原文可能携带 base_url userinfo / ?api_key=，群播与治理账本前统一脱敏。
		errMsg = llmRedact(redactExternalURLsInText(errMsg), "")
		// 按失败类别给准确处置指引（0.15.9 审计修复：此前一律「鉴权失效请轮换
		// Key」，429 配额耗尽也这么喊，误导运维方向）。
		var msg string
		switch kind {
		case llmpool.HardKindQuota:
			msg = fmt.Sprintf("【LLM 配置故障】%s 配额耗尽（%s）——已切换备用配置；请充值/等待配额重置，或调整该配置", memberName, errMsg)
		case llmpool.HardKindMissing:
			msg = fmt.Sprintf("【LLM 配置故障】%s 模型或端点不存在（%s）——已切换备用配置；请核对该配置的模型名/base_url", memberName, errMsg)
		default:
			msg = fmt.Sprintf("【LLM 配置故障】%s 鉴权失效（%s）——已切换备用配置；请轮换该配置的 API Key", memberName, errMsg)
		}
		log.Printf("[llmpool] %s", msg)
		if s.m == nil || s.m.pg == nil {
			return
		}
		_ = s.m.pg.InsertLLMRecord(&db.LLMRecord{Worker: "governance", Model: memberName, Status: "error", Error: msg})
		sids, err := s.m.pg.BoundSessionIDsForBroadcast()
		if err != nil {
			// 群播报是旁路：DB 抖动只记日志并跳过本轮广播，不拖垮 OnHardTrip 所在的 agent/harness goroutine。
			log.Printf("[llmpool] G-B 群播报跳过：查询绑定会话 id 失败（%v）", err)
			return
		}
		for _, sid := range sids {
			s.say(sid, 0, "system", "system", msg)
		}
	}
	return pool
}

// poolForActive wraps the globally-active provider in the failover chain. Returns
// prov unchanged when failover is off or there's nothing to fall back to.
func (s *Server) poolForActive(activeID int64, prov llm.Provider, cfg agent.Config) llm.Provider {
	pool := s.poolChain(activeID, prov, cfg)
	if pool == nil {
		return prov
	}
	names := make([]string, 0, len(pool.Members()))
	for _, m := range pool.Members() {
		names = append(names, m.Name+"/"+m.Model)
	}
	log.Printf("[llmpool] LLM 轮询已启用，链路(%d): %v", len(names), names)
	return pool
}

// poolForBinding wraps a BOUND profile's provider so it falls back to the chain.
// Only active when both the failover master switch and the bound-fallback switch
// are on; otherwise a bound profile stays exclusive (fails hard), which is the
// default and the documented precedence.
func (s *Server) poolForBinding(id int64, prov llm.Provider, cfg agent.Config) llm.Provider {
	if s.m == nil || !s.m.LLMPoolEnabled() || !s.m.LLMPoolBindFallback() {
		return prov
	}
	if pool := s.poolChain(id, prov, cfg); pool != nil {
		return pool
	}
	return prov
}

// LLMPoolMemberStatus is one chain entry as shown in the UI.
type LLMPoolMemberStatus struct {
	ProfileID string `json:"profile_id"`
	Name      string `json:"name"`
	Model     string `json:"model"`
	Format    string `json:"format"`
	Priority  int    `json:"priority"`
	Active    bool   `json:"active"`   // is the globally-activated profile
	Excluded  bool   `json:"excluded"` // pool_exclude — not a failover target
	// Health: state is "ok" | "degraded" (failing but not tripped) | "tripped".
	State        string `json:"state"`
	Fails        int    `json:"fails"`
	Trips        int    `json:"trips"`
	CooldownSecs int    `json:"cooldown_secs"` // remaining cooling-off seconds; 0 = none
	LastError    string `json:"last_error,omitempty"`
	LastAt       string `json:"last_at,omitempty"`
}

// llmPoolStatus reports the whole picture for the LLM page: whether failover is
// on, the resolved chain order, and each profile's breaker state. Excluded
// profiles are listed too (flagged), so the user can see why one isn't in line.
func (s *Server) llmPoolStatus() map[string]any {
	out := map[string]any{
		"enabled":       false,
		"bind_fallback": false,
		"chain":         []LLMPoolMemberStatus{},
	}
	if s.m == nil || s.m.pg == nil {
		return out
	}
	out["enabled"] = s.m.LLMPoolEnabled()
	out["bind_fallback"] = s.m.LLMPoolBindFallback()

	all, err := s.m.pg.ListProfiles()
	if err != nil {
		return out
	}
	health := s.llmHealth.Snapshot()
	now := time.Now()
	// Chain order: active first, then priority DESC / id ASC — the same ordering
	// PoolProfiles applies, recomputed here so excluded ones can be shown in place.
	chain := make([]LLMPoolMemberStatus, 0, len(all))
	for _, p := range all {
		st := health[p.ID]
		m := LLMPoolMemberStatus{
			ProfileID: i64s(p.ID), Name: p.Name, Model: p.Model, Format: p.Format,
			Priority: p.Priority, Active: p.IsDefault, Excluded: p.PoolExclude,
			State: "ok", Fails: st.Fails, Trips: st.Trips,
			LastError: st.LastError,
		}
		if st.Open() {
			m.State = "tripped"
			m.CooldownSecs = int(st.OpenUntil.Sub(now).Seconds()) + 1
		} else if st.Fails > 0 {
			m.State = "degraded"
		}
		if !st.LastAt.IsZero() {
			m.LastAt = st.LastAt.Format(time.RFC3339)
		}
		chain = append(chain, m)
	}
	sortPoolStatus(chain)
	out["chain"] = chain
	// A-13（0.15.83）：凭据维度的断路状态——前端 LLM 页据此对断路中的 profile
	// 显示「已熔断至 HH:MM」横幅。只列窗口内的键；自然过期的键下次快照自动消失。
	cb := []map[string]any{}
	if s.credBreaker != nil {
		for k, st := range s.credBreaker.Snapshot() {
			if !st.Open() {
				continue
			}
			cb = append(cb, map[string]any{
				"profile_id":  i64s(k.ProfileID),
				"host":        k.Host,
				"consecutive": st.Consecutive,
				"last_reason": st.LastReason,
				"open_until":  st.OpenUntil.Format(time.RFC3339),
			})
		}
	}
	out["cred_breakers"] = cb
	return out
}

// sortPoolStatus orders the status rows exactly like the live chain: active first,
// then priority DESC, then id ASC (the incoming slice is already id-ordered, so a
// stable insertion sort on the first two keys is enough).
func sortPoolStatus(in []LLMPoolMemberStatus) {
	for i := 1; i < len(in); i++ {
		for j := i; j > 0 && poolLess(in[j], in[j-1]); j-- {
			in[j], in[j-1] = in[j-1], in[j]
		}
	}
}

func poolLess(a, b LLMPoolMemberStatus) bool {
	if a.Active != b.Active {
		return a.Active
	}
	return a.Priority > b.Priority
}
