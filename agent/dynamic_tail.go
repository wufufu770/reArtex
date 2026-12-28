package agent

// arch/1.4 三段式上下文的动态尾块（boundary 之后，绝不进缓存前缀）。
//
// 稳定段：chatStable + SkillCheatSheet（1 行/技能速查表，会话内不变）+ deferred 名单块；
// 动态段：当前时间 / per-intent runDir / 意图与资产 / 群消息与共享读线；
// 动态尾块：每轮重算且不得污染前缀缓存的内容——
//   - skills/kb Top-3 命中正文（过匹配分阈值才非空；速查表仍留稳定段）；
//   - 1.5 槽位：PinnedConstraints / 剩余预算 / 当轮 search_tools 临时 Schema。
//
// 本任务只接通槽位与 skills/kb Top-3，不实现 PinnedConstraints 本身（属 1.5）。

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/Autumn-27/artex/db"
)

const (
	// SkillHitMinScore 复用策略检索的相关性阈值范式（db.StrategyMinRelevance）：
	// 命中正文只有评分 ≥ 阈值才进动态尾块，未过阈值为空串。
	SkillHitMinScore = db.StrategyMinRelevance
	// SkillTopHitsMax 每轮至多注入 3 条命中正文。
	SkillTopHitsMax = 3
	// 以下块头同时登记进 prefixVolatileMarkers 作断点泄漏探针：
	// 这些动态尾块段一旦进入稳定前缀即触发只告警不改请求的泄漏检测。
	skillTopHitsMarker      = "【skills/kb Top-3 命中正文】"
	pinnedConstraintsMarker = "【PinnedConstraints】"
	remainingBudgetMarker   = "【剩余预算】"
	searchToolsSchemaMarker = "【search_tools 临时 Schema】"
)

// SkillHit 是一条 skills/kb 命中候选（Name 稳定标识；Score 匹配分；Body 命中正文）。
type SkillHit struct {
	Name  string
	Score float64
	Body  string
}

// SelectSkillTopHits 过滤未过阈值/空正文候选，按分数降序（同分按名称字典序）
// 取前 topN 条。纯函数、确定性；未过阈值返回空切片。
func SelectSkillTopHits(hits []SkillHit, minScore float64, topN int) []SkillHit {
	if topN <= 0 {
		return nil
	}
	kept := make([]SkillHit, 0, len(hits))
	for _, h := range hits {
		if strings.TrimSpace(h.Name) == "" || strings.TrimSpace(h.Body) == "" || h.Score < minScore {
			continue
		}
		kept = append(kept, h)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].Score != kept[j].Score {
			return kept[i].Score > kept[j].Score
		}
		return kept[i].Name < kept[j].Name
	})
	if len(kept) > topN {
		kept = kept[:topN]
	}
	return kept
}

// BuildSkillTopHits 把过阈值的 Top-3 命中正文渲染成动态尾块段；无命中返回空串。
func BuildSkillTopHits(hits []SkillHit) string {
	selected := SelectSkillTopHits(hits, SkillHitMinScore, SkillTopHitsMax)
	if len(selected) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s（按需参考，逐轮变化，不进缓存前缀）\n", skillTopHitsMarker)
	for _, h := range selected {
		fmt.Fprintf(&b, "- %s：\n%s\n", h.Name, strings.TrimSpace(h.Body))
	}
	return b.String()
}

// SkillTopHitsProvider 由宿主按当轮输入提供 skills/kb 命中候选；nil = 不注入命中正文
// （静态速查表仍照常留在稳定段）。候选正文经 SkillHitMinScore 与 Top-3 截断后才落尾块。
var SkillTopHitsProvider func(ctx context.Context, agentKey, query string) []SkillHit

// SkillTopHitsFor 计算当轮应注入动态尾块的 skills/kb Top-3 命中正文。
func SkillTopHitsFor(ctx context.Context, agentKey, query string) string {
	if SkillTopHitsProvider == nil || strings.TrimSpace(query) == "" {
		return ""
	}
	return BuildSkillTopHits(SkillTopHitsProvider(ctx, agentKey, query))
}

// DynamicTail 是三段式上下文的动态尾块槽位集合。所有字段只在缓存断点之后渲染。
type DynamicTail struct {
	SkillTopHits      string // skills/kb Top-3 命中正文（1.4）
	PinnedConstraints string // 1.5 槽位：钉死约束（本任务不实现其构造）
	RemainingBudget   string // 1.5 槽位：剩余预算
	SearchToolsSchema string // 1.5 槽位：当轮 search_tools 临时 Schema
}

// NewDynamicTail 创建空的动态尾块（1.5 接线入口）。
func NewDynamicTail() *DynamicTail { return &DynamicTail{} }

// Segments 按固定顺序返回非空尾块段（槽位顺序即上下文顺序，确定性）。
// 1.5 槽位带稳定块头，便于断点泄漏探针识别；skills/kb 命中正文自带块头。
func (t *DynamicTail) Segments() []string {
	if t == nil {
		return nil
	}
	parts := []struct{ marker, body string }{
		{"", t.SkillTopHits},
		{pinnedConstraintsMarker, t.PinnedConstraints},
		{remainingBudgetMarker, t.RemainingBudget},
		{searchToolsSchemaMarker, t.SearchToolsSchema},
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p.body) == "" {
			continue
		}
		body := p.body
		if p.marker != "" {
			body = p.marker + "\n" + strings.TrimSpace(body)
		}
		out = append(out, body)
	}
	return out
}

// DynamicTailEnrich 是宿主侧 1.5 接线 hook：每轮填写 PinnedConstraints /
// RemainingBudget / SearchToolsSchema 槽位；nil = 槽位空（本任务不实现 1.5）。
var DynamicTailEnrich func(ctx context.Context, agentKey string, tail *DynamicTail)

// newDynamicTailFor 组装当轮动态尾块：skills/kb Top-3 命中正文 + 1.5 槽位 hook。
func newDynamicTailFor(ctx context.Context, agentKey, query string) *DynamicTail {
	tail := NewDynamicTail()
	tail.SkillTopHits = SkillTopHitsFor(ctx, agentKey, query)
	if DynamicTailEnrich != nil {
		DynamicTailEnrich(ctx, agentKey, tail)
	}
	return tail
}
