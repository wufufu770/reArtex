package server

// ---------- 监督环（方案 v7：auto 的 supervision tick）----------
//
// 每 3 分钟对每个非终态任务：组装任务快照（确定性、零 LLM）→ 以「监督触发」
// 唤醒 auto——它基于快照调治理工具行动（调 cap/延期/停止/drain/收尾/结束
// 会话），判断「正常」则零动作零成本。
//
// 失败语义：LLM 挂/会话忙 → 静默跳过（监督环是增强层，C4/D 系列确定性兜底
// 照跑）。节流：同任务两次监督间隔 ≥ supervisionInterval。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	// supervisionInterval 是同任务两次监督的最小间隔。
	supervisionInterval = 3 * time.Minute
	// supervisionAgent 是监督执行者。
	supervisionAgent = "auto"
	// MEM-MAP-BOUND-1：按任务键控的进程内状态必须有 TTL 与条数上界，
	// 避免长驻进程随「创建→删除」任务数线性泄漏。
	memMapStateTTL      = 24 * time.Hour
	memMapMaxTrackedKey = 4096
)

// sweepStateMapLocked 淘汰超过 ttl 未更新的项；超上限时按时间戳裁剪最旧项。
// 调用方须持对应锁；m == nil 时直接返回。
func sweepStateMapLocked[K comparable, V any](m map[K]V, now time.Time, ttl time.Duration, max int, atOf func(V) time.Time) {
	if len(m) == 0 {
		return
	}
	for k, v := range m {
		if now.Sub(atOf(v)) > ttl {
			delete(m, k)
		}
	}
	// 清扫在写入前调用：提前留出 1 个槽位，保证本次写入后总数不超过 max。
	if len(m) < max {
		return
	}
	type entry struct {
		key K
		at  time.Time
	}
	items := make([]entry, 0, len(m))
	for k, v := range m {
		items = append(items, entry{key: k, at: atOf(v)})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at.Before(items[j].at) })
	for _, it := range items[:len(items)-(max-1)] {
		delete(m, it.key)
	}
}

// supervisionState 是监督环的进程内状态（lastTick per task）。
var supervisionMu sync.Mutex
var supervisionLast = map[string]time.Time{}

// SUPERVISION-SKIP-1：快照无变化且未降级时的确定性跳过状态。
var (
	supervisionLastSnapshot = map[string]string{}
	supervisionLastRun      = map[string]time.Time{}
	// 最长静默心跳：即使图完全无变化，也定期跑一次完整监督轮兜底。
	supervisionMaxSilent = 15 * time.Minute
)

// supervisionSweepLocked 清扫监督环 5 个按 taskID 键控的进程内 map（调用方须持
// supervisionMu）：超 24h 未更新或超总条数上限的项一律淘汰；快照 hash 与它的
// 时间戳同生命周期，避免快照 map 单独残留。
func supervisionSweepLocked(now time.Time) {
	identity := func(ts time.Time) time.Time { return ts }
	sweepStateMapLocked(supervisionLast, now, memMapStateTTL, memMapMaxTrackedKey, identity)
	sweepStateMapLocked(supervisionLastRun, now, memMapStateTTL, memMapMaxTrackedKey, identity)
	sweepStateMapLocked(drainedReviewLast, now, memMapStateTTL, memMapMaxTrackedKey, identity)
	sweepStateMapLocked(eventSupervisionLast, now, memMapStateTTL, memMapMaxTrackedKey, identity)
	for k := range supervisionLastSnapshot {
		ts, ok := supervisionLastRun[k]
		if !ok || now.Sub(ts) > memMapStateTTL {
			delete(supervisionLastSnapshot, k)
		}
	}
}

func supervisionSweep(now time.Time) {
	supervisionMu.Lock()
	defer supervisionMu.Unlock()
	supervisionSweepLocked(now)
}

// forgetSideTaskHook 由 server.New 在装配期设置为 (*Server).forgetSideTask，
// 让 engine.StopTask 的终态清理也能即时释放侧问 keyTask/keyAt 等状态。
var forgetSideTaskHook func(string)

// forgetTaskStates 是任务终态清理入口（对齐 engine.go StopTask 清理口径）：
// TTL 清扫已保证各 map 有界，本函数在任务停止/删除时立即释放对应条目，
// 不必等 24h TTL。父会话可在 StopTask 末尾单行接线，也可择机接在删除路径。
func forgetTaskStates(taskID string) {
	supervisionMu.Lock()
	delete(supervisionLast, taskID)
	delete(supervisionLastSnapshot, taskID)
	delete(supervisionLastRun, taskID)
	delete(drainedReviewLast, taskID)
	delete(eventSupervisionLast, taskID)
	supervisionMu.Unlock()
	forgetRolePolicyTask(taskID)
	if numeric, err := parseTaskID(taskID); err == nil {
		forgetEdgeTask(numeric)
	}
	forgetLegacyTask(taskID)
	if forgetSideTaskHook != nil {
		forgetSideTaskHook(taskID)
	}
}

// forgetTaskMemMaps 与 session_task_mirror.go 的 forgetTask(int64) 区分命名，
// 供 Server 侧终态路径调用（与 forgetTaskStates 同一清理集合，另含侧问状态）。
func (s *Server) forgetTaskMemMaps(taskID string) {
	forgetTaskStates(taskID)
	if s != nil {
		s.forgetSideTask(taskID)
	}
}

// supervisionShouldSkip 判断本轮快照是否与上一轮完全一致且无需 LLM。
// 降级快照（数据读取失败）**永不跳过**，以免掩盖 DB 故障；事件直触与软截止
// 审查走各自入口，不受此跳过影响。
func supervisionShouldSkip(taskID, snapshot string, degraded bool, now time.Time) bool {
	if degraded || snapshot == "" {
		return false
	}
	sum := sha256.Sum256([]byte(snapshot))
	key := hex.EncodeToString(sum[:])
	supervisionMu.Lock()
	defer supervisionMu.Unlock()
	supervisionSweepLocked(now)
	prev, seen := supervisionLastSnapshot[taskID]
	last := supervisionLastRun[taskID]
	if seen && prev == key && now.Sub(last) < supervisionMaxSilent {
		return true
	}
	supervisionLastSnapshot[taskID] = key
	supervisionLastRun[taskID] = now
	return false
}

// RunSupervisionLoop 是监督环主循环（Server 启动时 go 起一次）。
func (s *Server) RunSupervisionLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	ticks := 0 // W10：30s tick 计数，每 2 个 tick（≈1 分钟）清一次过期预扣
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// W10 异常路径回收，幂等 best-effort：进程崩在 dispatch 与 settle 之间留下的
		// held 态预扣按 TTL 收回（dispatched=true 按输入估算结算 / false 整块释放）。
		// 失败只记日志不阻断监督环；幂等（已结算/已释放的不再被选中）。
		// MEM-MAP-BOUND-1：无论有无活跃任务，每 tick 清扫一次监督环进程内状态。
		supervisionSweep(time.Now())
		ticks++
		if ticks%2 == 0 && s.m != nil && s.m.pg != nil {
			if n, err := s.m.pg.SweepExpiredQuotaReservations(time.Now(), 100); err != nil {
				log.Printf("[quota] 过期预扣清扫失败: %v", err)
			} else if n > 0 {
				log.Printf("[quota] 过期预扣清扫回收 %d 条", n)
			}
			// 任务 1.6：任务级 reserve_budget 同频清扫过期孤儿预扣。
			if n, err := s.m.pg.SweepExpiredTaskBudgetReservations(time.Now(), 100); err != nil {
				log.Printf("[taskbudget] 过期预扣清扫失败: %v", err)
			} else if n > 0 {
				log.Printf("[taskbudget] 过期预扣清扫回收 %d 条", n)
			}
		}
		s.supervisionPass()
	}
}

// supervisionPass 扫一遍非终态任务，到期的做一次监督唤醒。
func (s *Server) supervisionPass() {
	if s.m == nil || s.m.pg == nil || s.chatAgentRef() == nil {
		return
	}
	tasks, err := s.m.pg.ActiveTaskIDsForSupervision()
	if err != nil {
		return
	}
	now := time.Now()
	for _, id := range tasks {
		supervisionMu.Lock()
		supervisionSweepLocked(now)
		last, ok := supervisionLast[id]
		if ok && now.Sub(last) < supervisionInterval {
			supervisionMu.Unlock()
			continue
		}
		supervisionLast[id] = now
		supervisionMu.Unlock()
		s.fireSupervision(id)
	}
}

// fireSupervision 组装快照并唤醒 auto（一次监督轮）。
func (s *Server) fireSupervision(taskID string) {
	if s.engine.Drained(taskID) {
		// A1（0.15.42，v0.15.11 交接实锤）：软截止任务从「永久跳过」改
		// 「降频只读审查」。旧逻辑 = 唯一能解除 drain 的 auto agent 恰好被
		// 这里拦住——一旦 drain，除重启外无解（鸡蛋死锁：人工重开意图也
		// 无人认领）。降频保留「不打扰」本意，打破不可恢复死锁。
		if !drainedReviewDue(taskID, time.Now()) {
			return
		}
		snapshot := s.buildSupervisionSnapshot(taskID)
		if snapshot == "" {
			return
		}
		numeric, _ := parseTaskID(taskID)
		s.StartTriggeredRun(supervisionAgent,
			fmt.Sprintf("监督·软截止审查 · 任务#%s", taskID),
			drainedReviewPrompt(snapshot),
			numeric, true, "", "")
		return
	}
	snapshot, degraded := s.buildSupervisionSnapshotWithDegraded(taskID)
	if snapshot == "" {
		return
	}
	// SUPERVISION-SKIP-1：快照与上一轮完全一致且未降级时跳过无信息增量的
	// auto 会话（每 15min 最长静默兜底）；降级快照与事件/软截止轮不受影响。
	if supervisionShouldSkip(taskID, snapshot, degraded, time.Now()) {
		return
	}
	numeric, _ := parseTaskID(taskID)
	s.StartTriggeredRun(supervisionAgent,
		fmt.Sprintf("监督 · 任务#%s", taskID),
		supervisionPrompt(snapshot),
		numeric, true, "", "")
}

// drainedReviewInterval 是软截止任务的审查间隔（A1：10 分钟一轮只读评估，
// 远稀于正常监督轮 3min——降频不打扰，但不永久失联）。
const drainedReviewInterval = 10 * time.Minute

// drainedReviewLast 记录每任务最近一次软截止审查（进程内即可：重启清零后
// 首轮即审，方向正确）。
var drainedReviewLast = map[string]time.Time{}

// drainedReviewDue 判定（并记录）该任务此刻是否该做一轮软截止审查。
func drainedReviewDue(taskID string, now time.Time) bool {
	supervisionMu.Lock()
	defer supervisionMu.Unlock()
	supervisionSweepLocked(now)
	if last, ok := drainedReviewLast[taskID]; ok && now.Sub(last) < drainedReviewInterval {
		return false
	}
	drainedReviewLast[taskID] = now
	return true
}

// drainedReviewPrompt 是软截止审查轮的 prompt（A1）：快照 + 明确的解除线索
// ——auto 判断诱因已消失就 task_drain(false) 解除；收口理由仍成立就维持。
func drainedReviewPrompt(snapshot string) string {
	var b strings.Builder
	b.WriteString("【软截止审查】本任务当前处于【软截止】（停派新意图，在飞 worker 收尾中）。以下是任务快照：\n\n")
	b.WriteString(snapshot)
	b.WriteString(`
你的职责：判断软截止是否仍然合理。行动准则：
- 软截止的诱因已消失（如人工已重开被拦意图、任务范围已修正、误伤 cap 已放宽）→ 调用 task_drain(task_id, drain=false) 解除，恢复正常派发。
- 收口理由仍成立（目标接近达成 / 预算将尽）→ 不调用工具，简短说明维持软截止即可（零打扰）。
- 不确定 → 维持，并在说明里写清下一步人工可以做什么（如修正 scope / 重开意图）。`)
	return b.String()
}

// eventSupervisionInterval 是事件驱动监督的最小间隔（v9 批次1⑥）：cap 命中等
// 治理事件要求秒级响应，与 3min 轮询节流分离；30s/任务 上限防 cap 风暴。
const eventSupervisionInterval = 30 * time.Second

// eventSupervisionLast 记录每任务最近一次事件驱动监督（进程内即可，重启清零
// 无碍——轮询环仍在兜底）。
var eventSupervisionLast = map[string]time.Time{}

// fireSupervisionEvent 事件直触一次监督轮（v9 批次1⑥，对齐 Claude Code hooks
// 的事件驱动思想）：headline 置顶说明触发原因，快照照常拼装。
func (s *Server) fireSupervisionEvent(taskID, headline string) {
	if s.m == nil || s.m.pg == nil || s.chatAgentRef() == nil {
		return
	}
	if s.engine.Drained(taskID) {
		return // 事件轮不打扰软截止任务（headline 多为 cap 命中等收口相关）；
		// 解除线索由轮询环的降频审查兜底（drainedReviewInterval，0.15.42 A1）
	}
	supervisionMu.Lock()
	now := time.Now()
	supervisionSweepLocked(now)
	last, ok := eventSupervisionLast[taskID]
	if ok && now.Sub(last) < eventSupervisionInterval {
		supervisionMu.Unlock()
		return
	}
	eventSupervisionLast[taskID] = now
	supervisionMu.Unlock()
	snapshot := s.buildSupervisionSnapshot(taskID)
	if snapshot == "" {
		return
	}
	numeric, _ := parseTaskID(taskID)
	s.StartTriggeredRun(supervisionAgent,
		fmt.Sprintf("监督·事件 · 任务#%s", taskID),
		supervisionPrompt(headline+"\n\n"+snapshot),
		numeric, true, "", "")
}

// buildSupervisionSnapshot 确定性组装任务快照（零 LLM）。
func (s *Server) buildSupervisionSnapshot(taskID string) string {
	text, _ := s.buildSupervisionSnapshotWithDegraded(taskID)
	return text
}

// buildSupervisionSnapshotWithDegraded 同 buildSupervisionSnapshot，同时回传
// 是否存在统计读取降级（SUPERVISION-SKIP-1：降级快照绝不跳过监督轮）。
func (s *Server) buildSupervisionSnapshotWithDegraded(taskID string) (string, bool) {
	t, ok := s.m.Task(taskID)
	if !ok || t == nil || t.Store == nil {
		return "", false
	}
	var b strings.Builder
	degraded := false // METRICS-ERR-VIS-1：任一统计读取失败则快照标记降级
	fmt.Fprintf(&b, "任务 #%s（%s）\n目标：%s\n", t.ID, t.CategoryName, trunc(t.Goal, 150))

	// 意图状态分布。
	dist, derr := s.m.pg.Query(`SELECT state, count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent' GROUP BY state ORDER BY count(*) DESC`, t.ExpID)
	if derr != nil {
		log.Printf("[supervision] 任务 %s 意图分布读取失败（快照标记降级）: %v", taskID, derr)
	}
	defer func() {
		if dist != nil {
			dist.Close()
		}
	}()
	b.WriteString("意图状态：")
	first := true
	for dist != nil && dist.Next() {
		var state string
		var n int
		if err := dist.Scan(&state, &n); err != nil {
			log.Printf("[supervision] 任务 %s 意图分布扫描失败（快照标记降级）: %v", taskID, err)
			degraded = true
			break
		}
		if !first {
			b.WriteString("、")
		}
		fmt.Fprintf(&b, "%s=%d", state, n)
		first = false
	}
	if dist != nil {
		if err := dist.Err(); err != nil {
			log.Printf("[supervision] 任务 %s 意图分布遍历失败（快照标记降级）: %v", taskID, err)
			degraded = true
		}
	}
	if derr != nil {
		degraded = true
	}
	if first {
		b.WriteString("（无）")
	}
	b.WriteString("\n")

	// METRICS-ERR-VIS-1：任一统计读取失败都要标记快照降级，绝不把 DB 错误
	// 伪装成「0 事实 / 0 finding / 0 cap 触发」喂给监督 LLM（会误导暂停/放宽 cap）。
	countMetric := func(what, q string, args ...any) int {
		var n int
		if err := s.m.pg.QueryRow(q, args...).Scan(&n); err != nil {
			log.Printf("[supervision] 任务 %s %s 读取失败（快照标记降级）: %v", taskID, what, err)
			degraded = true
		}
		return n
	}
	// 近 1h 裁决统计 + cap 触发。
	autoPass := countMetric("自动放行", `SELECT count(*) FROM sod_decisions WHERE verdict='approve' AND created_at>now()-interval '1 hour'`)
	audDeny := countMetric("auditor 拒", `SELECT count(*) FROM sod_decisions WHERE verdict='deny' AND reason_code='auditor_deny' AND created_at>now()-interval '1 hour'`)
	human := countMetric("转人工", `SELECT count(*) FROM sod_decisions WHERE checks->>'elevated_ask' IS NOT NULL AND created_at>now()-interval '1 hour'`)
	hardDeny := countMetric("硬拦", `SELECT count(*) FROM sod_decisions WHERE verdict='deny' AND reason_code IN ('destructive_action','platform_baseline','category_deny') AND created_at>now()-interval '1 hour'`)
	capHits := countMetric("cap 触发", `SELECT count(*) FROM sod_decisions WHERE reason_code='category_cap_exceeded' AND created_at>now()-interval '1 hour'`)
	fmt.Fprintf(&b, "近1h裁决：自动放行 %d · auditor 拒 %d · 转人工 %d · 硬拦 %d · cap 触发 %d\n", autoPass, audDeny, human, hardDeny, capHits)

	// 产出增量（自上次监督以来新入账）。
	supervisionMu.Lock()
	supervisionSweepLocked(time.Now())
	lastAt, tracked := supervisionLast[taskID]
	supervisionMu.Unlock()
	if !tracked {
		lastAt = time.Now().Add(-supervisionInterval)
	}
	newFacts := countMetric("新增事实", `SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='fact' AND created_at>$2`, t.ExpID, lastAt)
	newFindings := countMetric("新增 finding", `SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind='finding' AND created_at>$2`, t.ExpID, lastAt)
	fmt.Fprintf(&b, "上次监督以来新增：事实 %d · finding %d\n", newFacts, newFindings)

	// blocked 样本（前 3 条理由）。
	blocked, berr := s.m.pg.Query(`SELECT COALESCE(left(blocked_reason,60),'') FROM exploration_nodes WHERE exploration_id=$1 AND kind='intent' AND state='blocked' ORDER BY id DESC LIMIT 3`, t.ExpID)
	if berr != nil {
		log.Printf("[supervision] 任务 %s blocked 样本读取失败（快照标记降级）: %v", taskID, berr)
		degraded = true
	}
	defer func() {
		if blocked != nil {
			blocked.Close()
		}
	}()
	n := 0
	for blocked != nil && blocked.Next() {
		var r string
		if err := blocked.Scan(&r); err != nil {
			log.Printf("[supervision] 任务 %s blocked 扫描失败（快照标记降级）: %v", taskID, err)
			degraded = true
			break
		}
		fmt.Fprintf(&b, "blocked 样本：%s\n", r)
		n++
	}
	if blocked != nil {
		if err := blocked.Err(); err != nil {
			log.Printf("[supervision] 任务 %s blocked 遍历失败（快照标记降级）: %v", taskID, err)
			degraded = true
		}
	}

	// 预算燃烧（轮次/时长粗口径）。
	rounds := countMetric("近24h规划轮次", `SELECT count(*) FROM activity a WHERE a.exploration_id=$1 AND a.kind='round' AND a.created_at>now()-interval '24 hours'`, t.ExpID)
	fmt.Fprintf(&b, "近24h规划轮次：%d\n", rounds)
	if degraded {
		b.WriteString("【数据读取降级】本快照部分统计读取失败，上面的 0 不是真实值；不得据此暂停/放宽治理，先检查数据库连接与表结构。\n")
	}
	return b.String(), degraded
}

// supervisionPrompt 是监督触发提示词（独立于主持提示词；治理口径 v7 §3）。
func supervisionPrompt(snapshot string) string {
	var b strings.Builder
	b.WriteString("【监督轮】你是本任务的监督者（治理岗）。以下是任务快照：\n\n")
	b.WriteString(snapshot)
	b.WriteString(`
	你的职责：判断这个任务此刻该【继续 / 转向 / 收尾 / 暂停】，以及拦截种类的 cap 是否需要调整。行动准则：
- 一切正常 → 不调用任何工具，直接简短说明即可（零打扰）。
- 某类调用近 1h cap 频繁触发且理由显示是误伤 → 用 sod_adjust_cap 放宽。
- 某意图仍高产出但即将被预算掐断 → intent_extend。
- 某意图明显跑偏 → intent_stop（理由必填）。
- 目标接近达成 → task_drain(true) 优雅收口；三门满足后 task_conclude。
- 卡点已清除 → rerun_blocked。
- 方向需要调整 → add_task_hint 注入新方向。
- out_of_scope 拒绝集中在文件操作且路径是相对路径（cwd 相对路径会被判定为目标出界）→ 用 add_task_hint 提示 worker：文件操作一律先 cd 到目标目录或改用绝对路径，不要再提交相对路径命令。这是提示纠偏，不是 cap 放宽——范围判定不因此松动。
- 约束：锁定基线类（删除/破坏等）永不可放行；同一次监督里同类调整 ≤1 次；不确定就不动。`)
	return b.String()
}

var _ = db.Activity{}
