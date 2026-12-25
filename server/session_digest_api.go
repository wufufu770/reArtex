package server

import (
	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 会话共享上下文的装配接线。
// 会话摘要/折叠时间线/共享授予的 7 条 HTTP 路由未接线且零前端引用，已连同
// RegisterSessionDigestRoutes 与专属 handler 一并移除；数据层能力仍保留。

// WireSessionContext 把数据层接成 agent 侧的共享上下文来源。
//
// 装配期调一次即可（与 agent/group_mailbox.go 的 WireGroupMailbox 同款纪律）。
func WireSessionContext(pg *db.DB) {
	if pg == nil {
		return
	}
	agent.DefaultSessionContextProvider = pg
}
