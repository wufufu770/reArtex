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
//   - kb/legacy → 仓库当前无对应检索实现，scope 常量预留。

import (
	"encoding/json"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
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
			_, _ = pg.Exec(`DELETE FROM knowledge_cache WHERE cache_key=$1`, key)
		} else {
			return out, true, nil
		}
	}
	out, rerr := retrieve()
	if rerr != nil {
		return "", false, rerr
	}
	if !knowledgeResultSensitive(scope, out) {
		if perr := pg.KnowledgeCachePut(key, scope, quoteJSONString(out), knowledgeCacheTTL(scope)); perr != nil {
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
