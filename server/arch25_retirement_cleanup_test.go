package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// arch/2.5 任务 2.5「连败退役清理」接线钉：
// server.EvaluateRetirement 判定 → db.AutoRetireStrategy 迁移（保留墓园/证据链）；
// 阈值 -0.3、usage_count 口径、缓存失效与纯代码（0 Token）判定均不放宽。
func TestArch25RetirementCleanupWiringAndCacheInvalidation(t *testing.T) {
	_, pg := taskHallTestServer(t)
	sfx := curatorTestSuffix() % 100000
	at := curatorAssetType(sfx, "arch25")
	sid := curatorStrategy(t, pg, fmt.Sprintf("arch25-退役清理-%d", sfx), at, "m1")
	curatorFreezeCorpus(t, pg, int64(700090)+sfx, at, []string{"m1"})
	curatorAdopt(t, pg, sid, db.StrategyMinObservations, "m1")
	f := curatorFinding(t, pg, db.FindingFalsePositive)
	if err := pg.LinkStrategyEvidence(sid, "finding", strconv.FormatInt(f, 10), "validated_by", "sha256:arch25"); err != nil {
		t.Fatalf("挂证据: %v", err)
	}
	curatorSetColumn(t, pg, sid, "confidence", -0.5)
	// retrieval_count 拉高但 usage_count 保持 5：退役前置只认 usage_count。
	curatorSetColumn(t, pg, sid, "retrieval_count", 999)
	if err := pg.RefreshStrategyUtility(); err != nil {
		t.Fatalf("刷新 utility: %v", err)
	}

	dec, err := EvaluateRetirement(pg, *curatorState(t, pg, sid))
	if err != nil || !dec.Eligible || !dec.Retire {
		t.Fatalf("EvaluateRetirement 应判定退役: dec=%+v err=%v", dec, err)
	}
	if dec.UsageCount < db.StrategyMinObservations || dec.ConfidenceThreshold != db.StrategyConfidenceRetireThreshold {
		t.Fatalf("退役口径不得放宽: %+v", dec)
	}

	// 两个 scope 的缓存行：退役迁移必须按既有 KnowledgeCacheInvalidateScope 失效。
	q := fmt.Sprintf("arch25-retire-cache-%d", sfx)
	stratKey := db.KnowledgeCacheKey(db.KnowledgeScopeStrategy, q, 3, nil)
	kbKey := db.KnowledgeTenantCacheKey(db.KnowledgeScopeKB, q, 3, db.KnowledgeTenant{TaskID: 910001, AgentKey: "worker"}, nil)
	payload := json.RawMessage(`"cached"`)
	for _, pair := range []struct{ key, scope string }{{stratKey, db.KnowledgeScopeStrategy}, {kbKey, db.KnowledgeScopeKB}} {
		if err := pg.KnowledgeCachePut(pair.key, pair.scope, payload, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1 OR cache_key=$2`, stratKey, kbKey)
	})

	// 走真实 Curator.RunOnce（EvaluateRetirement → AutoRetireStrategy 的接线点）。
	rep, err := NewCurator(pg).RunOnce(context.Background())
	if err != nil {
		t.Fatalf("Curator.RunOnce: %v", err)
	}
	found := false
	for _, id := range rep.Retired {
		if id == sid {
			found = true
		}
	}
	if !found {
		t.Fatalf("RunOnce 应经 EvaluateRetirement → AutoRetireStrategy 清理策略 %d: retired=%v", sid, rep.Retired)
	}
	st, err := pg.GetStrategy(sid)
	if err != nil || st == nil || st.State != db.StrategyRetired || st.RetiredReason == "" {
		t.Fatalf("退役 ≠ 删除：应保留 state=retired 与 retired_reason: st=%+v err=%v", st, err)
	}
	var links int
	if err := pg.QueryRow(`SELECT count(*) FROM strategy_evidence WHERE strategy_id=$1`, sid).Scan(&links); err != nil || links == 0 {
		t.Fatalf("证据链必须整条保留（墓园可复活）: links=%d err=%v", links, err)
	}
	for _, key := range []string{stratKey, kbKey} {
		e, err := pg.KnowledgeCacheGet(key)
		if err != nil || e != nil {
			t.Fatalf("退役后缓存必须失效: key=%s entry=%v err=%v", key, e, err)
		}
	}
	// 墓园复活：人工出口仍可用，失败计数清零重计。
	if err := pg.ReviveKBStrategy(sid, "arch25-operator"); err != nil {
		t.Fatalf("墓园复活失败: %v", err)
	}
	if st, _ = pg.GetStrategy(sid); st.State != db.StrategyActive || st.MissCount != 0 {
		t.Fatalf("复活应回 active 且 miss_count 清零: %+v", st)
	}
}
