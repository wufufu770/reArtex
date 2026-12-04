package agent

// G-09 未测资产聚类测试（卡面验收 2）：
//  1. 未测资产 100 个、5 个技术栈 → 聚类出 ≤5 簇，且同簇资产技术栈一致；
//  2. planner 每轮只取 Top-N 簇（N 可配），其余簇不进提示词（renderAssetClusters
//     只渲染被截断后的簇列表——「不进提示词」由 Top-N 截断保证）。
// 另覆盖：词干归一化（版本号折叠）、确定性（同输入恒同输出）、打分排序
//（可达性 × 价值）与簇优先级 √数量规模平衡。

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// clusterFixtureAssets 造 n 个资产：5 个技术栈轮转，全部同词干（root）——
// 期望恰好按技术栈聚成 5 簇（每簇 20 个）。
func clusterFixtureAssets(n int) []*db.Asset {
	assets := make([]*db.Asset, 0, n)
	for i := 0; i < n; i++ {
		s := i % 5
		assets = append(assets, &db.Asset{
			ID:           int64(1000 + i),
			URL:          fmt.Sprintf("https://stack%d.example.test/", s),
			Technologies: []string{fmt.Sprintf("stack-%d", s)},
		})
	}
	return assets
}

// TestAssetClusterFiveStacksHundredAssets 是卡面验收 2 原样：100 资产 5 栈 →
// ≤5 簇、同簇技术栈一致、不重不漏全覆盖。
func TestAssetClusterFiveStacksHundredAssets(t *testing.T) {
	assets := clusterFixtureAssets(100)
	clusters := ClusterUntestedAssets(assets, 0) // 0 = 默认 Top-5
	if len(clusters) == 0 || len(clusters) > 5 {
		t.Fatalf("100 资产 5 栈应聚出 ≤5 簇，实际 %d", len(clusters))
	}
	seen := map[int64]bool{}
	for _, c := range clusters {
		if len(c.TechStack) != 1 {
			t.Fatalf("单栈夹具的簇应只有一个技术栈: %+v", c.TechStack)
		}
		for _, a := range c.Assets {
			// 同簇资产技术栈一致（本夹具单栈：资产栈 == 簇栈）。
			if strings.Join(a.Technologies, "+") != strings.Join(c.TechStack, "+") {
				t.Fatalf("簇 %s 内资产 %d 技术栈不一致: %v vs 簇 %v", c.Key, a.ID, a.Technologies, c.TechStack)
			}
			if seen[a.ID] {
				t.Fatalf("资产 %d 重复出现在多簇", a.ID)
			}
			seen[a.ID] = true
		}
	}
	if len(seen) != 100 {
		t.Fatalf("聚类应覆盖全部 100 个资产（不重不漏）: %d", len(seen))
	}
}

// TestAssetClusterTopNCutAndRender 验收 2 的 N 可配 + 其余簇不进提示词。
func TestAssetClusterTopNCutAndRender(t *testing.T) {
	assets := clusterFixtureAssets(100)
	full := ClusterUntestedAssets(assets, 0)
	if len(full) != 5 {
		t.Fatalf("全量应 5 簇: %d", len(full))
	}
	// N=3：只留优先级前 3 的簇，顺序与全量一致（确定性截断，不重排）。
	top3 := ClusterUntestedAssets(assets, 3)
	if len(top3) != 3 {
		t.Fatalf("Top-3 应 3 簇: %d", len(top3))
	}
	for i := range top3 {
		if top3[i].Key != full[i].Key {
			t.Fatalf("Top-N 截断应保持全量序: [%d] %s != %s", i, top3[i].Key, full[i].Key)
		}
	}
	// 其余簇不进提示词：渲染只含 Top-3 的键，第 4/5 簇的键不出现。
	rendered := renderAssetClusters(top3)
	if rendered == "" {
		t.Fatal("渲染不应为空")
	}
	for i, c := range full {
		in := strings.Contains(rendered, c.Key)
		if i < 3 && !in {
			t.Fatalf("Top-3 簇 %s 应出现在提示词", c.Key)
		}
		if i >= 3 && in {
			t.Fatalf("第 %d 簇 %s 不得进提示词（其余簇不进提示词）", i+1, c.Key)
		}
	}
	// N 大于簇数：全量返回，不虚造空簇。
	if got := ClusterUntestedAssets(assets, 7); len(got) != 5 {
		t.Fatalf("N=7 > 5 簇时应返回全部 5 簇: %d", len(got))
	}
	// 簇数可配的默认值兜底：topN<=0 回落 clusterTopNDefault。
	if got := ClusterUntestedAssets(assets, -1); len(got) != clusterTopNDefault {
		t.Fatalf("topN<=0 应回落默认 Top-%d: %d", clusterTopNDefault, len(got))
	}
}

// TestAssetClusterDeterministic 同输入恒同输出（map 遍历乱序被显式排序抵消）。
func TestAssetClusterDeterministic(t *testing.T) {
	assets := clusterFixtureAssets(60)
	// 打乱技术栈归属制造非平凡簇：偶数号资产多带一个共享栈词。
	for i := range assets {
		if i%2 == 0 {
			assets[i].Technologies = append(assets[i].Technologies, "shared-mid")
		}
	}
	a := ClusterUntestedAssets(assets, 4)
	b := ClusterUntestedAssets(assets, 4)
	if !reflect.DeepEqual(a, b) {
		t.Fatal("同输入两次聚类结果必须完全一致")
	}
}

// TestAssetClusterStemNormalization 词干归一化：版本号/尾缀数字折叠、URL 首段/
// 域名首标签/IP 段。同栈同结构的资产（/api/v1 与 /api/v9）落同簇。
func TestAssetClusterStemNormalization(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{{"版本折叠", "v2", "v"}, {"数字尾缀", "items3", "items"}, {"大小写", "API", "api"},
		{"空段", "", "(root)"}, {"纯数字", "8080", "8080"}}
	for _, c := range cases {
		if got := pathStem(c.in); got != c.want {
			t.Fatalf("pathStem(%q)=%q, want %q", c.in, got, c.want)
		}
	}
	u := &db.Asset{URL: "https://h.example.test/api/users/1"}
	if got := assetStem(u); got != "api" {
		t.Fatalf("URL 词干应取路径首段: %q", got)
	}
	if got := assetStem(&db.Asset{URL: "https://h.example.test/"}); got != "(root)" {
		t.Fatalf("无路径 URL 词干应 (root): %q", got)
	}
	if got := assetStem(&db.Asset{Domain: "Api.Example.Com"}); got != "api" {
		t.Fatalf("域名词干应取首标签: %q", got)
	}
	if got := assetStem(&db.Asset{IP: "10.0.1.5"}); got != "10.0.1.x" {
		t.Fatalf("IP 词干应取 /24 段: %q", got)
	}
	// 同栈 + /api/v1 vs /api/v9 → 同簇键。
	k1 := assetClusterKey(&db.Asset{URL: "https://h.test/api/v1/users", Technologies: []string{"spring"}})
	k2 := assetClusterKey(&db.Asset{URL: "https://h.test/api/v9/orders", Technologies: []string{"Spring"}})
	if k1 != k2 {
		t.Fatalf("同栈同结构（仅版本号差）应同簇: %q vs %q", k1, k2)
	}
	// 无栈资产进 (unknown) 组，不猜栈。
	if k := assetClusterKey(&db.Asset{URL: "https://h.test/"}); !strings.Contains(k, "(unknown)") {
		t.Fatalf("无栈资产聚类键应含 (unknown): %q", k)
	}
}

// TestAssetClusterScoringOrder 簇内按可达性×价值降序；簇优先级 = 均分×√数量
// （质量×规模平衡：4 个平庸资产的簇可以压过 1 个高分孤星）。同簇要求同技术栈
// 集合 + 同词干 ⇒ 簇内分差来自状态码/凭据。
func TestAssetClusterScoringOrder(t *testing.T) {
	// 同键（同栈 ["a"] + 同词干 app）三档价值：状态码+凭据 > 仅凭据 > 裸 URL。
	high := &db.Asset{ID: 1, URL: "https://h.test/app", StatusCode: ptrInt(200),
		Auth: []map[string]any{{"type": "cookie"}}, Technologies: []string{"a"}}
	mid := &db.Asset{ID: 2, URL: "https://h.test/app2", Auth: []map[string]any{{"type": "basic"}},
		Technologies: []string{"a"}}
	low := &db.Asset{ID: 3, URL: "https://h.test/app3", Technologies: []string{"a"}}
	if assetProbeScore(high) <= assetProbeScore(mid) || assetProbeScore(mid) <= assetProbeScore(low) {
		t.Fatalf("打分应 状态码+凭据 > 仅凭据 > 裸 URL: %v %v %v",
			assetProbeScore(high), assetProbeScore(mid), assetProbeScore(low))
	}
	// 可达性打分独立验证（无需同簇）：URL > 域名 > IP。
	if !(assetProbeScore(&db.Asset{URL: "http://x/"}) > assetProbeScore(&db.Asset{Domain: "x.test"}) &&
		assetProbeScore(&db.Asset{Domain: "x.test"}) > assetProbeScore(&db.Asset{IP: "1.2.3.4"})) {
		t.Fatal("可达性打分应 URL > 域名 > IP")
	}
	clusters := ClusterUntestedAssets([]*db.Asset{low, mid, high}, 0)
	if len(clusters) != 1 {
		t.Fatalf("同键应 1 簇: %d", len(clusters))
	}
	ids := clusters[0].AssetIDs
	if len(ids) != 3 || ids[0] != 1 || ids[1] != 2 || ids[2] != 3 {
		t.Fatalf("簇内应按可达性×价值降序: %v", ids)
	}
	// 规模平衡：4 个均分 1.05 的资产（优先级 1.05×2=2.1）压过 1 个 1.55 孤星。
	big := make([]*db.Asset, 4)
	for i := range big {
		big[i] = &db.Asset{ID: int64(10 + i), URL: "https://b.test/", Technologies: []string{"plain"}}
	}
	star := &db.Asset{ID: 99, URL: "https://s.test/x", StatusCode: ptrInt(200),
		Auth: []map[string]any{{"type": "basic"}}, Technologies: []string{"rich", "r2", "r3", "r4", "r5"}}
	both := ClusterUntestedAssets(append(big, star), 0)
	if len(both) != 2 || both[0].Priority <= both[1].Priority {
		t.Fatalf("√数量规模平衡失效: %+v", both)
	}
	if both[0].Key == both[1].Key {
		t.Fatal("两簇键不应相同")
	}
}

// ptrInt 是测试用 *int 构造（db.Asset.StatusCode）。
func ptrInt(v int) *int { return &v }
