package db

// I-03 测试（db 层）：hit/miss 确定性记账与幂等去重、连败推导、草稿状态机
//（draft -> approved|rejected 单向）、人工复活（失败计数清零重计）。

import "testing"

// kbTestStrategy 建一条并手动置 active 的策略（记账与退役测试的夹具；
// CreateStrategy 结构性只写 quarantined，active 化走宿主侧同款 UPDATE）。
func kbTestStrategy(t *testing.T, d *DB, name string) int64 {
	t.Helper()
	id, err := d.CreateStrategy(&Strategy{Name: name, Summary: "kb 记账测试打法"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE strategies SET state='active' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestKBLedgerHitMissAccounting(t *testing.T) {
	d := snapTestDB(t)
	sid := kbTestStrategy(t, d, "kb-ledger-hit-miss")

	// hit：hit_count/usage_count/run_utility 各 +1，明细一行。
	if err := d.RecordKBHit(sid, 1, 11, 111); err != nil {
		t.Fatal(err)
	}
	s, err := d.GetStrategy(sid)
	if err != nil || s == nil {
		t.Fatalf("读策略失败: %v", err)
	}
	if s.HitCount != 1 || s.UsageCount != 1 || s.RunUtility != 1 {
		t.Fatalf("hit 记账不一致: hit=%d usage=%d utility=%f", s.HitCount, s.UsageCount, s.RunUtility)
	}

	// miss：miss_count+1、run_utility-1，连败=1。
	n, err := d.RecordKBMiss(sid, 1, 12)
	if err != nil || n != 1 {
		t.Fatalf("首次 miss 应返回连败 1: n=%d err=%v", n, err)
	}
	if s, _ = d.GetStrategy(sid); s.MissCount != 1 || s.RunUtility != 0 {
		t.Fatalf("miss 记账不一致: miss=%d utility=%f", s.MissCount, s.RunUtility)
	}

	// 幂等：同一（strategy,intent,miss）重放不重复计数，连败数不变。
	n2, err := d.RecordKBMiss(sid, 1, 12)
	if err != nil || n2 != 1 {
		t.Fatalf("重放 miss 应幂等且连败仍为 1: n=%d err=%v", n2, err)
	}
	if s, _ = d.GetStrategy(sid); s.MissCount != 1 {
		t.Fatalf("重放 miss 不得重复计数: %d", s.MissCount)
	}

	// 换新意图连败推进到 5。
	for i := int64(13); i <= 16; i++ {
		if n, err = d.RecordKBMiss(sid, 1, i); err != nil {
			t.Fatal(err)
		}
	}
	if n != 5 {
		t.Fatalf("5 个不同意图连败应返回 5: %d", n)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM kb_ledger WHERE strategy_id=$1`, sid).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 6 { // 1 hit + 5 miss（重放被唯一索引吃掉）
		t.Fatalf("kb_ledger 明细行数应为 6: %d", rows)
	}
	if c, err := d.KBConsecutiveMisses(sid); err != nil || c != 5 {
		t.Fatalf("连败推导应为 5: %d (%v)", c, err)
	}
}

func TestKBConsecutiveMissesResetOnHit(t *testing.T) {
	d := snapTestDB(t)
	sid := kbTestStrategy(t, d, "kb-ledger-reset")
	for i := int64(1); i <= 3; i++ {
		if _, err := d.RecordKBMiss(sid, 9, i); err != nil {
			t.Fatal(err)
		}
	}
	if c, _ := d.KBConsecutiveMisses(sid); c != 3 {
		t.Fatalf("三连败应为 3: %d", c)
	}
	if err := d.RecordKBHit(sid, 9, 4, 44); err != nil {
		t.Fatal(err)
	}
	if c, _ := d.KBConsecutiveMisses(sid); c != 0 {
		t.Fatalf("hit 后连败应清零: %d", c)
	}
	if n, err := d.RecordKBMiss(sid, 9, 5); err != nil || n != 1 {
		t.Fatalf("hit 后首条 miss 连败应重新数 1: n=%d err=%v", n, err)
	}
}

func TestKBDraftStateMachine(t *testing.T) {
	d := snapTestDB(t)
	// 非法 kind / 空 payload 拒。
	if _, err := d.CreateKBDraft("nope", map[string]any{"a": 1}); err == nil {
		t.Fatal("非法 kind 应拒")
	}
	if _, err := d.CreateKBDraft("strategy", nil); err == nil {
		t.Fatal("空 payload 应拒")
	}
	id, err := d.CreateKBDraft("", map[string]any{
		"category": "kb-draft-test",
		"template": "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批门槛测试。",
	})
	if err != nil {
		t.Fatal(err)
	}
	dr, err := d.GetKBDraft(id)
	if err != nil || dr == nil {
		t.Fatalf("读草稿失败: %v", err)
	}
	if dr.State != KBDraftDraft || dr.Kind != "strategy" {
		t.Fatalf("新草稿应为 draft/strategy: %+v", dr)
	}
	// 非法目标态拒；审批须写操作人。
	if err := d.SetKBDraftState(id, KBDraftDraft, "alice"); err == nil {
		t.Fatal("迁移到 draft 应拒")
	}
	if err := d.SetKBDraftState(id, KBDraftApproved, ""); err == nil {
		t.Fatal("无操作人应拒")
	}
	if err := d.SetKBDraftState(id, KBDraftApproved, "alice"); err != nil {
		t.Fatal(err)
	}
	dr, _ = d.GetKBDraft(id)
	if dr.State != KBDraftApproved || dr.ReviewedBy != "alice" || dr.ReviewedAt == nil {
		t.Fatalf("审批后状态不一致: %+v", dr)
	}
	// 终态不可重复审批。
	if err := d.SetKBDraftState(id, KBDraftRejected, "alice"); err == nil {
		t.Fatal("已审结草稿应不可重复审批")
	}
	// 列表面。
	approved, err := d.ListKBDrafts(KBDraftApproved, 10)
	if err != nil || len(approved) == 0 {
		t.Fatalf("列 approved 草稿失败: %v", err)
	}
}

func TestReviveKBStrategyClearsMissAccounting(t *testing.T) {
	d := snapTestDB(t)
	sid := kbTestStrategy(t, d, "kb-revive-test")
	if err := d.RecordKBHit(sid, 3, 30, 300); err != nil {
		t.Fatal(err)
	}
	for i := int64(31); i <= 35; i++ {
		if _, err := d.RecordKBMiss(sid, 3, i); err != nil {
			t.Fatal(err)
		}
	}
	changed, err := d.AutoRetireStrategy(sid, "kb: 5 consecutive misses")
	if err != nil || !changed {
		t.Fatalf("五连败应自动退役: changed=%v err=%v", changed, err)
	}
	if s, _ := d.GetStrategy(sid); s.State != StrategyRetired {
		t.Fatalf("应已退役: %s", s.State)
	}
	// 复活：active + miss_count=0 + miss 明细清理 + hit 明细保留。
	if err := d.ReviveKBStrategy(sid, "alice"); err != nil {
		t.Fatal(err)
	}
	s, _ := d.GetStrategy(sid)
	if s.State != StrategyActive || s.MissCount != 0 || s.RetiredReason != "" {
		t.Fatalf("复活后应 active 且失败计数清零: state=%s miss=%d reason=%s", s.State, s.MissCount, s.RetiredReason)
	}
	var misses, hits int
	_ = d.QueryRow(`SELECT count(*) FROM kb_ledger WHERE strategy_id=$1 AND outcome='miss'`, sid).Scan(&misses)
	_ = d.QueryRow(`SELECT count(*) FROM kb_ledger WHERE strategy_id=$1 AND outcome='hit'`, sid).Scan(&hits)
	if misses != 0 || hits != 1 {
		t.Fatalf("复活应清 miss 留 hit: misses=%d hits=%d", misses, hits)
	}
	// 连败从头重计。
	if c, _ := d.KBConsecutiveMisses(sid); c != 0 {
		t.Fatalf("复活后连败应重计为 0: %d", c)
	}
	// 非 retired 不可复活。
	if err := d.ReviveKBStrategy(sid, "alice"); err == nil {
		t.Fatal("active 策略应不可复活")
	}
	if err := d.ReviveKBStrategy(sid, ""); err == nil {
		t.Fatal("复活必须写操作人")
	}
}
