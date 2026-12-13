package server

// 删除审批过期扫描（AUTO-46）。
//
// 缺口：`db.ExpireDeleteApprovals` 此前只有测试调用方——无人操作的 pending 审批
// 永远停在 pending（过期单虽然批准不了，但台账不翻面、agent 与 UI 也收不到「作废」
// 通知）。本文件把它接成一条随 Server 生命周期启停的后台循环。
//
// 形态沿用仓库既有的后台循环（`RunSupervisionLoop` / `startTaskArchiveWorker`）：
// 启动期 `go` 起一次、ticker 驱动、`ctx.Done()` 退出、失败只记日志等下一轮——
// 没有裸 goroutine，也没有忙等。

import (
	"context"
	"log"
	"time"
)

const (
	// deleteApprovalSweepInterval 是扫描周期：30 秒。默认有效期是 15 分钟
	// （db.DeleteApprovalDefaultTTL），30 秒意味着「过期」最迟 30 秒后落到台账
	// 并通知；安全性不依赖这个周期——批准路径本身是带 expires_at 条件的原子
	// 更新，过期单任何时刻都批准不了，扫描只负责把无人操作的单翻面 + 通知。
	deleteApprovalSweepInterval = 30 * time.Second

	// deleteApprovalSweepBatch 是单轮水位：最多翻 200 行。与台账读面的 LIMIT 200
	// （ListDeleteApprovals）同量级——一轮超 200 说明积压异常，剩余留给下一轮
	// （30 秒后），避免单条 UPDATE 长时间持锁阻塞批准路径。
	deleteApprovalSweepBatch = 200
)

// RunDeleteApprovalSweeper 是过期扫描主循环（Server 启动时 go 起一次，
// 生命周期跟随 s.ctx）。数据库未装配时如实记一行日志后返回——不 panic、不忙等。
func (s *Server) RunDeleteApprovalSweeper(ctx context.Context) {
	if s == nil || s.m == nil || s.m.pg == nil {
		log.Printf("[delete-approval] 过期扫描未启动：数据库未装配")
		return
	}
	if ctx == nil {
		log.Printf("[delete-approval] 过期扫描未启动：上下文为空")
		return
	}
	ticker := time.NewTicker(deleteApprovalSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.sweepExpiredDeleteApprovals(ctx)
	}
}

// sweepExpiredDeleteApprovals 跑一轮扫描：原子翻面过期 pending，并只对**本轮翻面
// 成功**的行落审计 + 播报（重复扫描因此不重复通知）。DB 出错只记日志等下一轮——
// 不吞错、不 panic、不忙等。
func (s *Server) sweepExpiredDeleteApprovals(ctx context.Context) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	pg := s.m.pg
	rows, err := pg.ExpireDeleteApprovals(ctx, time.Now(), deleteApprovalSweepBatch)
	if err != nil {
		log.Printf("[delete-approval] 过期扫描失败（下轮重试）: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	log.Printf("[delete-approval] 过期扫描翻面 %d 张审批", len(rows))
	for _, row := range rows {
		s.announceDeleteApprovalExpired(pg, row, "sweep")
	}
}

// 扫描用的就是 db 层那一个原子翻面入口（db.ExpireDeleteApprovals）。
