package agent

// chat lane 的偏锋触发词闸门辅助（EDGE E6，合并施工）。
//
// 这里只有两件机械事：工具前置与审计落账。词表、两级判定、注入文案都在
// internal/edge（代码常量可单测）；chat.go 的 Chat() 只调 edge.Scan。

import (
	"encoding/json"
	"log"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/edge"
)

// promoteEdgeTools 按 arch/1.4 三段式上下文固化纪律，把核心工具集按名称字典序
// 稳定序列化（不再按本轮消息把 edge_* 前置重排）。edge_* 工具仍在集合内，只是
// 与其它核心工具同受字典序约束——工具数组顺序固定，OpenAI tools 块前缀缓存不被
// 逐轮消息打掉；deferred 名单块进缓存前缀的既有 cache 友好点不动。
func promoteEdgeTools(tools []actool.CoreTool) []actool.CoreTool {
	return canonicalCoreTools(tools)
}

// auditTriggerGate 把闸门命中落审计链（四要素：词/级/agent/时间——随后调了
// 哪个工具由 agent 自选，活动流里有完整工具调用记录可对账）。
// 审计失败只记日志：闸门是提示层机制，不因审计抖动阻塞对话。
func (c *ChatAgent) auditTriggerGate(agentKey string, hit *edge.TriggerHit) {
	if c.memoryDB == nil {
		return
	}
	level := "soft"
	if hit.Hard {
		level = "hard"
	}
	payload, _ := json.Marshal(map[string]string{"word": hit.Word, "level": level})
	if _, err := c.memoryDB.AppendAuditEvent(db.AuditEvent{
		Actor:    agentKey,
		ToolName: "edge-trigger-gate",
		Action:   "edge.trigger_scan",
		Reason:   "用户消息命中偏锋触发词（" + level + "）",
		Payload:  payload,
		Source:   "edge-trigger-gate",
	}); err != nil {
		log.Printf("[edge] 触发闸门审计写入失败（忽略）: %v", err)
	}
}
