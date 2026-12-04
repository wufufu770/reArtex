package agent

// G-09 未测资产聚类排序——确定性计算（不调 LLM）：按「技术栈指纹 + 端点/路径
// 词干」把未测资产分簇，同簇排在一起、簇内按「可达性 × 价值」排序，簇间按簇
// 优先级排序；planner 每轮只取 Top-N 簇（N 可配），其余簇不进提示词。
//
// 词干归一化复用 E-04 去重的思路（组件/路径词干——大小写折叠、取首段、去常见
// 噪声），不引入 SimHash 依赖（资产量级下词干分组已足够且可解释——卡面明示
// 「SimHash 或组件/路径词干」二选一）。

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// AssetCluster 是一簇未测资产：同技术栈指纹 + 同端点/路径词干。
type AssetCluster struct {
	Key       string      `json:"key"`              // 归一化聚类键（技术栈指纹 + 词干）
	AssetIDs  []int64     `json:"asset_ids"`        // 簇内资产 id（簇内优先级降序）
	Assets    []*db.Asset `json:"assets,omitempty"` // 簇内资产（同序；planner 提示词消费摘要）
	TechStack []string    `json:"tech_stack"`       // 簇内出现过的技术栈（并集）
	Priority  float64     `json:"priority"`         // 簇优先级 = 簇内均分 × √数量（质量×规模平衡）
}

// clusterTopNDefault 是 planner 每轮派发的默认簇数上限（settings 键
// planner_cluster_topn 可覆盖——「N 可配」；0/负值回落此默认）。
const clusterTopNDefault = 5

// clusterTopNSetting 是 settings 键名（server 侧 settings 表读写）。
const clusterTopNSetting = "planner_cluster_topn"

// clusterBacklogCap 是聚类前拉取未测资产清单的上限（防全量铺开；200 内聚
// 类 CPU 可忽略，500 封顶兜底异常大的任务）。
const clusterBacklogCap = 500

// assetClusterKey 是单资产的聚类键：技术栈指纹（排序后小写并集）+ 目标词干
// （URL 路径首段 / 域名首标签 / IP 段——同栈同路径形态的资产天然同簇）。
// technologies 为空的资产进 "(unknown)" 栈组——聚类是确定性分组，不猜栈。
func assetClusterKey(a *db.Asset) string {
	techs := make([]string, 0, len(a.Technologies))
	for _, t := range a.Technologies {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" {
			techs = append(techs, t)
		}
	}
	sort.Strings(techs)
	if len(techs) == 0 {
		techs = append(techs, "(unknown)")
	}
	return strings.Join(techs, "+") + "|" + assetStem(a)
}

// assetStem 是端点/路径词干：URL 取路径首段（/api/users → /api）；域名取首
// 标签（api.example.com → api）；IP 取 /24 段前缀。空则 "(root)"。
func assetStem(a *db.Asset) string {
	if a.URL != "" {
		if u, err := url.Parse(a.URL); err == nil {
			p := strings.Trim(u.Path, "/")
			if p == "" {
				return "(root)"
			}
			seg := strings.SplitN(p, "/", 2)[0]
			return pathStem(seg)
		}
	}
	if a.Domain != "" {
		parts := strings.SplitN(strings.ToLower(a.Domain), ".", 2)
		return pathStem(parts[0])
	}
	if a.IP != "" {
		if i := strings.LastIndex(a.IP, "."); i > 0 {
			return a.IP[:i] + ".x"
		}
		return a.IP
	}
	return "(root)"
}

// pathStem 去掉词干尾部的版本号/数字噪声（v2 → v；user123 → user）——同结构
// 不同实例的资产落同簇（E-04 词干同思路）。
func pathStem(seg string) string {
	seg = strings.ToLower(strings.TrimSpace(seg))
	if seg == "" {
		return "(root)"
	}
	// 折叠尾缀数字/版本：v2、v10、items3 → v/items
	b := strings.TrimRight(seg, "0123456789")
	if b == "" {
		return seg
	}
	return b
}

// assetProbeScore 是单资产的「可达性 × 价值」确定性打分：
//
//	可达性：URL 直接可达 1.0 > 域名 0.6 > IP(+端口) 0.5 > 其它 0.3；
//	价值：已有存活状态码（探明可打）+0.2，带认证面（auth 非空）+0.3，
//	      技术栈密度 min(n,5)×0.05（指纹越全，攻击面知识越可用）。
//
// 分值域 [0.3, 1.75]，纯函数无副作用——排序完全可复现。
func assetProbeScore(a *db.Asset) float64 {
	score := 0.3
	switch {
	case a.URL != "":
		score = 1.0
	case a.Domain != "":
		score = 0.6
	case a.IP != "":
		score = 0.5
	}
	if a.StatusCode != nil {
		score += 0.2
	}
	if len(a.Auth) > 0 {
		score += 0.3
	}
	n := len(a.Technologies)
	if n > 5 {
		n = 5
	}
	score += float64(n) * 0.05
	return score
}

// ClusterUntestedAssets 对未测资产聚类并按优先级排序，返回 Top-N 簇
// （topN<=0 取默认）。确定性：同输入恒同输出（排序带键名次级 tie-break）。
func ClusterUntestedAssets(assets []*db.Asset, topN int) []AssetCluster {
	if topN <= 0 {
		topN = clusterTopNDefault
	}
	if len(assets) == 0 {
		return []AssetCluster{}
	}
	groups := map[string][]*db.Asset{}
	for _, a := range assets {
		if a == nil {
			continue
		}
		k := assetClusterKey(a)
		groups[k] = append(groups[k], a)
	}
	clusters := make([]AssetCluster, 0, len(groups))
	for k, members := range groups {
		// 簇内按打分降序、id 升序（确定性 tie-break）。
		sort.Slice(members, func(i, j int) bool {
			si, sj := assetProbeScore(members[i]), assetProbeScore(members[j])
			if si != sj {
				return si > sj
			}
			return members[i].ID < members[j].ID
		})
		techs := map[string]bool{}
		var sum float64
		ids := make([]int64, 0, len(members))
		for _, m := range members {
			ids = append(ids, m.ID)
			sum += assetProbeScore(m)
			for _, t := range m.Technologies {
				if t = strings.TrimSpace(t); t != "" {
					techs[t] = true
				}
			}
		}
		stack := make([]string, 0, len(techs))
		for t := range techs {
			stack = append(stack, t)
		}
		sort.Strings(stack)
		clusters = append(clusters, AssetCluster{
			Key:       k,
			AssetIDs:  ids,
			Assets:    members,
			TechStack: stack,
			Priority:  sum / float64(len(members)) * sqrtF(float64(len(members))),
		})
	}
	// 簇间按优先级降序、键升序（确定性 tie-break），截 Top-N。
	sort.Slice(clusters, func(i, j int) bool {
		if clusters[i].Priority != clusters[j].Priority {
			return clusters[i].Priority > clusters[j].Priority
		}
		return clusters[i].Key < clusters[j].Key
	})
	if len(clusters) > topN {
		clusters = clusters[:topN]
	}
	return clusters
}

// sqrtF 是确定性平方根（避免为这一个用途引入 math 的浮点不确定性讨论——
// math.Sqrt 本身确定，这里只是包一层语义名）。
func sqrtF(x float64) float64 {
	if x <= 0 {
		return 0
	}
	// 牛顿迭代 24 轮：float64 精度收敛，纯算术无外部依赖。
	g := x
	for i := 0; i < 24; i++ {
		g = (g + x/g) / 2
	}
	return g
}

// renderAssetClusters 把 Top-N 簇渲染成 planner 提示词块（每簇一行摘要，
// 不铺全量资产——「其余簇不进提示词」由 Top-N 截断保证）。
func renderAssetClusters(clusters []AssetCluster) string {
	if len(clusters) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("【未测资产聚类（Top-%d 簇，按可达性×价值排序）】\n", len(clusters)))
	for i, c := range clusters {
		b.WriteString(fmt.Sprintf("%d. [%s] %d 个资产 | 技术栈: %s | 优先级 %.2f | 资产 id: %v\n",
			i+1, c.Key, len(c.AssetIDs), strings.Join(c.TechStack, ","), c.Priority, c.AssetIDs))
	}
	return b.String()
}

// plannerClusterBlock 是 planner 每轮态势里的未测资产聚类块：拉本任务未测
// backlog（上限 clusterBacklogCap）→ 取范围内完整资产行（技术栈/URL 在全行上，
// CoverageAsset 摘要行没有）→ 聚类取 Top-N（settings planner_cluster_topn 可配）
// → 渲染。任何一步拿不到数据就返回空串（本块是态势的增强层，不是职责层——
// 失败只瘦掉本块，不影响规划轮）。
func (t *ToolSet) plannerClusterBlock(taskID int64) string {
	if t.as == nil || t.taskID <= 0 || t.ts == nil {
		return ""
	}
	topN := clusterTopNDefault
	if pg := t.ts.DB(); pg != nil {
		if v, ok, err := pg.GetSetting(clusterTopNSetting); err == nil && ok {
			if n, perr := strconv.Atoi(strings.TrimSpace(v)); perr == nil && n > 0 {
				topN = n
			}
		}
	}
	backlog, _, err := t.as.ListUntestedAssetsWithSources(t.taskID, "", clusterBacklogCap, 0)
	if err != nil || len(backlog) == 0 {
		return ""
	}
	ids := make([]int64, 0, len(backlog))
	for _, ca := range backlog {
		ids = append(ids, ca.ID)
	}
	rows, err := t.as.GetByIDsInScope(t.taskID, ids)
	if err != nil || len(rows) == 0 {
		return ""
	}
	return renderAssetClusters(ClusterUntestedAssets(rows, topN))
}
