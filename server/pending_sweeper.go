package server

// PENDING-REAP-1：僵尸待审审批回收扫描（owner + 心跳，见 db/intercept_reap.go）。
//
// 缺口：进程崩溃/被强杀后，HandleAsk 的 goroutine 随进程消失，intercept_pending
// 行却永远停在 pending（内网实测 95 条平均滞留 43.9h）。本文件把「回收无等待者
// 的待审审批」接成随 Server 生命周期启停的后台循环，形态照
// server/delete_approval_sweeper.go / escalation_sweeper.go：启动 go 起一次、
// ticker 驱动、ctx.Done() 退出、失败只记日志等下一轮。
//
// 纪律：
//   - 每轮先给自己的 pending 行续心跳，再清扫（自己的行永远不会被自己回收）；
//   - 只对**本轮真正翻面成功**的行落审计 + 播报（CAS 输了就没有第二条）；
//   - 结案只会是 timeout/deny，绝不置 allowed；
//   - 不改裁决语义、不 resolve 内存等待表、不唤醒任务：等待方按自己的超时/
//     取消路径收尾，看到结案详情后不会执行工具。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	// pendingSweepInterval 是扫描周期：30 秒。心跳判定窗口是 5 分钟，30 秒的
	// 续期频率给出 10 倍余量；回收时效不苛刻，不需要更密。
	pendingSweepInterval = 30 * time.Second
	// pendingSweepBatch 是单轮回收上限：一轮超 200 说明积压异常，剩余留给下一轮，
	// 避免长时间持锁阻塞人工裁决路径。
	pendingSweepBatch = 200
)

// RunPendingSweeper 是回收扫描主循环（Server 启动时 go 起一次，生命周期跟随
// s.ctx）。数据库未装配或 ctx 为空时如实记一行日志后返回——不 panic、不忙等。
//
// 首轮在进入 ticker 之前先跑一次：进程刚起来时正是回收上一进程遗留僵尸行的
// 最好时机，不必等第一个 30 秒。
func (s *Server) RunPendingSweeper(ctx context.Context) {
	if s == nil || s.m == nil || s.m.pg == nil {
		log.Printf("[pending-reap] 回收扫描未启动：数据库未装配")
		return
	}
	if ctx == nil {
		log.Printf("[pending-reap] 回收扫描未启动：上下文为空")
		return
	}
	ticker := time.NewTicker(pendingSweepInterval)
	defer ticker.Stop()
	for {
		s.sweepStalePendingIntercepts(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweepStalePendingIntercepts 跑一轮：心跳自己的行 → 选出可回收行 → 逐行 CAS
// 结案 → 对翻面成功的行落审计 + 播报。DB 出错只记日志等下一轮。
func (s *Server) sweepStalePendingIntercepts(ctx context.Context) {
	if ctx == nil || s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	pg := s.m.pg
	owner := db.PendingOwner()
	if _, err := pg.HeartbeatOwnPendingIntercepts(ctx, owner); err != nil {
		log.Printf("[pending-reap] 心跳续期失败（下轮重试）: %v", err)
	}
	ids, err := pg.ListStalePendingIDs(ctx, owner, pendingSweepBatch)
	if err != nil {
		log.Printf("[pending-reap] 扫描无等待者的待审审批失败（下轮重试）: %v", err)
		return
	}
	if len(ids) == 0 {
		return
	}
	reaped, reapErr := pg.ReapPendingIntercepts(ctx, ids)
	if reapErr != nil {
		// 部分行已翻面并返回：先照常留痕，失败的行留给下一轮。
		log.Printf("[pending-reap] 回收部分失败（已翻面的行照常留痕，其余下轮重试）: %v", reapErr)
	}
	if len(reaped) == 0 {
		return
	}
	log.Printf("[pending-reap] 回收 %d 条无等待者的待审审批", len(reaped))
	for _, row := range reaped {
		s.auditReapedPending(pg, row)
	}
	s.announceReapedPending(pg, reaped)
}

// auditReapedPending 对一条**本轮翻面成功**的行落审计链。失败只记日志，
// 不回滚结案（否则下一轮会把它当新行重复留痕）。
func (s *Server) auditReapedPending(pg *db.DB, row db.ReapedIntercept) {
	if pg == nil {
		return
	}
	// 缺省字段如实留 null（不编造 0/空串）：audit 是给人回溯的记录。
	var taskID, convID any
	if row.TaskID != "" {
		taskID = row.TaskID
	}
	if row.ConversationID != 0 {
		convID = row.ConversationID
	}
	var heartbeatAge any // NULL 心跳（存量行）如实留 null
	if row.HeartbeatAt != nil {
		heartbeatAge = int64(time.Since(*row.HeartbeatAt).Seconds())
	}
	payload, err := json.Marshal(map[string]any{
		"pending_id":            row.ID,
		"task_id":               taskID,
		"conversation_id":       convID,
		"age_seconds":           int64(time.Since(row.CreatedAt).Seconds()),
		"trigger":               "sweep",
		"owner":                 row.Owner,
		"heartbeat_age_seconds": heartbeatAge,
	})
	if err != nil {
		log.Printf("[pending-reap] 回收审计 payload 编码失败（跳过审计）: %v", err)
		return
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "system",
		ToolName: "intercept_decide",
		Action:   "timeout",
		Reason:   db.PendingReapReason,
		Payload:  payload,
		Source:   "server",
	}); err != nil {
		log.Printf("[pending-reap] 回收审计写失败（不回滚结案）: %v", err)
	}
}

// announceReapedPending 把回收结果补进等待发生时的那条流（挂起必须有下文）：
// 会话行写 conversation_activities，任务行按 task 聚合成一条活动；任务不在册
// 只留审计。措辞必须与「人工拒绝」区分，且不得暗示工具执行过。
func (s *Server) announceReapedPending(pg *db.DB, reaped []db.ReapedIntercept) {
	convIDs := map[int64][]int64{}
	taskIDs := map[string][]int64{}
	for _, row := range reaped {
		// 一行只播一处：会话行以会话流为准（聊天页读它），任务行才走任务活动流。
		if row.ConversationID != 0 {
			convIDs[row.ConversationID] = append(convIDs[row.ConversationID], row.ID)
		} else if row.TaskID != "" {
			taskIDs[row.TaskID] = append(taskIDs[row.TaskID], row.ID)
		}
	}
	if pg != nil {
		for _, convID := range sortedIDs(convIDs) {
			if _, err := pg.AppendConvActivity(convID, db.Activity{
				Worker: "system", Kind: "intercept_result", Summary: interceptExpiredSummary(convIDs[convID]),
			}); err != nil {
				log.Printf("[pending-reap] 会话播报失败（忽略，审计已留痕）: %v", err)
			}
		}
	}
	if s == nil || s.m == nil || s.engine == nil {
		return
	}
	for _, taskID := range sortedTaskIDs(taskIDs) {
		t, ok := s.m.Task(taskID)
		if !ok || t == nil {
			continue // 任务不在册（已删除/归档）：审计链已留痕
		}
		s.engine.emitActivity(t, db.Activity{
			Worker: "system", Kind: "intercept_result", Summary: interceptExpiredSummary(taskIDs[taskID]),
		})
	}
}

// interceptExpiredSummary 是回收播报的统一文案。多行聚合时逐个列出审批号
// （排序后拼接：同一批行的文案不随选行顺序变化）。
func interceptExpiredSummary(ids []int64) string {
	sorted := append([]int64(nil), ids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	refs := make([]string, len(sorted))
	for i, id := range sorted {
		refs[i] = fmt.Sprintf("#%d", id)
	}
	return fmt.Sprintf("INTERCEPT_EXPIRED：审批 %s 已过期回收（无等待者，未执行）——不是人工拒绝；如仍需执行请重新发起。",
		strings.Join(refs, "、"))
}

func sortedIDs(m map[int64][]int64) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func sortedTaskIDs(m map[string][]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
