package server

// MEM-MAP-BOUND-1：长运行进程内按 taskID/会话/profile 键控的 map 必须有 TTL 与
// 容量上界；本文件覆盖清扫、终态清理及既有缓存/节流语义不回归。

import (
	"context"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
)

func resetSupervisionStateForTest() {
	supervisionMu.Lock()
	for k := range supervisionLast {
		delete(supervisionLast, k)
	}
	for k := range supervisionLastSnapshot {
		delete(supervisionLastSnapshot, k)
	}
	for k := range supervisionLastRun {
		delete(supervisionLastRun, k)
	}
	for k := range drainedReviewLast {
		delete(drainedReviewLast, k)
	}
	for k := range eventSupervisionLast {
		delete(eventSupervisionLast, k)
	}
	supervisionMu.Unlock()
}

func resetRolePolicyStateForTest() {
	laneRedeployMu.Lock()
	for k := range laneRedeployCounts {
		delete(laneRedeployCounts, k)
	}
	laneRedeployMu.Unlock()
	roleLaneMu.Lock()
	for k := range roleLaneStage {
		delete(roleLaneStage, k)
	}
	roleLaneMu.Unlock()
}

func newSideStateForTest() *sideQuestionState {
	return &sideQuestionState{
		pending: map[string]sidequestion.Snapshot{}, latest: map[string]sidequestion.Snapshot{},
		fails: map[string]int{}, seen: map[string][2]int64{}, runs: map[string]sideRun{},
		keyAt: map[string]time.Time{}, keyTask: map[string]int64{},
	}
}

func TestMemMapSupervisionTTLAndCap(t *testing.T) {
	resetSupervisionStateForTest()
	t.Cleanup(resetSupervisionStateForTest)
	now := time.Now()
	stale := now.Add(-memMapStateTTL - time.Hour)

	// 五个 map 的超 24h 陈旧项应一并被清扫（含快照 hash）。
	supervisionMu.Lock()
	supervisionLast["stale"] = stale
	supervisionLastSnapshot["stale"] = "dead-beef"
	supervisionLastRun["stale"] = stale
	drainedReviewLast["stale"] = stale
	eventSupervisionLast["stale"] = stale
	supervisionMu.Unlock()
	supervisionSweep(now)
	supervisionMu.Lock()
	left := len(supervisionLast) + len(supervisionLastSnapshot) + len(supervisionLastRun) +
		len(drainedReviewLast) + len(eventSupervisionLast)
	supervisionMu.Unlock()
	if left != 0 {
		t.Fatalf("TTL 清扫后仍有 %d 个残留项", left)
	}

	// 新鲜项按容量上限裁剪最旧项；快照 map 与时间戳同步裁剪。
	total := memMapMaxTrackedKey + 64
	supervisionMu.Lock()
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("sup-cap-%06d", i)
		at := now.Add(-time.Duration(total-i) * time.Millisecond)
		supervisionLast[id] = at
		supervisionLastRun[id] = at
		supervisionLastSnapshot[id] = fmt.Sprintf("hash-%d", i)
		drainedReviewLast[id] = at
		eventSupervisionLast[id] = at
	}
	supervisionMu.Unlock()
	supervisionSweep(now)
	supervisionMu.Lock()
	sizes := [5]int{
		len(supervisionLast), len(supervisionLastRun), len(supervisionLastSnapshot),
		len(drainedReviewLast), len(eventSupervisionLast),
	}
	_, keptNewest := supervisionLast[fmt.Sprintf("sup-cap-%06d", total-1)]
	orphan := 0
	for k := range supervisionLastSnapshot {
		if _, ok := supervisionLastRun[k]; !ok {
			orphan++
		}
	}
	supervisionMu.Unlock()
	for i, n := range sizes {
		if n > memMapMaxTrackedKey {
			t.Fatalf("第 %d 个监督 map 超上限: %d > %d", i, n, memMapMaxTrackedKey)
		}
	}
	if !keptNewest || orphan != 0 {
		t.Fatalf("容量裁剪应保留最新项且不孤立快照: keptNewest=%v orphan=%d", keptNewest, orphan)
	}
	resetSupervisionStateForTest()

	// 既有语义不回归：相同健康快照跳过、变化/降级/超静默不跳过。
	if supervisionShouldSkip("sem", "A", false, now) {
		t.Fatal("首轮不得跳过")
	}
	if !supervisionShouldSkip("sem", "A", false, now.Add(3*time.Minute)) {
		t.Fatal("相同健康快照应跳过")
	}
	if supervisionShouldSkip("sem", "A", true, now.Add(6*time.Minute)) {
		t.Fatal("降级快照不得跳过")
	}
	// 陈旧快照不得触发跳过。
	supervisionMu.Lock()
	staleID := "sem-stale"
	supervisionLastSnapshot[staleID] = "hash"
	supervisionLastRun[staleID] = now.Add(-memMapStateTTL - time.Hour)
	supervisionMu.Unlock()
	if supervisionShouldSkip(staleID, "A", false, now) {
		t.Fatal("超 TTL 的快照不得参与跳过判定")
	}
	// drainedReviewDue 的写入也触发 TTL 清扫。
	supervisionMu.Lock()
	drainedReviewLast["drained-stale"] = stale
	eventSupervisionLast["event-stale"] = stale
	supervisionMu.Unlock()
	if !drainedReviewDue("drained-fresh", now) {
		t.Fatal("新鲜任务应执行软截止审查")
	}
	supervisionMu.Lock()
	_, drainedStaleLeft := drainedReviewLast["drained-stale"]
	_, eventStaleLeft := eventSupervisionLast["event-stale"]
	supervisionMu.Unlock()
	if drainedStaleLeft || eventStaleLeft {
		t.Fatalf("监督状态未按 TTL 清扫: drained=%v event=%v", drainedStaleLeft, eventStaleLeft)
	}
}

func TestMemMapRolePolicyTTLAndCap(t *testing.T) {
	resetRolePolicyStateForTest()
	t.Cleanup(resetRolePolicyStateForTest)
	now := time.Now()
	stale := now.Add(-memMapStateTTL - time.Hour)

	laneRedeployMu.Lock()
	laneRedeployCounts[roleLaneStageKey{"rp-stale", "worker"}] = laneRedeployEntry{
		counts: map[laneRedeployClass]int{redeployQuota: 2}, at: stale,
	}
	laneRedeployMu.Unlock()
	roleLaneMu.Lock()
	roleLaneStage[roleLaneStageKey{"rp-stale", "worker"}] = roleLaneStageEntry{stage: 2, at: stale}
	roleLaneMu.Unlock()

	// 新鲜任务读写时触发清扫；既有计数/游标语义不变。
	if got := bumpLaneRedeploys("rp-fresh", "worker", redeployQuota); got != 1 {
		t.Fatalf("首次重派计数应为 1: %d", got)
	}
	if got := bumpLaneRedeploys("rp-fresh", "worker", redeployQuota); got != 2 {
		t.Fatalf("累计重派计数应为 2: %d", got)
	}
	setRoleLaneStage("rp-fresh", "worker", 1)
	if got := roleLaneStageOf("rp-fresh", "worker"); got != 1 {
		t.Fatalf("lane stage 应保留: %d", got)
	}
	if got := laneRedeploysOf("rp-stale", "worker", redeployQuota); got != 0 {
		t.Fatalf("超 TTL 重派计数应被清扫: %d", got)
	}
	if got := roleLaneStageOf("rp-stale", "worker"); got != 0 {
		t.Fatalf("超 TTL lane 游标应被清扫: %d", got)
	}

	// 容量上界。
	for i := 0; i < memMapMaxTrackedKey+32; i++ {
		id := fmt.Sprintf("rp-cap-%06d", i)
		setRoleLaneStage(id, "worker", 1)
		bumpLaneRedeploys(id, "worker", redeployQuota)
	}
	laneRedeployMu.Lock()
	nRedeploy := len(laneRedeployCounts)
	laneRedeployMu.Unlock()
	roleLaneMu.Lock()
	nStage := len(roleLaneStage)
	roleLaneMu.Unlock()
	if nRedeploy > memMapMaxTrackedKey || nStage > memMapMaxTrackedKey {
		t.Fatalf("role_policy 状态超上限: redeploy=%d stage=%d", nRedeploy, nStage)
	}

	// 终态清理。
	setRoleLaneStage("rp-forget", "worker", 2)
	bumpLaneRedeploys("rp-forget", "worker", redeployAuth)
	forgetRolePolicyTask("rp-forget")
	if got := roleLaneStageOf("rp-forget", "worker"); got != 0 {
		t.Fatalf("终态清理后 stage 应为 0: %d", got)
	}
	if got := laneRedeploysOf("rp-forget", "worker", redeployAuth); got != 0 {
		t.Fatalf("终态清理后重派计数应为 0: %d", got)
	}
}

func TestMemMapEdgeAndLegacyTTLAndForget(t *testing.T) {
	now := time.Now()
	stale := now.Add(-memMapStateTTL - time.Hour)

	// degenerateTrackers TTL 与终态清理。
	edgeBreakerMu.Lock()
	for k := range degenerateTrackers {
		delete(degenerateTrackers, k)
	}
	degenerateTrackers[-1] = degenerateTrackerEntry{at: stale}
	degenerateTrackers[-2] = degenerateTrackerEntry{at: now}
	sweepDegenerateTrackersLocked(now)
	_, staleOK := degenerateTrackers[-1]
	_, freshOK := degenerateTrackers[-2]
	edgeBreakerMu.Unlock()
	if staleOK || !freshOK {
		t.Fatalf("degenerateTrackers TTL 清扫异常: stale=%v fresh=%v", staleOK, freshOK)
	}
	forgetEdgeTask(-2)
	edgeBreakerMu.Lock()
	_, left := degenerateTrackers[-2]
	edgeBreakerMu.Unlock()
	if left {
		t.Fatal("forgetEdgeTask 未清除条目")
	}

	// legacyDistilled TTL、容量与终态清理。
	legacyDistilled.Range(func(k, _ any) bool { legacyDistilled.Delete(k); return true })
	t.Cleanup(func() { legacyDistilled.Range(func(k, _ any) bool { legacyDistilled.Delete(k); return true }) })
	legacyDistilled.Store("lg-stale", legacyDistillStamp{at: stale})
	legacyDistilled.Store("lg-fresh", legacyDistillStamp{at: now})
	sweepLegacyDistilled(now)
	if _, ok := legacyDistilled.Load("lg-stale"); ok {
		t.Fatal("legacyDistilled 超 TTL 项未清扫")
	}
	if _, ok := legacyDistilled.Load("lg-fresh"); !ok {
		t.Fatal("legacyDistilled 新鲜项被误删")
	}
	forgetLegacyTask("lg-fresh")
	if _, ok := legacyDistilled.Load("lg-fresh"); ok {
		t.Fatal("forgetLegacyTask 未清除条目")
	}
	for i := 0; i < memMapMaxTrackedKey+16; i++ {
		legacyDistilled.Store(fmt.Sprintf("lg-cap-%06d", i), legacyDistillStamp{at: now.Add(time.Duration(i) * time.Millisecond)})
	}
	sweepLegacyDistilled(now)
	count := 0
	legacyDistilled.Range(func(_, _ any) bool { count++; return true })
	if count > memMapMaxTrackedKey {
		t.Fatalf("legacyDistilled 超容量上限: %d", count)
	}
}

func TestMemMapSideQuestionsTTLAndForget(t *testing.T) {
	now := time.Now()
	stale := now.Add(-sideStateSweepTTL - time.Hour)
	st := newSideStateForTest()
	st.latest["task-10-exp-1-main"] = sidequestion.Snapshot{RunID: 1, Version: 1}
	st.fails["task-10-exp-1-main"] = 2
	st.seen["task-10-exp-1-main"] = [2]int64{1, 1}
	st.keyAt["task-10-exp-1-main"] = stale
	st.keyTask["task-10-exp-1-main"] = 10
	st.latest["conv-20"] = sidequestion.Snapshot{RunID: 2, Version: 1}
	st.seen["conv-20"] = [2]int64{2, 1}
	st.keyAt["conv-20"] = now
	st.keyTask["conv-20"] = 0

	st.sweepKeysLocked(now)
	if _, ok := st.latest["task-10-exp-1-main"]; ok {
		t.Fatal("超 TTL 的 latest 未清扫")
	}
	if _, ok := st.fails["task-10-exp-1-main"]; ok {
		t.Fatal("超 TTL 的 fails 未清扫")
	}
	if _, ok := st.seen["task-10-exp-1-main"]; ok {
		t.Fatal("超 TTL 的 seen 未清扫")
	}
	if _, ok := st.keyTask["task-10-exp-1-main"]; ok {
		t.Fatal("超 TTL 的 keyTask 未清扫（会随历史 parent key 无界增长）")
	}
	if _, ok := st.latest["conv-20"]; !ok {
		t.Fatal("新鲜 latest 被误删")
	}

	// 终态按 taskID 清理。
	st.latest["task-30-exp-3-main"] = sidequestion.Snapshot{RunID: 3, Version: 1}
	st.seen["task-30-exp-3-main"] = [2]int64{3, 1}
	st.keyAt["task-30-exp-3-main"] = now
	st.keyTask["task-30-exp-3-main"] = 30
	s := &Server{side: st}
	s.forgetSideTask("30")
	if _, ok := st.latest["task-30-exp-3-main"]; ok {
		t.Fatal("终态清理未删除侧问 latest")
	}
	if _, ok := st.seen["task-30-exp-3-main"]; ok {
		t.Fatal("终态清理未删除侧问 seen")
	}
	if _, ok := st.keyTask["task-30-exp-3-main"]; ok {
		t.Fatal("终态清理未删除侧问 keyTask")
	}
	if _, ok := st.latest["conv-20"]; !ok {
		t.Fatal("终态清理误伤其它 parent key")
	}
}

type memMapFakeProvider struct{}

func (memMapFakeProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(func(llm.StreamEvent, error) bool) {}
}
func (memMapFakeProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, nil
}

func TestMemMapEndpointFailoverPerProfileBound(t *testing.T) {
	endpointFailoverMu.Lock()
	saved := endpointFailovers
	savedSwept := endpointSweptAt
	endpointFailovers = map[int64]*endpointFailover{}
	endpointSweptAt = time.Time{}
	endpointFailoverMu.Unlock()
	t.Cleanup(func() {
		endpointFailoverMu.Lock()
		for _, f := range endpointFailovers {
			f.stopProbingNow()
		}
		endpointFailovers = saved
		endpointSweptAt = savedSwept
		endpointFailoverMu.Unlock()
	})

	urls := []string{"http://a.local", "http://b.local"}
	provs := []llm.Provider{memMapFakeProvider{}, memMapFakeProvider{}}
	f1 := newEndpointFailover(777, "p", urls, provs, nil)
	f2 := newEndpointFailover(777, "p", urls, provs, nil)
	registerEndpointFailover(f1)
	registerEndpointFailover(f2)
	// 活跃旧实例仍可能被 provByProfile 缓存使用：保留其探测，停掉未被采纳的新实例。
	select {
	case <-f1.stopProbing:
		t.Fatal("活跃旧实例的探测 goroutine 不得被新注册停掉")
	default:
	}
	select {
	case <-f2.stopProbing:
	default:
		t.Fatal("未被采纳的新实例探测应被停止")
	}
	endpointFailoverMu.Lock()
	got := endpointFailovers[777]
	endpointFailoverMu.Unlock()
	if got != f1 {
		t.Fatal("活跃旧实例应继续保留在注册表中")
	}

	// 陈旧实例按 TTL 清扫（标旧注册的 f1）。
	f1.mu.Lock()
	f1.lastUsed = time.Now().Add(-endpointFailoverTTL - time.Hour)
	f1.mu.Unlock()
	endpointFailoverMu.Lock()
	endpointSweptAt = time.Time{}
	endpointFailoverMu.Unlock()
	f3 := newEndpointFailover(778, "p3", urls, provs, nil)
	registerEndpointFailover(f3)
	endpointFailoverMu.Lock()
	_, staleGone := endpointFailovers[777]
	n := len(endpointFailovers)
	endpointFailoverMu.Unlock()
	if staleGone || n != 1 {
		t.Fatalf("endpointFailover TTL 清扫失败: staleGone=%v n=%d", staleGone, n)
	}
	_ = f3
}

func TestMemMapAssemblyCachesTTLAndCap(t *testing.T) {
	// lastGoodToolRows TTL。
	lastGoodToolRows.Store(lastGoodToolSnapshotValue{
		rows: []*db.Tool{{Key: "old"}}, at: time.Now().Add(-lastGoodToolRowsTTL - time.Hour),
	})
	if lastGoodToolSnapshot() != nil {
		t.Fatal("过期工具表快照不得再沿用")
	}
	lastGoodToolRows.Store(lastGoodToolSnapshotValue{rows: []*db.Tool{{Key: "fresh"}}, at: time.Now()})
	if rows := lastGoodToolSnapshot(); len(rows) != 1 || rows[0].Key != "fresh" {
		t.Fatal("新鲜工具表快照命中异常")
	}
	t.Cleanup(func() { lastGoodToolRows.Store(lastGoodToolSnapshotValue{}) })

	// singleLoopCache TTL/容量。
	singleLoopCache.Range(func(k, _ any) bool { singleLoopCache.Delete(k); return true })
	singleLoopSweptAt.Store(0)
	singleLoopCacheSize.Store(0)
	t.Cleanup(func() {
		singleLoopCache.Range(func(k, _ any) bool { singleLoopCache.Delete(k); return true })
		singleLoopSweptAt.Store(0)
		singleLoopCacheSize.Store(0)
	})
	now := time.Now()
	singleLoopCache.Store(int64(-1), cachedSingleLoop{val: true, at: now.Add(-singleLoopCacheTTL - time.Second)})
	singleLoopCache.Store(int64(-2), cachedSingleLoop{val: true, at: now})
	sweepSingleLoopCache(now)
	if _, ok := singleLoopCache.Load(int64(-1)); ok {
		t.Fatal("singleLoopCache 过期项未清扫")
	}
	if _, ok := singleLoopCache.Load(int64(-2)); !ok {
		t.Fatal("singleLoopCache 新鲜项被误删")
	}
	for i := 0; i < singleLoopMaxKeys+32; i++ {
		singleLoopCache.Store(int64(100000+i), cachedSingleLoop{val: false, at: now.Add(time.Duration(i) * time.Millisecond)})
	}
	singleLoopSweptAt.Store(0)
	sweepSingleLoopCache(now)
	n := 0
	singleLoopCache.Range(func(_, _ any) bool { n++; return true })
	if n > singleLoopMaxKeys {
		t.Fatalf("singleLoopCache 超上限: %d", n)
	}
}

func TestMemMapForgetTaskStates(t *testing.T) {
	resetSupervisionStateForTest()
	resetRolePolicyStateForTest()
	t.Cleanup(func() {
		resetSupervisionStateForTest()
		resetRolePolicyStateForTest()
		edgeBreakerMu.Lock()
		delete(degenerateTrackers, 4242)
		edgeBreakerMu.Unlock()
	})
	const id = "4242"
	now := time.Now()
	supervisionMu.Lock()
	supervisionLast[id] = now
	supervisionLastSnapshot[id] = "h"
	supervisionLastRun[id] = now
	drainedReviewLast[id] = now
	eventSupervisionLast[id] = now
	supervisionMu.Unlock()
	setRoleLaneStage(id, "worker", 2)
	bumpLaneRedeploys(id, "worker", redeployQuota)
	edgeBreakerMu.Lock()
	degenerateTrackers[4242] = degenerateTrackerEntry{at: now}
	edgeBreakerMu.Unlock()
	legacyDistilled.Store(id, legacyDistillStamp{at: now})

	st := newSideStateForTest()
	st.latest["task-4242-exp-9-main"] = sidequestion.Snapshot{RunID: 1, Version: 1}
	st.keyAt["task-4242-exp-9-main"] = now
	st.keyTask["task-4242-exp-9-main"] = 4242
	s := &Server{side: st}
	s.forgetTaskMemMaps(id)

	supervisionMu.Lock()
	sLeft := len(supervisionLast) + len(supervisionLastSnapshot) + len(supervisionLastRun) +
		len(drainedReviewLast) + len(eventSupervisionLast)
	supervisionMu.Unlock()
	if sLeft != 0 {
		t.Fatalf("终态清理后监督 map 仍有 %d 项", sLeft)
	}
	if got := roleLaneStageOf(id, "worker"); got != 0 {
		t.Fatalf("终态清理后 role lane stage 应为 0: %d", got)
	}
	if got := laneRedeploysOf(id, "worker", redeployQuota); got != 0 {
		t.Fatalf("终态清理后重派计数应为 0: %d", got)
	}
	edgeBreakerMu.Lock()
	_, edgeLeft := degenerateTrackers[4242]
	edgeBreakerMu.Unlock()
	if edgeLeft {
		t.Fatal("终态清理后 degenerateTrackers 仍有该任务")
	}
	if _, ok := legacyDistilled.Load(id); ok {
		t.Fatal("终态清理后 legacyDistilled 仍有该任务")
	}
	if _, ok := st.latest["task-4242-exp-9-main"]; ok {
		t.Fatal("终态清理后侧问 latest 仍有该任务")
	}
}

// MEM-MAP-BOUND-1 回归：同 profile 已有活跃 failover 实例时，新注册实例
// 不得停掉仍在 provByProfile 缓存中使用的旧实例探测 goroutine。
func TestMemMapActiveFailoverProbingNotKilled(t *testing.T) {
	prevID := int64(987654)
	p1 := memMapFakeProvider{}
	p2 := memMapFakeProvider{}
	prev := newEndpointFailover(prevID, "p", []string{"http://a", "http://b"}, []llm.Provider{p1, p2}, nil)
	fresh := newEndpointFailover(prevID, "p", []string{"http://a", "http://b"}, []llm.Provider{p1, p2}, nil)
	endpointFailoverMu.Lock()
	prev.lastUsed = time.Now()
	delete(endpointFailovers, prevID)
	endpointFailovers[prevID] = prev
	endpointFailoverMu.Unlock()
	registerEndpointFailover(fresh)
	endpointFailoverMu.Lock()
	defer endpointFailoverMu.Unlock()
	select {
	case <-prev.stopProbing:
		t.Fatal("活跃旧实例的探测 goroutine 被新注册停掉")
	default:
	}
	select {
	case <-fresh.stopProbing:
	default:
		t.Fatal("未被采纳的新实例探测应被停止")
	}
	delete(endpointFailovers, prevID)
	prev.stopProbingNow()
}
