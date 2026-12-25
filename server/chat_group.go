package server

import (
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 群聊数据层的共享接线与会话→任务身份解析。
// 任务大厅的 9 条 HTTP 写/读面已弃用（前端 task-hall/ 已删），其 handler 与
// 状态机常量已移除；会话身份解析与群信箱接线仍被总控/SoD 链路使用。

// WireGroupMailbox 把群消息箱句柄接到 agent 侧：群成员会话每轮收取未读群消息。
//
// 装配处调一次即可（ChatAgent 的构造处）。不调不影响其它功能，只是群消息不会被收取。
func WireGroupMailbox(pg *db.DB) { agent.DefaultGroupMailbox = pg }

// hallTaskForConversation 反查一个会话作为群成员所绑定的任务（v0.11.2）：
// conv → chat_group_members → chat_groups → tasks。查不到（独立聊天/无绑定）⇒ ok=false。
// agent_key='auto' 的 hall 会话同样命中（它是 dispatcher 成员）。
func (s *Server) hallTaskForConversation(convID int64) (taskID, expID int64, ok bool) {
	if s.m == nil || s.m.pg == nil {
		return 0, 0, false
	}
	err := s.m.pg.QueryRow(`
SELECT g.task_id, t.exploration_id
FROM chat_group_members m
JOIN chat_groups g ON g.id = m.group_id
JOIN tasks t ON t.id = g.task_id AND t.deleted_at IS NULL
WHERE m.conversation_id = $1
ORDER BY m.group_id DESC LIMIT 1`, convID).Scan(&taskID, &expID)
	return taskID, expID, err == nil && taskID > 0
}

// sessionBoundTaskForConversation 反查会话绑定的任务（上下文绑定面，0.17.84）：
// conv → conversations.session_id → sessions.task_id。任务大厅路径（hallTaskFor-
// Conversation）不中时的第二级回落——总控/群聊会话绑了任务但唤醒 turn 拿不到
// 任务身份（「缺少任务上下文」报错链）即此缺口。查不到（纯独立聊天/未绑定）⇒ ok=false。
func (s *Server) sessionBoundTaskForConversation(convID int64) (taskID, expID int64, ok bool) {
	if s.m == nil || s.m.pg == nil {
		return 0, 0, false
	}
	err := s.m.pg.QueryRow(`
SELECT s.task_id, t.exploration_id
FROM conversations c
JOIN sessions s ON s.id = c.session_id
JOIN tasks t ON t.id = s.task_id AND t.deleted_at IS NULL
WHERE c.id = $1 AND s.task_id IS NOT NULL
LIMIT 1`, convID).Scan(&taskID, &expID)
	return taskID, expID, err == nil && taskID > 0
}

// resolveConversationTaskIdentity 是会话→任务身份的唯一解析入口（TASKCTX-1）：
// conversations.task_id（建会话时写下的直接身份）优先，查不到再按历史顺序回落
// 任务大厅群成员绑定 > 会话绑定（sessions.task_id）。三路都不中（独立聊天）⇒
// ok=false，行为与旧的两级回落一致。
//
// 已知限制：本解析器只补「任务身份」，不改变工具闸门的政策判定——例如 retester
// 的空 TargetHint 仍可能被 out_of_scope / normalizer_unavailable 拒；那是政策面，
// 另卡评估，本卡不偷做。
func (s *Server) resolveConversationTaskIdentity(convID int64) (taskID, expID int64, ok bool) {
	if s == nil || s.m == nil || s.m.pg == nil || convID <= 0 {
		return 0, 0, false
	}
	// 1) 直接身份：conversations.task_id（复测会话、触发运行等在创建时写入）。
	if id, found, err := s.m.pg.ResolveConversationTask(convID); err != nil {
		log.Printf("[chat] conv %d 读直接任务身份失败，继续走历史回落: %v", convID, err)
	} else if found {
		var exp int64
		if err := s.m.pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&exp); err == nil {
			return id, exp, true
		}
	}
	// 2/3) 历史回落：大厅群成员 > 会话绑定（顺序保持不变）。
	if taskID, expID, ok := s.hallTaskForConversation(convID); ok {
		return taskID, expID, true
	}
	return s.sessionBoundTaskForConversation(convID)
}
