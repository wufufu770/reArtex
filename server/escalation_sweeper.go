package server

// 升级提议有效期届满扫描（G5-A，0.18.78）。
//
// 缺口：single_loop='on' 会话里 agent 只能写 pending 升级提议，人工批准才建任务
// （db/escalation.go）。pending 提议此前没有有效期、也没有超时通知：人工不操作
// 就永远挂在待审队列里淹没真提议，发起方 agent 也收不到「升级没人处理」的回执。
// 本文件把「有效期届满 → 通知」接成随 Server 生命周期启停的后台循环（照
// server/delete_approval_sweeper.go 的既有形态：启动 go 起一次、ticker 驱动、
// ctx.Done() 退出、失败只记日志等下一轮）。
//
// 纪律：过期**只通知，不改裁决语义**——提议仍是 pending，人工仍可批准/驳回；
// 只对「本次标记成功」的行通知（db.ClaimExpiredEscalationProposals 原子 RETURNING），
// 重复扫描不重复通知。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	// escalationExpirySweepInterval 是扫描周期：60 秒。默认有效期 24 小时
	// （db.EscalationProposalTTL），超时通知对时效要求不苛刻，但要尽快让发起方
	// 知道「升级无人处理」；60 秒意味着超时最迟约 1 分钟内落到审计链并播报，
	// 同时避免对提议表做无谓的高频扫描。
	escalationExpirySweepInterval = 60 * time.Second

	// escalationExpirySweepBatch 是单轮水位：最多处理 200 行（与台账读面
	// LIMIT 100/200 同量级）。一轮超 200 说明积压异常，剩余留给下一轮，避免
	// 单条 UPDATE 长时间持锁阻塞人工裁决路径。
	escalationExpirySweepBatch = 200
)

// RunEscalationExpirySweeper 是升级提议过期扫描主循环（Server 启动时 go 起一次，
// 生命周期跟随 s.ctx）。数据库未装配或 ctx 为空时如实记日志后返回——不 panic、
// 不忙等。
func (s *Server) RunEscalationExpirySweeper(ctx context.Context) {
	if s == nil || s.m == nil || s.m.pg == nil {
		log.Printf("[escalation-expiry] 过期扫描未启动：数据库未装配")
		return
	}
	if ctx == nil {
		log.Printf("[escalation-expiry] 过期扫描未启动：上下文为空")
		return
	}
	ticker := time.NewTicker(escalationExpirySweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.sweepExpiredEscalationProposals(ctx)
	}
}

// sweepExpiredEscalationProposals 跑一轮扫描：原子标记「已过期且未通知」的
// pending 提议，并只对**本轮标记成功**的行落审计 + 播报（重复扫描不重复通知）。
// DB 出错只记日志等下一轮——不吞错、不 panic、不忙等。
func (s *Server) sweepExpiredEscalationProposals(ctx context.Context) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	pg := s.m.pg
	rows, err := pg.ClaimExpiredEscalationProposals(ctx, time.Now(), escalationExpirySweepBatch)
	if err != nil {
		log.Printf("[escalation-expiry] 过期扫描失败（下轮重试）: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	log.Printf("[escalation-expiry] 过期扫描标记 %d 张待审提议", len(rows))
	for _, row := range rows {
		s.announceEscalationExpired(pg, row, "sweep")
	}
}

// announceEscalationExpired 对一条**本次标记成功**的过期提议落审计链，并尝试
// 播报到提议挂靠任务的会话镜像（Agent 面；任务不在册只留审计，同删除审批过期
// 同款纪律）。审计写失败只记日志，不回滚标记（否则会重复通知）。
func (s *Server) announceEscalationExpired(pg *db.DB, p *db.TaskEscalationProposal, trigger string) {
	if p == nil {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"proposal_id": p.ID,
		"task_ref":    p.TaskRef,
		"expires_at":  p.ExpiresAt,
		"trigger":     trigger,
	})
	if pg != nil {
		if _, err := pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "system",
			ToolName: "task_escalation",
			Action:   "task_escalation.expired",
			Reason:   "升级提议有效期届满（无人裁决，提议仍待审）",
			Payload:  b,
		}); err != nil {
			log.Printf("[escalation-expiry] 过期审计写失败（不回滚标记）: %v", err)
		}
	}
	if s == nil || s.m == nil || s.engine == nil || p.TaskRef == "" {
		return
	}
	t, ok := s.m.Task(p.TaskRef)
	if !ok || t == nil {
		return // 任务不在册（已删除）：会话镜像无从播报，审计链已留痕
	}
	// 措辞必须与「被拒绝」区分，且不得暗示提议已作废/不可再批：这是「无人裁决、
	// 超时未处理」的通知，提议仍为 pending，人工仍可批准/驳回。
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("TASK_ESCALATION_EXPIRED：升级提议 #%d（%s）超过有效期仍无人裁决——这是超时未处理通知，不是被拒绝，也不是作废；提议仍待审，人工仍可批准或驳回。如仍需升级，请重新发起提议或提示人工处理。", p.ID, p.Title)})
}
