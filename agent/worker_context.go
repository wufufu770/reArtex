package agent

// G-09 worker 情境瘦身——每轮（本卡落地的是启动装配点）上下文只保留「本轮真正
// 需要」的内容：
//   ① 本意图的目标与范围（意图块本来就进 system，这里做摘要复述）；
//   ② 本轮直接相关的资产/发现摘要（同簇 Top-N，非全量）；
//   ③ 上一轮结论（handoff 继任摘要）。
// 其余（全量图谱/历史意图/远端资产）改为「按需取」：graph_overview 工具进
// worker 工具面（本卡起），显式拉取——拉取即记 meter（G-01 可观测）。
//
// 与 D-07 的分工：D-07 修图查询本身（快照/TTL 缓存/cold digest——已在仓），
// G-09 修「worker 每轮到底需要多少图内容」——本文件是消费侧的裁剪，不改
// graphOverviewData 的任何查询。

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// workerRelevantAssetsCap 是同簇相关资产摘要的上限（卡面：默认 Top-10）。
const workerRelevantAssetsCap = 10

// workerPriorFindingsCap 是同簇历史发现摘要的上限（卡面：Top-3）。
const workerPriorFindingsCap = 3

// WorkerRoundContext 是 worker 每轮真正需要的最小上下文（瘦身后）。
type WorkerRoundContext struct {
	IntentGoal     string   `json:"intent_goal"`     // 本意图目标与范围（一句话）
	RelevantAssets []string `json:"relevant_assets"` // 本轮直接相关的资产摘要（Top-10，非全量）
	PriorFindings  []string `json:"prior_findings"`  // 同簇历史发现摘要（Top-3）
	LastConclusion string   `json:"last_conclusion"` // 上一轮结论（handoff 摘要，一段）
	// 全量图谱 / 历史意图 / 远端资产不在此结构里：worker 用 graph_overview 等
	// 读工具按需拉取，拉取记 meter（G-01 可观测）。
}

// BuildWorkerRoundContext 在 worker execute() 启动装配处调用，替代「全量态势
// 塞进启动消息」。各块独立降级（某块读失败只瘦掉该块，不失败整个装配——
// 瘦身是优化层，不是职责层）：
//   - IntentGoal：意图 payload 的 text/目标字段（截断 500 字）；
//   - RelevantAssets：意图锚定资产（范围内全行已在 system）之外，从同簇
//     （assetClusterKey 相同）资产里取摘要 Top-10——「同簇」给的是联想面，
//     不是操作授权（操作边界仍由范围闸把守）；
//   - PriorFindings：本探索最新 3 条 finding 摘要（同簇相关性靠意图资产词干
//     命中过滤，过滤后不足 3 条就给最新凑——信息宁少勿缺是错误方向，宁旧勿无）；
//   - LastConclusion：最新 handoff 事实摘要（跨模型接管不丢上下文，P3 继任）。
func BuildWorkerRoundContext(tsx *ToolSet, as *db.AssetStore, taskID int64, intent *db.Node) *WorkerRoundContext {
	rc := &WorkerRoundContext{RelevantAssets: []string{}, PriorFindings: []string{}}
	if tsx == nil || tsx.ts == nil {
		return rc
	}
	// ① 意图目标。
	rc.IntentGoal = intentGoalText(intent)
	// ② 同簇相关资产摘要（锚定资产已全行进 system，这里补同簇联想面）。
	if as != nil && intent != nil {
		rc.RelevantAssets = sameClusterAssetSummaries(tsx, as, taskID, intent)
	}
	// ③ 同簇历史发现 Top-3。
	rc.PriorFindings = recentFindingSummaries(tsx, intent)
	// ④ 上一轮结论（handoff）。
	rc.LastConclusion = tsx.latestHandoffSummary()
	return rc
}

// intentGoalText 提取意图目标文本（payload.text / payload.goal 任一）。
func intentGoalText(intent *db.Node) string {
	if intent == nil {
		return ""
	}
	var p map[string]any
	if err := json.Unmarshal(intent.Payload, &p); err != nil {
		return ""
	}
	for _, k := range []string{"text", "goal"} {
		if s, ok := p[k].(string); ok && strings.TrimSpace(s) != "" {
			return truncRunes(strings.TrimSpace(s), 500)
		}
	}
	return ""
}

// sameClusterAssetSummaries 从本任务 site 类资产里找与意图锚定资产同簇的，
// 按簇优先级取摘要（一行一资产：id/url/栈）。锚定资产本身不重复进摘要。
func sameClusterAssetSummaries(tsx *ToolSet, as *db.AssetStore, taskID int64, intent *db.Node) []string {
	anchored := intentAssetIDs(intent)
	if len(anchored) == 0 {
		return []string{}
	}
	anchorAssets, err := as.GetByIDsInScope(taskID, anchored)
	if err != nil || len(anchorAssets) == 0 {
		return []string{}
	}
	anchorKeys := map[string]bool{}
	for _, a := range anchorAssets {
		anchorKeys[assetClusterKey(a)] = true
	}
	// URL 载体是 type='service'（service_type='http'）行——本仓库没有 'site'
	// 类型（assets_type_check 白名单：root_domain/ip/subdomain/app/service/endpoint）。
	sites, err := as.QueryByTask(taskID, "service", 200, 0)
	if err != nil {
		return []string{}
	}
	companions := []*db.Asset{}
	seen := map[int64]bool{}
	for _, a := range anchorAssets {
		seen[a.ID] = true
	}
	for _, s := range sites {
		if s == nil || seen[s.ID] {
			continue
		}
		if anchorKeys[assetClusterKey(s)] {
			companions = append(companions, s)
			seen[s.ID] = true
		}
	}
	// 同簇伴随资产按簇内打分排序取 Top-N（确定性，同 ClusterUntestedAssets 簇内序）。
	clusters := ClusterUntestedAssets(companions, workerRelevantAssetsCap)
	out := []string{}
	for _, c := range clusters {
		for _, a := range c.Assets {
			if len(out) >= workerRelevantAssetsCap {
				return out
			}
			out = append(out, assetOneLiner(a))
		}
	}
	return out
}

// recentFindingSummaries 取本探索最新 finding 摘要 Top-3（可见性同概览口径；
// 摘要一行一条，截断 200 字）。
func recentFindingSummaries(tsx *ToolSet, intent *db.Node) []string {
	nodes, err := tsx.ts.ListByKindVisible(tsx.scopeTaskID(), db.KindFinding, workerPriorFindingsCap+1)
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, n := range nodes {
		if len(out) >= workerPriorFindingsCap {
			break
		}
		var p map[string]any
		_ = json.Unmarshal(n.Payload, &p)
		summary, _ := p["summary"].(string)
		if summary == "" {
			if s, ok := p["text"].(string); ok {
				summary = s
			}
		}
		if strings.TrimSpace(summary) == "" {
			continue
		}
		out = append(out, fmt.Sprintf("#%d[%s] %s", n.ID, n.State, truncRunes(summary, 200)))
	}
	return out
}

// assetOneLiner 是单资产的一行摘要（id/URL 或域名/栈——瘦身面不铺全行）。
func assetOneLiner(a *db.Asset) string {
	target := a.URL
	if target == "" {
		target = a.Domain
	}
	if target == "" {
		target = a.IP
	}
	return fmt.Sprintf("#%d %s [%s]", a.ID, target, strings.Join(a.Technologies, ","))
}

// truncRunes 按 rune 截断（中文安全）。
func truncRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// renderWorkerSlimContext 把瘦身上下文渲染成启动消息块。原全量态势块的行为
// 引导段【逐字保留】——「发散是好事/写进 fact 交规划者」的纪律不随瘦身丢失；
// 只把「下面是整个任务当前的探索概况」改为「态势改按需取」的说明。
func renderWorkerSlimContext(rc *WorkerRoundContext) string {
	var b strings.Builder
	b.WriteString("\n\n【本轮工作情境（瘦身上下文）】：\n")
	b.WriteString("全量探索态势不再整包下发：需要看大局时显式调 graph_overview 工具（按需取，每次调用会计 meter）。本块只带本轮真正需要的内容——本意图目标、同簇相关资产摘要、近期发现、上一轮结论。用途有两个：一是知道别人已发现什么，别重复；二是让你探自己这条意图时，能联想到它和全局的关系。\n")
	b.WriteString("**发散是好事**：探本意图时尽管深想、多联想。唯一的界线是——别真的动手去执行别的意图（那是别的 worker 的事，由规划者调度）。但凡你联想到有价值的线索（跨资产的联动、疑似另一条利用链的入口、全局层面的可疑点），**务必写进 fact 交规划者**——这是你重要的产出，不是可有可无。宁可多报一条让规划者判断，也别自己咽下去。\n")
	if rc == nil {
		return b.String()
	}
	if rc.IntentGoal != "" {
		b.WriteString("\n本意图目标：" + rc.IntentGoal + "\n")
	}
	if len(rc.RelevantAssets) > 0 {
		b.WriteString("\n同簇相关资产（联想面，非操作授权）：\n")
		for _, s := range rc.RelevantAssets {
			b.WriteString("- " + s + "\n")
		}
	}
	if len(rc.PriorFindings) > 0 {
		b.WriteString("\n近期发现（避免重复上报）：\n")
		for _, s := range rc.PriorFindings {
			b.WriteString("- " + s + "\n")
		}
	}
	if rc.LastConclusion != "" {
		b.WriteString("\n上一轮结论：" + rc.LastConclusion + "\n")
	}
	return b.String()
}
