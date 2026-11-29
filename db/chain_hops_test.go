package db

import (
	"testing"
)

// chain_hops 访问层（D-08-W1）。PG 用例：无库自动跳过（仓库通用模式）。

func newChainHopsStore(t *testing.T) (*DB, *ExplorationStore) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureChainHopsSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	expID, err := d.CreateExploration("chain-hops 测试探索", "验证续跳映射")
	if err != nil {
		t.Fatalf("建探索失败: %v", err)
	}
	return d, d.Exploration(expID)
}

// chainHopsSeedPairs 是卡面原文的六条种子 (from_category, to_kind)。
var chainHopsSeedPairs = map[string][]string{
	"sqli":   {"exploit", "recon"},
	"upload": {"exploit", "verify"},
	"xss":    {"exploit"},
	"ssrf":   {"exploit"},
}

func chainHopsCount(t *testing.T, d *DB) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM chain_hops`).Scan(&n); err != nil {
		t.Fatalf("数 chain_hops 行: %v", err)
	}
	return n
}

// TestChainHopsSeedIdempotent：六条种子落库且重跑（schema 二次应用）不重复。
func TestChainHopsSeedIdempotent(t *testing.T) {
	d, _ := newChainHopsStore(t)
	if got := chainHopsCount(t, d); got != 6 {
		t.Fatalf("种子应为 6 行，实际 %d", got)
	}
	// 重跑幂等（人工改过的行不被覆盖——ON CONFLICT DO NOTHING）。
	if err := d.EnsureChainHopsSchema(); err != nil {
		t.Fatalf("schema 第二次应用应幂等: %v", err)
	}
	if got := chainHopsCount(t, d); got != 6 {
		t.Fatalf("重跑后仍应 6 行，实际 %d", got)
	}
	// 六对 (from,to) 与卡面原文一致；min_severity 默认 high、max_hops 默认 3。
	rows, err := d.Query(`SELECT from_category, to_kind, min_severity, min_impact_level, max_hops, enabled FROM chain_hops ORDER BY id`)
	if err != nil {
		t.Fatalf("读种子: %v", err)
	}
	defer rows.Close()
	seen := map[string][]string{}
	for rows.Next() {
		var cat, kind, sev string
		var imp, hops int
		var en bool
		if err := rows.Scan(&cat, &kind, &sev, &imp, &hops, &en); err != nil {
			t.Fatalf("扫描种子行: %v", err)
		}
		if sev != "high" || imp != 0 || hops != 3 || !en {
			t.Errorf("种子行默认值不符: %s→%s sev=%s imp=%d hops=%d enabled=%v", cat, kind, sev, imp, hops, en)
		}
		seen[cat] = append(seen[cat], kind)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历种子: %v", err)
	}
	if len(seen) != len(chainHopsSeedPairs) {
		t.Fatalf("类别数不符: got %v", seen)
	}
	for cat, kinds := range chainHopsSeedPairs {
		got := seen[cat]
		if len(got) != len(kinds) {
			t.Errorf("类别 %s 应有 %v，实际 %v", cat, kinds, got)
			continue
		}
		for i, k := range kinds {
			if got[i] != k {
				t.Errorf("类别 %s 第 %d 条应 %s，实际 %s", cat, i, k, got[i])
			}
		}
	}
}

// TestChainHopsListByCategory：按类别过滤——sqli×2 / upload×2 / xss×1 / ssrf×1；
// 未知类别与空类别返回空。
func TestChainHopsListByCategory(t *testing.T) {
	_, st := newChainHopsStore(t)
	for cat, want := range map[string][]string{
		"sqli": {"exploit", "recon"}, "upload": {"exploit", "verify"},
		"xss": {"exploit"}, "ssrf": {"exploit"},
	} {
		hops, err := st.ListChainHops(cat)
		if err != nil {
			t.Fatalf("ListChainHops(%s): %v", cat, err)
		}
		if len(hops) != len(want) {
			t.Errorf("%s 应 %d 条，实际 %d", cat, len(want), len(hops))
			continue
		}
		for i, h := range hops {
			if h.ToKind != want[i] || h.FromCategory != cat {
				t.Errorf("%s 第 %d 条应为 %s，实际 %+v", cat, i, want[i], h)
			}
			if h.ToTemplate == "" {
				t.Errorf("%s→%s 模板为空", cat, h.ToKind)
			}
		}
	}
	for _, cat := range []string{"idor", "nosuch", ""} {
		hops, err := st.ListChainHops(cat)
		if err != nil {
			t.Fatalf("ListChainHops(%q): %v", cat, err)
		}
		if len(hops) != 0 {
			t.Errorf("类别 %q 应无映射，实际 %d 条", cat, len(hops))
		}
	}
}

// TestChainHopsEnabledExcluded：enabled=false 行不返回（读侧过滤——卡面安全
// 要求），恢复 enabled 后重新可见。
func TestChainHopsEnabledExcluded(t *testing.T) {
	d, st := newChainHopsStore(t)
	if _, err := d.Exec(`UPDATE chain_hops SET enabled=FALSE WHERE from_category='ssrf'`); err != nil {
		t.Fatalf("停用 ssrf: %v", err)
	}
	hops, err := st.ListChainHops("ssrf")
	if err != nil || len(hops) != 0 {
		t.Errorf("enabled=false 的 ssrf 行不得返回: %v err=%v", hops, err)
	}
	if _, err := d.Exec(`UPDATE chain_hops SET enabled=TRUE WHERE from_category='ssrf'`); err != nil {
		t.Fatalf("恢复 ssrf: %v", err)
	}
	if hops, err = st.ListChainHops("ssrf"); err != nil || len(hops) != 1 {
		t.Errorf("恢复后 ssrf 应可见 1 条: %v err=%v", hops, err)
	}
}

// TestChainHopsHopDispatched：去重查询回环——派发前 false；写血缘边（
// derived_from）+ 意图 payload.hop.to_kind 标记后 true；不同 to_kind / 不同
// finding 互不影响。
func TestChainHopsHopDispatched(t *testing.T) {
	_, st := newChainHopsStore(t)
	findingID, err := st.AddNode(KindFact, map[string]any{"text": "已确认 sqli finding 节点"}, 0, "confirmed", "test", nil)
	if err != nil {
		t.Fatalf("建 finding 节点: %v", err)
	}
	if ok, err := st.HopDispatched(findingID, "exploit"); err != nil || ok {
		t.Fatalf("派发前应 false: ok=%v err=%v", ok, err)
	}
	// 模拟 W2 派发：建续跳意图（payload.hop 标记）+ 血缘边。
	intentID, err := st.AddNode(KindIntent, map[string]any{
		"text": "续跳意图", "hop": map[string]any{"to_kind": "exploit", "from_finding": findingID, "hop_depth": 1},
	}, 90, "open", "chain-hop", nil)
	if err != nil {
		t.Fatalf("建续跳意图: %v", err)
	}
	if err := st.Link(findingID, RelDerivedFrom, intentID); err != nil {
		t.Fatalf("写血缘边: %v", err)
	}
	if ok, err := st.HopDispatched(findingID, "exploit"); err != nil || !ok {
		t.Fatalf("派发后应 true: ok=%v err=%v", ok, err)
	}
	// 不同 to_kind 未派发；另一 finding 未派发。
	if ok, err := st.HopDispatched(findingID, "recon"); err != nil || ok {
		t.Errorf("不同 to_kind 应 false: ok=%v err=%v", ok, err)
	}
	otherID, err := st.AddNode(KindFact, map[string]any{"text": "另一 finding"}, 0, "confirmed", "test", nil)
	if err != nil {
		t.Fatalf("建另一 finding: %v", err)
	}
	if ok, err := st.HopDispatched(otherID, "exploit"); err != nil || ok {
		t.Errorf("另一 finding 应 false: ok=%v err=%v", ok, err)
	}
}
