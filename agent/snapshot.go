package agent

// 上下文快照（H-12，0.15.209）—— agent 侧构造与脱敏。
//
// 职责切分（差异登记于台账）：骨架把「写前过敏感判定」放在 db 层，但 db 不能
// import agent（环）——脱敏因此在调用侧（本文件，复用 sensitive_result.go 的
// isSensitiveResultTool 名单），db 层是纯存储。
//
// 用量水位口径：llm_usage 表无会话维度（task_id/exploration_id/worker），会话级
// 水位改从 transcript 记录的 Usage 聚合（更精确）；任务侧预算仍走 H-05 的
// llm_usage 口径，两者不混用。

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// SanitizeMessages 过敏感判定：命中敏感工具名单（isSensitiveResultTool）的工具
// 结果段不入快照——内容替换为占位符（redacted+reason+tool 可溯）。孤立结果块
// （对不上 tool_use 名）保守不动，不误伤。
func SanitizeMessages(msgs []llm.Message) []llm.Message {
	names := map[string]string{} // tool_use id -> tool name
	for i := range msgs {
		if msgs[i].Role != llm.RoleAssistant {
			continue
		}
		for _, b := range msgs[i].Content {
			if b.Type == llm.BlockToolUse && b.ID != "" {
				names[b.ID] = b.Name
			}
		}
	}
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if len(out[i].Content) == 0 {
			continue
		}
		for j, b := range out[i].Content {
			if b.Type != llm.BlockToolResult {
				continue
			}
			name := names[b.ToolUseID]
			if name == "" || !isSensitiveResultTool(name) {
				continue
			}
			placeholder, _ := json.Marshal(map[string]any{
				"redacted": true,
				"reason":   "sensitive_tool_output",
				"tool":     name,
			})
			// 保持 tool_result 块形态（ToolUseID 配对语义不破，API 重放合法），
			// 只把内容换成占位符。
			out[i].Content[j] = llm.ContentBlock{
				Type:      llm.BlockToolResult,
				ToolUseID: b.ToolUseID,
				Content:   []llm.ContentBlock{llm.TextBlock(string(placeholder))},
			}
		}
	}
	return out
}

// SaveMessagesSnapshot 从内存消息构造并写快照（pre_compact 用：压缩前在手的
// 原始 msgs 即权威状态）。kind=auto 写后顺带 Prune。
func SaveMessagesSnapshot(pg *db.DB, sessionID, name, kind, createdBy string, msgs []llm.Message, unlock []string) (int64, error) {
	if pg == nil {
		return 0, fmt.Errorf("db 为空")
	}
	clean := SanitizeMessages(msgs)
	b, err := json.Marshal(clean)
	if err != nil {
		return 0, fmt.Errorf("快照消息序列化失败: %w", err)
	}
	id, err := pg.SaveContextSnapshot(&db.ContextSnapshot{
		SessionID:     sessionID,
		Name:          name,
		Kind:          kind,
		Messages:      b,
		UnlockedTools: unlock,
		CreatedBy:     createdBy,
	})
	if err != nil {
		return 0, err
	}
	if kind == "auto" {
		_ = pg.PruneAutoSnapshots(sessionID) // 清理失败不拦主路径（下一次再删）
	}
	return id, nil
}

// SaveTranscriptSnapshot 从 transcript 落盘历史构造并写快照（manual/pre_promote
// 用：落盘主链即会话权威状态）；usage 水位从记录的 Usage 聚合。
func SaveTranscriptSnapshot(pg *db.DB, tx *transcript.Store, sessionID, name, kind, createdBy string, unlock []string) (int64, error) {
	if tx == nil {
		return 0, fmt.Errorf("transcript 为空")
	}
	recs, err := tx.Load(tx.MainPath(sessionID))
	if err != nil {
		return 0, fmt.Errorf("读会话历史失败: %w", err)
	}
	msgs := make([]llm.Message, 0, len(recs))
	var usage int64
	for _, r := range recs {
		if r.IsSidechain || r.Type != "message" || r.Message == nil {
			continue
		}
		msgs = append(msgs, *r.Message)
		if r.Usage != nil {
			usage += int64(r.Usage.InputTokens) + int64(r.Usage.OutputTokens)
		}
	}
	if name == "" {
		name = kind + "-" + time.Now().UTC().Format("20060102-150405")
	}
	clean := SanitizeMessages(msgs)
	b, err := json.Marshal(clean)
	if err != nil {
		return 0, fmt.Errorf("快照消息序列化失败: %w", err)
	}
	return pg.SaveContextSnapshot(&db.ContextSnapshot{
		SessionID:     sessionID,
		Name:          name,
		Kind:          kind,
		Messages:      b,
		UnlockedTools: unlock,
		UsageTokens:   usage,
		CreatedBy:     createdBy,
	})
}
