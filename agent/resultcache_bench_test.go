package agent

import (
	"encoding/json"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// resultcache 性能基线（优化#12）：缓存壳包在每个只读工具调用外层，键计算
// （SHA-256 + canonical JSON）与写前秘密扫描都在热路径上。基线覆盖分类判定、
// 秘密扫描（干净/命中两条）、键计算、get/put 往返。
//
// 纪律：同 loopguard —— 只给对比基准，不内置阈值断言。

func BenchmarkClassifyResultCache(b *testing.B) {
	b.ReportAllocs()
	tools := []string{"list_goals", "node_detail", "strategy_get", "desktop_screenshot", "expand_digest"}
	for i := 0; i < b.N; i++ {
		_ = classifyResultCache(tools[i%len(tools)])
	}
}

var (
	resultCacheCleanOutput  = []byte(`[{"type":"text","text":"目标 #12：/api/v1/items 存在未授权读取（已复现 3 次）"}`)
	resultCacheSecretOutput = []byte(`[{"type":"text","text":"AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE 已写入配置"}`)
)

func BenchmarkResultCacheOutputHasSecretClean(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(resultCacheCleanOutput)))
	for i := 0; i < b.N; i++ {
		_ = resultCacheOutputHasSecret(resultCacheCleanOutput)
	}
}

func BenchmarkResultCacheOutputHasSecretHit(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(resultCacheSecretOutput)))
	for i := 0; i < b.N; i++ {
		_ = resultCacheOutputHasSecret(resultCacheSecretOutput)
	}
}

func BenchmarkResultCacheKey(b *testing.B) {
	b.ReportAllocs()
	c := NewResultCache()
	id := resultCacheIdentity{TaskID: 42, AgentKey: "worker"}
	args := json.RawMessage(`{"kind":"goal","limit":50}`)
	for i := 0; i < b.N; i++ {
		_ = c.key("list_goals", id, args)
	}
}

// BenchmarkResultCacheGetPut 量一次「写 + 读」的完整往返（含 JSON 编解码与
// 秘密扫描）。缓存每 128 轮重建一次，避免 512 条上限把后半段量成纯 miss。
func BenchmarkResultCacheGetPut(b *testing.B) {
	b.ReportAllocs()
	id := resultCacheIdentity{TaskID: 7, AgentKey: "worker"}
	args := json.RawMessage(`{"kind":"goal","limit":50}`)
	res := actool.Text("目标 #12：/api/v1/items 存在未授权读取")
	var c *ResultCache
	for i := 0; i < b.N; i++ {
		if i%128 == 0 {
			c = NewResultCache()
		}
		c.put("list_goals", id, args, res)
		_, _, _ = c.get("list_goals", id, args)
	}
}
