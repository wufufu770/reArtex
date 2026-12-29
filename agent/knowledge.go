package agent

// G-04 知识缓存——agent 侧薄封装：把「查—存—失效」套在知识检索实现前面，
// 不改各检索实现（卡面口径：缓存层只做查存失效，不做排序/打分）。scope 值
// 见 db.KnowledgeScope* 常量；TTL 默认 30 分钟（db.KnowledgeCacheTTLDefault）。
//
// 安全口径（卡面第 4 点）：检索结果在写入缓存前过敏感复核——命中敏感标记的
// 结果不入缓存（knowledgeResultSensitive：默认识别 sensitive_result.go 的元
// 信息化标记 + KnowledgeSearchScreen 钩子）；缓存命中同样复核，命中即弃并删
// 键——「不出缓存」。
//
// 接入点（现状核对结论，卡面「统一入口需核实」的答案）：
//   - amber 记忆检索 → agent.SearchMemory（平台 PG 记忆混合检索的唯一入口，
//     本包在 SearchMemory 内接入缓存；外部 Amber 服务的检索工具 H-02 才接）；
//   - strategy 检索 → agent/strategy_tools.go strategySearchResult（工具层内接）；
//   - kb（arch/2.5）→ SkillKnowledgeRetriever：可见 skills + active 策略摘要的
//     确定性检索/打分，过阈值 Top-3 正文只进动态尾块（速查表仍在稳定段）；
//   - legacy → scope 常量预留。
//
// 打分/排序在检索层（SkillKnowledgeRetriever）完成，cachedKnowledgeRetrieve
// 本身仍只做查—存—失效，绝不排序/打分。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/skill"
)

// knowledgeSensitiveMarker 是 sensitive_result.go 元信息化壳的稳定前缀：
// 检索结果里出现它意味着源头含敏感工具输出（截图/剪贴板/通知正文），这类
// 结果宁可不缓存（miss 重检索），也不落进跨会话长存的存储。
const knowledgeSensitiveMarker = "[敏感输出已元信息化]"

// KnowledgeSearchScreen 若被设置，对将要入缓存的检索结果做额外敏感判定：
// 返回 true = 不入缓存。server 侧可接自己的敏感内容策略；nil = 只用默认
// 元信息化标记判定。
var KnowledgeSearchScreen func(scope, result string) bool

// knowledgeResultSensitive 复核一条检索结果是否敏感（不入缓存/不出缓存）。
func knowledgeResultSensitive(scope, result string) bool {
	if strings.Contains(result, knowledgeSensitiveMarker) {
		return true
	}
	if KnowledgeSearchScreen != nil {
		return KnowledgeSearchScreen(scope, result)
	}
	return false
}

// knowledgeCacheTTL 按知识库可配的 TTL：默认 30 分钟（卡面「按知识库可配」
// 的落地形态 = 本函数即唯一 TTL 语义源，后续按需加配置通道）。
func knowledgeCacheTTL(scope string) time.Duration {
	return db.KnowledgeCacheTTLDefault
}

// cachedKnowledgeRetrieve 是知识检索的缓存前置：
//  1. 算确定性键（scope + 归一化 query + topK + filters）→ 查缓存；
//  2. 命中且不敏感 → 直接返回缓存结果（检索层不被调用）；
//  3. 命中但敏感 → 删键当 miss（不出缓存）；
//  4. miss → retrieve() 真检索 → 敏感复核通过才入缓存。
//
// 缓存是纯优化层：任何缓存层错误都不打断检索（降级为直查并记日志）。
// 返回值 hit 供观测/测试（卡面验收 #1「检索层未被调用」）。
func cachedKnowledgeRetrieve(pg *db.DB, scope, query string, topK int, filters map[string]string, retrieve func() (string, error)) (result string, hit bool, err error) {
	return cachedKnowledgeRetrieveTTL(pg, scope, query, topK, filters, knowledgeCacheTTL(scope), retrieve)
}

// cachedKnowledgeRetrieveTTL 是带可覆盖 TTL 的缓存前置（默认走 knowledgeCacheTTL）。
func cachedKnowledgeRetrieveTTL(pg *db.DB, scope, query string, topK int, filters map[string]string, ttl time.Duration, retrieve func() (string, error)) (result string, hit bool, err error) {
	if pg == nil || strings.TrimSpace(query) == "" {
		// 没有句柄或空查询：不过缓存（空查询会把所有空查询挤在同一键上）。
		out, rerr := retrieve()
		return out, false, rerr
	}
	key := db.KnowledgeCacheKey(scope, query, topK, filters)
	if e, gerr := pg.KnowledgeCacheGet(key); gerr != nil {
		log.Printf("[knowledge-cache] %s 读缓存失败（降级直查）: %v", scope, gerr)
	} else if e != nil {
		// Put 侧存的是 JSON 字符串字面量（quoteJSONString），读侧解回原文；
		// 异常形态的历史行按原样返回（不炸读路径）。
		out := string(e.Result)
		var s string
		if jerr := json.Unmarshal(e.Result, &s); jerr == nil {
			out = s
		}
		if knowledgeResultSensitive(scope, out) {
			// 命中敏感：删键弃用，按 miss 走真检索。
			if _, derr := pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, key); derr != nil {
				log.Printf("[knowledge-cache] 敏感命中删键失败（按 miss 继续）: %v", derr)
			}
		} else {
			return out, true, nil
		}
	}
	out, rerr := retrieve()
	if rerr != nil {
		return "", false, rerr
	}
	if !knowledgeResultSensitive(scope, out) {
		if perr := pg.KnowledgeCachePut(key, scope, quoteJSONString(out), ttl); perr != nil {
			log.Printf("[knowledge-cache] %s 写缓存失败（忽略）: %v", scope, perr)
		}
	}
	return out, false, nil
}

// quoteJSONString 把检索结果包成 JSON 字符串字面量存进 knowledge_cache.result
// （JSONB 列）。检索结果是渲染后的纯文本（SearchMemory 的行式输出 / 工具层
// 的 JSON 输出），包一层既保结构又免二次编码歧义；json.Marshal 对 string 的
// 转义是确定性的，读侧原样解回。
func quoteJSONString(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		// string 的 Marshal 不可能失败；守一道免得恐慌路径。
		return json.RawMessage(`""`)
	}
	return b
}

// ---------- arch/2.5 skills/kb 匹配分检索（确定性 + 租户隔离缓存） ----------
//
// 决策③：速查表仍在稳定段（agent/assembly.go:26、agent/skillcheatsheet.go:37
// 零改动），这里只提供 Top-3 命中正文，由 newDynamicTailFor 放进动态尾块。
// 打分与排序在检索层完成，缓存前置只做查—存—失效；缓存键带租户维度
// （db.KnowledgeTenantCacheKey），并复用 KnowledgeSearchScreen 敏感复核。

// skillHitBodyMaxChars 是单条命中正文的注入/缓存上限（不缓存原始全文大块）。
const skillHitBodyMaxChars = 600

// SkillCorpusDocument 是一条可检索的 skills/kb 文档（Name 稳定标识，Body 命中正文）。
type SkillCorpusDocument struct {
	Name    string
	Title   string
	Summary string
	Body    string
}

// SkillCorpusLoader 按 agentKey 提供可见 skills/kb 文档；nil 或空集合 = 无命中。
type SkillCorpusLoader func(ctx context.Context, agentKey string) []SkillCorpusDocument

// SkillKnowledgeRetriever 把确定性检索/打分接到 knowledge_cache 前面。
type SkillKnowledgeRetriever struct {
	PG     *db.DB
	Loader SkillCorpusLoader
	// TTL 覆盖（<=0 时用 knowledgeCacheTTL(db.KnowledgeScopeKB)）。
	TTL time.Duration
}

// NewSkillKnowledgeRetriever 构造 skills/kb 命中检索器。
func NewSkillKnowledgeRetriever(pg *db.DB, loader SkillCorpusLoader) *SkillKnowledgeRetriever {
	return &SkillKnowledgeRetriever{PG: pg, Loader: loader}
}

// TopHits 返回过 SkillHitMinScore（= db.StrategyMinRelevance）的 Top-3 命中。
// 任何租户解析失败 / 缓存异常都按 fail-closed 返回空（不注入、不跨租户复用）。
func (r *SkillKnowledgeRetriever) TopHits(ctx context.Context, agentKey, query string) []SkillHit {
	if r == nil || r.PG == nil || r.Loader == nil || strings.TrimSpace(query) == "" {
		return nil
	}
	agentKey = strings.TrimSpace(agentKey)
	tenant := db.KnowledgeTenant{
		TaskID:   RunInfoFrom(ctx).TaskID,
		AgentKey: agentKey,
	}
	if tenant.TaskID > 0 {
		companies, err := r.PG.TaskCompanyIDs(tenant.TaskID)
		if err != nil {
			log.Printf("[knowledge-cache] kb 租户解析失败（不注入）: %v", err)
			return nil
		}
		tenant.CompanyIDs = companies
	}
	ttl := r.TTL
	if ttl <= 0 {
		ttl = knowledgeCacheTTL(db.KnowledgeScopeKB)
	}
	filters := db.KnowledgeTenantFilters(tenant, map[string]string{
		"min_score": strconv.FormatFloat(SkillHitMinScore, 'f', -1, 64),
	})
	payload, _, err := cachedKnowledgeRetrieveTTL(r.PG, db.KnowledgeScopeKB, query, SkillTopHitsMax, filters, ttl, func() (string, error) {
		hits := make([]SkillHit, 0, 8)
		for _, doc := range r.Loader(ctx, agentKey) {
			if strings.TrimSpace(doc.Name) == "" || strings.TrimSpace(doc.Body) == "" {
				continue
			}
			score := SkillMatchScore(query, doc)
			if score < SkillHitMinScore {
				continue
			}
			hits = append(hits, SkillHit{
				Name:  doc.Name,
				Score: score,
				Body:  skillClipRunes(strings.TrimSpace(doc.Body), skillHitBodyMaxChars),
			})
		}
		selected := SelectSkillTopHits(hits, SkillHitMinScore, SkillTopHitsMax)
		b, err := json.Marshal(selected)
		if err != nil {
			return "", err
		}
		return string(b), nil
	})
	if err != nil || strings.TrimSpace(payload) == "" {
		return nil
	}
	var hits []SkillHit
	if err := json.Unmarshal([]byte(payload), &hits); err != nil {
		return nil // 坏缓存形态 fail-closed：不注入
	}
	// 出缓存再过一次阈值与 Top-3（纵深防御，缓存行不得绕过准入判定）。
	return SelectSkillTopHits(hits, SkillHitMinScore, SkillTopHitsMax)
}

// SkillMatchScore 是确定性的字符 bigram Jaccard 匹配分（0..1，与 db 策略字面路径同口径）。
// 中文与 ASCII 均适用，不调模型；阈值复用 SkillHitMinScore = db.StrategyMinRelevance。
func SkillMatchScore(query string, doc SkillCorpusDocument) float64 {
	nq := skillNormalizeText(query)
	candidate := skillNormalizeText(doc.Name + " " + doc.Title + " " + doc.Summary)
	return skillBigramJaccard(nq, candidate)
}

func skillNormalizeText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func skillBigramJaccard(a, b string) float64 {
	sa := skillBigramSet(a)
	sb := skillBigramSet(b)
	if len(sa) == 0 || len(sb) == 0 {
		return 0
	}
	inter := 0
	for g := range sa {
		if _, ok := sb[g]; ok {
			inter++
		}
	}
	union := len(sa) + len(sb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func skillBigramSet(text string) map[string]struct{} {
	runes := []rune(text)
	seen := make(map[string]struct{}, max(0, len(runes)-1))
	for i := 0; i+1 < len(runes); i++ {
		seen[string(runes[i:i+2])] = struct{}{}
	}
	return seen
}

func skillClipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// LoadVisibleSkillCorpus 从 PG 可见性表与 skillDir 组装 agentKey 可见的 skills/kb 语料：
//   - skills：按 db.AgentSkillNames（目录名）过滤 skill.LoadDir 的解析结果；
//     命中正文取 SKILL.md 指令正文，摘要取 trigger_intent/Description；
//   - kb：任务上下文内纳入 db.SearchActiveStrategies 的 active 策略摘要
//     （只带摘要、不带 steps —— 与策略检索面同一反模式 8 纪律）。
//
// 读失败一律 fail-closed（空语料），不把不可见或过期内容带进上下文。
func LoadVisibleSkillCorpus(pg *db.DB, skillDir string) SkillCorpusLoader {
	return func(ctx context.Context, agentKey string) []SkillCorpusDocument {
		if pg == nil || strings.TrimSpace(agentKey) == "" {
			return nil
		}
		a, err := pg.GetAgentByKey(agentKey)
		if err != nil || a == nil {
			return nil
		}
		names, err := pg.AgentSkillNames(a.ID)
		if err != nil {
			return nil
		}
		visible := make(map[string]bool, len(names))
		for _, n := range names {
			if n = strings.TrimSpace(n); n != "" {
				visible[n] = true
			}
		}
		docs := make([]SkillCorpusDocument, 0, len(names)+SkillTopHitsMax)
		if len(visible) > 0 {
			reg, err := skill.LoadDir(skillDir)
			if err != nil || reg == nil {
				return nil // 语料加载失败：不注入，绝不放宽可见性
			}
			for _, s := range reg.List() {
				if !visible[filepath.Base(s.Dir)] {
					continue
				}
				intent, _ := parseCheatFrontmatter(s.Dir)
				summary := intent
				if summary == "" {
					summary = s.Description
				}
				docs = append(docs, SkillCorpusDocument{
					Name:    s.Name,
					Title:   s.Name,
					Summary: summary,
					Body:    skillClipRunes(strings.TrimSpace(s.Instructions), skillHitBodyMaxChars),
				})
			}
		}
		if taskID := RunInfoFrom(ctx).TaskID; taskID > 0 {
			sig, err := pg.Assets().TaskAssetSignature(taskID)
			if err == nil {
				if matches, err := pg.SearchActiveStrategies(taskID, sig, SkillTopHitsMax, SkillHitMinScore); err == nil {
					for _, m := range matches {
						docs = append(docs, SkillCorpusDocument{
							Name:    fmt.Sprintf("strategy:%d", m.ID),
							Title:   m.Name,
							Summary: m.Summary,
							Body:    skillClipRunes(m.Summary, skillHitBodyMaxChars),
						})
					}
				}
			}
		}
		sort.Slice(docs, func(i, j int) bool { return docs[i].Name < docs[j].Name })
		return docs
	}
}
