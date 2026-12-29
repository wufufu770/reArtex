package server

import (
	"context"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	// defaultLogRetentionDays 是 server_logs 的默认留存天数；
	// 环境变量 ARTEX_LOG_RETENTION_DAYS（正整数）可按部署覆盖。
	defaultLogRetentionDays = 30
	// logRetentionSweepInterval 是保留清扫周期：每小时一轮。
	logRetentionSweepInterval = time.Hour
	// logRetentionSweepBatch 是单轮删除上限；积压较多时分批追平，避免长事务持锁。
	logRetentionSweepBatch = 5000
	// maxLogRetentionDays 防止天数为极大值导致 time.Duration 溢出（溢出后 cutoff
	// 会翻到未来，把现存日志全部当过期删除）。10 年已远超实际留存需求。
	maxLogRetentionDays = 3650
)

// logRetentionDays 返回配置的留存天数；缺省、非法或超上界值回落到 30 天。
func logRetentionDays() int {
	v := strings.TrimSpace(os.Getenv("ARTEX_LOG_RETENTION_DAYS"))
	if v == "" {
		return defaultLogRetentionDays
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 || n > maxLogRetentionDays {
		log.Printf("[log-retention] ARTEX_LOG_RETENTION_DAYS=%q 无效或超上界 %d，沿用默认 %d 天", v, maxLogRetentionDays, defaultLogRetentionDays)
		return defaultLogRetentionDays
	}
	return n
}

// logRetentionCutoff 计算留存截止时刻：days 天前的同一时刻（DST 无关）。
func logRetentionCutoff(now time.Time, days int) time.Time {
	if days <= 0 || days > maxLogRetentionDays {
		days = defaultLogRetentionDays
	}
	return now.Add(-time.Duration(days) * 24 * time.Hour)
}

// ensureLogRetentionIndex 幂等补建 created_at 索引（schema.sql 原本只有 id 索引）。
// 受限运行角色无 DDL 权限时只记告警、不阻断启动或清扫。
func ensureLogRetentionIndex(ctx context.Context, pg *db.DB) {
	if pg == nil || ctx == nil {
		return
	}
	if err := pg.EnsureLogsRetentionIndex(ctx); err != nil {
		log.Printf("[log-retention] created_at 索引补建失败（不影响服务）: %v", err)
	}
}

// RunLogRetentionSweeper 周期删除 server_logs 中超过留存期的旧行，ctx 退出即停。
// 形态沿用 server/pending_sweeper.go：启动先跑一轮（不等第一个 ticker），
// 失败只记日志、等下一轮重试。父会话在 server.New 的 sweeper 启动段接线。
func RunLogRetentionSweeper(ctx context.Context, pg *db.DB) {
	if pg == nil {
		log.Printf("[log-retention] 日志保留清扫未启动：数据库未装配")
		return
	}
	if ctx == nil {
		log.Printf("[log-retention] 日志保留清扫未启动：上下文为空")
		return
	}
	ensureLogRetentionIndex(ctx, pg)
	ticker := time.NewTicker(logRetentionSweepInterval)
	defer ticker.Stop()
	for {
		sweepLogRetention(ctx, pg) //nolint:errcheck
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweepLogRetention 跑一轮清扫，记录本轮删除行数；出错只记日志。
func sweepLogRetention(ctx context.Context, pg *db.DB) (int64, error) {
	if pg == nil || ctx == nil {
		return 0, nil
	}
	days := logRetentionDays()
	cutoff := logRetentionCutoff(time.Now(), days)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := pg.DeleteLogsBefore(ctx, cutoff, logRetentionSweepBatch)
		if err != nil {
			log.Printf("[log-retention] 清扫 %d 天前的日志失败（下轮重试）: %v", days, err)
			return total, err
		}
		total += n
		if n < logRetentionSweepBatch {
			break
		}
	}
	if total > 0 {
		log.Printf("[log-retention] 已删除 %d 条 %d 天前的日志", total, days)
	}
	return total, nil
}

// LogLine is one captured backend log entry exposed by the /api/logs endpoints.
type LogLine struct {
	Seq   int64  `json:"seq"`
	DBID  int64  `json:"db_id,omitempty"` // server_logs.id; 0 for pre-persistence entries
	TS    string `json:"ts"`
	Level string `json:"level"` // info | warn | error
	Tag   string `json:"tag"`   // the leading [tag] (pg / planner / activity / …), if any
	Text  string `json:"text"`
}

// dbWriteReq carries a log line to the async DB writer.
type dbWriteReq struct {
	seq int64
	ll  LogLine
}

// logSinkT tees the standard logger into an in-memory ring buffer and fans new
// lines out to SSE subscribers, so the UI can show a live backend log stream.
// It still passes everything through to stderr (the terminal keeps working).
type logSinkT struct {
	mu   sync.Mutex
	ring []LogLine
	cap  int
	seq  int64
	subs map[chan LogLine]struct{}
	out  io.Writer // passthrough (stderr)

	dbOnce sync.Once
	dbCh   chan dbWriteReq // buffered async channel; nil until SetDB is called
}

var logSink = &logSinkT{cap: 3000, subs: map[chan LogLine]struct{}{}, out: os.Stderr}

// StartLogCapture redirects the standard log package through the in-memory sink
// (still writing to stderr). Call once at startup, as early as possible.
func StartLogCapture() { log.SetOutput(logSink) }

// SetDB wires a postgres DB into the sink once (idempotent). It:
//  1. Restores the last 100 log rows from DB into the ring so the /logs page
//     shows history immediately after restart.
//  2. Starts an async goroutine that persists every subsequent log line to DB.
func (s *logSinkT) SetDB(ctx context.Context, pg *db.DB) {
	if pg == nil {
		return
	}
	s.dbOnce.Do(func() {
		// 启动期幂等补建 created_at 索引，供保留清扫与按时间查询使用。
		ensureLogRetentionIndex(ctx, pg)
		ch := make(chan dbWriteReq, 2000)

		// 先完成历史恢复与 seq 对齐，再开放 s.dbCh：在 s.mu 下串行完成 DB 读、
		// seq 分配与 ring 重排，杜绝期间 add() 分配到更小 Seq 造成 ring 非单调、
		// recent().cursor 过滤掉启动期实时行。pg.RecentLogs 仅做数据库查询，
		// 不回调 logSink，且此刻 s.dbCh 仍未开放、异步写 goroutine 未启动，
		// 持锁不会与 add() 形成死锁。
		s.mu.Lock()
		var restoreErr error
		// Restore last 100 rows from DB → prepend to ring as history context.
		if logs, err := pg.RecentLogs(100); err == nil && len(logs) > 0 {
			// 历史行分配 s.seq+1..s.seq+M（绝不复用启动期实时行已占用的 1..s.seq），
			// 已有 live 行按原时间序延续其后；全量 Seq 严格单调递增且 s.seq 只增不减，
			// 不会把旧行重编号成更小值触发既有 SSE cursor 重放，recent().cursor
			// 仍返回 ring 内最新序号。
			base := s.seq
			live := s.ring
			restored := make([]LogLine, 0, len(logs)+len(live))
			for i, l := range logs {
				restored = append(restored, LogLine{
					Seq:   base + int64(i) + 1,
					DBID:  l.ID,
					TS:    l.CreatedAt.Format(time.RFC3339),
					Level: l.Level,
					Tag:   l.Tag,
					Text:  l.Text,
				})
			}
			for i, l := range live {
				l.Seq = base + int64(len(logs)) + int64(i) + 1
				restored = append(restored, l)
			}
			s.ring = restored
			if len(s.ring) > s.cap {
				s.ring = s.ring[len(s.ring)-s.cap:]
			}
			s.seq = base + int64(len(logs)+len(live))
		} else if err != nil {
			restoreErr = err
		}
		s.dbCh = ch
		s.mu.Unlock()

		// Async writer: picks from channel and inserts into server_logs.
		// Uses os.Stderr directly to report errors and avoids recursive log calls.
		go func() {
		defer serverRecover("logsink")()
			for {
				select {
				case req, ok := <-ch:
					if !ok {
						return
					}
					id, err := pg.InsertLog(req.ll.Level, req.ll.Tag, req.ll.Text)
					if err != nil {
						_, _ = os.Stderr.Write([]byte("[logsink] db write: " + err.Error() + "\n"))
						continue
					}
					// Stamp DBID back into the ring entry so history pagination works.
					s.mu.Lock()
					for i := range s.ring {
						if s.ring[i].Seq == req.seq {
							s.ring[i].DBID = id
							break
						}
					}
					s.mu.Unlock()
				case <-ctx.Done():
					return
				}
			}
		}()
		// P2-9：历史恢复读库失败不得静默。必须在释放 s.mu 之后再调 log.Printf——
		// StartLogCapture 已把标准 logger 接到 logSink，持锁调用会经 Write→add 重入
		// s.mu 死锁；此处只记错误日志，不改 ring 与 s.seq 的单调序号口径。
		if restoreErr != nil {
			log.Printf("[logsink] 历史恢复读库失败: %v", restoreErr)
		}
	})
}

// Write implements io.Writer for the log package: one call per log.Printf line.
func (s *logSinkT) Write(p []byte) (int, error) {
	_, _ = s.out.Write(p) // keep the terminal output
	line := strings.TrimRight(string(p), "\n")
	if strings.TrimSpace(line) != "" {
		s.add(parseLog(line))
	}
	return len(p), nil
}

func (s *logSinkT) add(l LogLine) {
	s.mu.Lock()
	s.seq++
	l.Seq = s.seq
	s.ring = append(s.ring, l)
	if len(s.ring) > s.cap {
		s.ring = s.ring[len(s.ring)-s.cap:]
	}
	ch := s.dbCh
	// Fan out to SSE subscribers *while still holding s.mu*. Unsubscribe tears a
	// subscriber down with delete+close, so delivery and teardown must be
	// mutually exclusive: sending outside the lock let add() push into a
	// channel that a concurrent unsubscribe had already closed, and
	// "send on closed channel" in a background goroutine takes the whole
	// process down. The send stays non-blocking (drop when the subscriber's
	// buffer is full, same as Broadcaster.Publish), so holding the lock cannot
	// stall on a subscriber that stopped reading.
	for sub := range s.subs {
		select {
		case sub <- l:
		default:
		}
	}
	s.mu.Unlock()

	// Async DB write (non-blocking; drops if channel is full under extreme load).
	if ch != nil {
		select {
		case ch <- dbWriteReq{seq: l.Seq, ll: l}:
		default:
		}
	}
}

// recent returns ring lines with Seq > since (capped to limit), and the latest seq.
func (s *logSinkT) recent(since int64, limit int) (lines []LogLine, cursor int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor = s.seq
	if limit <= 0 || limit > s.cap {
		limit = s.cap
	}
	for _, l := range s.ring {
		if l.Seq > since {
			lines = append(lines, l)
		}
	}
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines, cursor
}

func (s *logSinkT) subscribe() (<-chan LogLine, func()) {
	ch := make(chan LogLine, 256)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			// The delete MUST happen under s.mu: add() delivers to every channel
			// in s.subs under that same lock, so once this delete completes no
			// further send can target ch and the close below cannot race a
			// send on a closed channel. The close itself does not need the lock.
			s.mu.Lock()
			delete(s.subs, ch)
			s.mu.Unlock()
			close(ch)
		})
	}
}

// parseLog pulls a level + [tag] out of a standard-logger line; the timestamp is
// the capture time (RFC3339).
func parseLog(line string) LogLine {
	msg := line
	// strip the "2006/01/02 15:04:05" LstdFlags prefix if present
	if len(msg) >= 20 && msg[4] == '/' && msg[7] == '/' && msg[10] == ' ' {
		msg = strings.TrimSpace(msg[19:])
	}
	tag := ""
	if strings.HasPrefix(msg, "[") {
		if i := strings.IndexByte(msg, ']'); i > 1 {
			tag = msg[1:i]
		}
	}
	return LogLine{TS: time.Now().Format(time.RFC3339), Level: levelOf(msg), Tag: tag, Text: msg}
}

func levelOf(msg string) string {
	low := strings.ToLower(msg)
	for _, k := range []string{"fatal", "panic", "error", "err:", "失败", "丢弃", "拒绝", "✕", "不可达"} {
		if strings.Contains(low, k) {
			return "error"
		}
	}
	for _, k := range []string{"warn", "disabled", "禁用", "skip", "stopped", "⚠", "重试"} {
		if strings.Contains(low, k) {
			return "warn"
		}
	}
	return "info"
}
