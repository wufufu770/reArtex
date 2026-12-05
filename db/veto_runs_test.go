package db

// I-06（0.15.216）veto_runs 访问层单测：schema 幂等、落账/最近一条、列表限页、
// promo scope 判定（知识晋级门读面）。
//
// ⚠️ 需要 ARTEX_PG_DSN（testDSN 未配置时整包 SKIP——与全包同口径）。

import (
	"encoding/json"
	"testing"
)

func TestVetoRunsLedgerAndScope(t *testing.T) {
	dsn, _, err := DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	pg, err := Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer pg.Close()

	// schema 幂等：连打两枪不炸。
	if err := pg.EnsureVetoSchema(); err != nil {
		t.Fatal(err)
	}
	if err := pg.EnsureVetoSchema(); err != nil {
		t.Fatalf("二次应用应幂等: %v", err)
	}

	suite := "ut-db-veto-" + t.Name()
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id=$1`, suite) })

	if run, err := pg.LatestVetoRun(suite); err != nil || run != nil {
		t.Fatalf("无行应返回 (nil, nil): run=%v err=%v", run, err)
	}

	id1, err := pg.RecordVetoRun(&VetoRun{
		SuiteID: suite, TaskIDs: []int64{3, 5}, Passed: false,
		Evaluators: json.RawMessage(`{"paired_exact":false}`), Recomputed: true, RecomputeVerified: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	id2, err := pg.RecordVetoRun(&VetoRun{
		SuiteID: suite, TaskIDs: []int64{3, 5}, Passed: true,
		Evaluators: json.RawMessage(`{"paired_exact":true}`), Recomputed: true, RecomputeVerified: true,
	})
	if err != nil || id2 == id1 {
		t.Fatalf("两行应有不同 id: %d vs %d err=%v", id1, id2, err)
	}

	latest, err := pg.LatestVetoRun(suite)
	if err != nil || latest == nil {
		t.Fatalf("最近一条应可读: %v", err)
	}
	if !latest.Passed || !latest.RecomputeVerified || len(latest.TaskIDs) != 2 {
		t.Fatalf("最近一条字段不对: %+v", latest)
	}

	runs, err := pg.ListVetoRuns(suite, 1)
	if err != nil || len(runs) != 1 {
		t.Fatalf("limit=1 应只回一条: %d %v", len(runs), err)
	}

	// promo scope 判定（知识晋级门读面）：passed+verified 才 true。
	if pg.VetoVerifiedForScope(suite) {
		t.Fatal("suite 无 promo 前缀，scope 判定必须 false")
	}
	promo := VetoPromoSuitePrefix + suite
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id=$1`, promo) })
	if _, err := pg.RecordVetoRun(&VetoRun{
		SuiteID: promo, Passed: true, Evaluators: json.RawMessage(`{}`), RecomputeVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	if !pg.VetoVerifiedForScope(suite) {
		t.Fatal("promo:<scope> passed+verified ⇒ scope 判定 true")
	}
	if pg.VetoVerifiedForScope("不存在 scope " + suite) {
		t.Fatal("无记录的 scope 判定必须 false")
	}
}
