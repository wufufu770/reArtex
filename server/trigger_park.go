package server

// LOOP-TRIG-1：任务被用户暂停时，agent 触发器事件不发起 LLM 请求，也不丢。
//
// 机制（已定稿的 C′）：在 scheduler 的每个 agent_triggers 发火点，任务 paused 时把
// 事件写入 scheduler_state 的持久停泊队列（per-task 键 trigger_parked:<taskID>，
// 值为 JSON 数组），然后把水位照常推进（水位代码不动）。resume 出口与每 tick 的
// 兜底 sweep 负责 drain。
//
// 为什么不选别的形态（已定稿）：
//   - 全局水位不推进：暂停任务的积压会队头阻塞其它任务；
//   - StartTriggeredRun 入口直接 return：事件必吞；
//   - 纯内存停泊：重启即丢。
//
// 作用域只有 agent_triggers。supervision / gapwake / arbiter / SoD / edge 等共用
// StartTriggeredRun 的唤醒照常（暂停态是否唤醒由各自闸门决定，本机制不参与）。
//
// 明确不覆盖：
//   - interval 触发器（taskID=0，agent 级时钟，不属于任何任务）；
//   - 已启动的 run 不取消（受既有 chatTurnTimeout 约束）；
//   - agent 没配触发器时事件照旧被水位消费（既有语义）。
//
// 单进程前提：调度器每个部署只跑一个进程；分段锁是进程内的，多进程并发写同一
// 停泊键不在本设计范围（与 scheduler 自身的单实例前提一致）。
//
// 文件域约束：triggeredRun 定义在 server.go（本批业务文件恰好 5 个，不含它），
// 因此不给它加 parkKey 字段；出队守卫对任何任务型条目在任务 paused 时按内容键
// 转停泊（runParkKey）。这覆盖设计里的「暂停前已入队」窗口，并顺带覆盖普通已
// 入队项与共用 StartTriggeredRun 的唤醒——它们同属一个任务，恢复后从同一出口
// drain，语义是延迟而不是丢失。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// triggerParkedPrefix 是停泊键前缀；suffix 是任务数值 id。
	triggerParkedPrefix = "trigger_parked:"
	// triggerParkedCap 是每任务停泊上限；溢出丢最旧并计数（新事件优先）。
	triggerParkedCap = 100
)

// errParkedCorrupt 区分「停泊值 JSON 损坏」（可重置）与数据库读失败（不可覆盖）。
var errParkedCorrupt = errors.New("停泊队列损坏")

// parkedTrigger 是一条停泊事件的持久化 DTO。
//
// 必须是导出字段：triggeredRun 的字段全未导出，直接 Marshal 会得到 {}。
type parkedTrigger struct {
	Key       string `json:"key"`
	AgentKey  string `json:"agent_key"`
	Title     string `json:"title"`
	Message   string `json:"message"`
	TaskID    int64  `json:"task_id"`
	TaskDesc  string `json:"task_desc,omitempty"`
	TaskGoal  string `json:"task_goal,omitempty"`
	Mergeable bool   `json:"mergeable"`
	ParkedAt  int64  `json:"parked_at"`
}

// triggerParkLocks 是按任务分段的停泊锁。
//
// 锁纪律：读改写一条任务的停泊数组必须互斥（调度器 tick、resume 出口、sweep 兜底
// 可能并发），但【绝不能】持锁调用 StartTriggeredRun：任务再次暂停时出队守卫会
// 回调 parkTrigger（同一把锁）⇒ 重入死锁。drain 走「持锁 peek → 释放 → 启动 →
// 成功后持锁按 key 删除」。
var triggerParkLocks [64]sync.Mutex

func triggerParkLock(taskID int64) *sync.Mutex {
	idx := taskID % int64(len(triggerParkLocks))
	if idx < 0 {
		idx = -idx
	}
	return &triggerParkLocks[idx]
}

func triggerParkStateKey(taskID int64) string {
	return triggerParkedPrefix + strconv.FormatInt(taskID, 10)
}

// triggerParkKey 是发火点事件的去重键：<kind>:<nodeID>:<triggerID>。
// kind 取 finding / goal / task_timeout / task_create / tool_call；nodeID 分别是
// finding 节点 id / goal 节点 id / task id / task id / activity id。
func triggerParkKey(kind string, nodeID, triggerID int64) string {
	return fmt.Sprintf("%s:%d:%d", kind, nodeID, triggerID)
}

// mergedTriggerParkKey 合并项的去重键：子键排序后 sha256 的前 16 hex。
func mergedTriggerParkKey(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	if len(keys) == 1 {
		return keys[0]
	}
	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\x00")))
	return "merged:" + hex.EncodeToString(sum[:8])
}

// triggerParkContentKey 是按运行内容派生的去重键（出队守卫用：队列项没有发火点
// 的 kind/node/trigger 信息）。
func triggerParkContentKey(agentKey, title, message string, taskID int64, taskDesc, taskGoal string, mergeable bool) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		agentKey, title, message, strconv.FormatInt(taskID, 10), taskDesc, taskGoal, strconv.FormatBool(mergeable),
	}, "\x00")))
	return "queued:" + hex.EncodeToString(sum[:8])
}

// runParkKey 是一条已入队运行的去重键。
func runParkKey(item triggeredRun) string {
	return triggerParkContentKey(item.agentKey, item.title, item.message, item.taskID, item.taskDesc, item.taskGoal, item.mergeable)
}

// taskPausedByUser 报告任务是否被用户暂停（持久化标志 lifecycle.Paused）。
// 只看用户暂停：engine.IsPaused 还包含排队/删除屏障/LLM 不可用等内部原因，那些
// 不构成停泊条件。任务不存在/已删除 / taskID<=0（interval）⇒ false（fail-open，
// 与 sessionTaskPaused 同款口径）。scheduler 可能被裸构造（s 为 nil），必须判空。
func (s *Server) taskPausedByUser(taskID int64) bool {
	if s == nil || s.m == nil || taskID <= 0 {
		return false
	}
	t, ok := s.m.Task(strconv.FormatInt(taskID, 10))
	if !ok || t == nil {
		return false
	}
	return t.lifecycleSnapshot().Paused
}

// parkedTriggers 读一条任务的停泊数组。空值 ⇒ nil。
func (s *Server) parkedTriggers(taskID int64) ([]parkedTrigger, error) {
	raw, err := s.m.pg.GetSchedState(triggerParkStateKey(taskID))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var items []parkedTrigger
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		return nil, fmt.Errorf("%w: %v", errParkedCorrupt, err)
	}
	return items, nil
}

// saveParkedTriggers 覆盖写一条任务的停泊数组；空数组删除键（不留下空壳）。
func (s *Server) saveParkedTriggers(taskID int64, items []parkedTrigger) error {
	key := triggerParkStateKey(taskID)
	if len(items) == 0 {
		_, err := s.m.pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, key)
		return err
	}
	b, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return s.m.pg.SetSchedState(key, string(b))
}

// parkTrigger 把一条事件追加进任务的持久停泊队列：同 task 数组内按键去重，上限
// triggerParkedCap 条（溢出丢最旧）。返回 error ⇒ 发火点不推进该批水位 / 不标记
// fired，下轮重试（at-least-once）。
func (s *Server) parkTrigger(taskID int64, p parkedTrigger) error {
	if s == nil || s.m == nil || s.m.pg == nil || taskID <= 0 {
		return fmt.Errorf("停泊不可用：缺少数据库或任务")
	}
	if p.Key == "" {
		p.Key = triggerParkContentKey(p.AgentKey, p.Title, p.Message, p.TaskID, p.TaskDesc, p.TaskGoal, p.Mergeable)
	}
	mu := triggerParkLock(taskID)
	mu.Lock()
	defer mu.Unlock()
	items, err := s.parkedTriggers(taskID)
	if err != nil {
		if !errors.Is(err, errParkedCorrupt) {
			return err // 数据库读失败：不覆盖已有数据，交给下轮重试
		}
		log.Printf("[trigger] 任务 %d 停泊队列损坏，重置后写入新事件: %v", taskID, err)
		schedCounters.triggerParkDrops.Add(1) // 损坏值整体丢弃，至少计一条
		items = nil
	}
	for _, it := range items {
		if it.Key == p.Key {
			return nil // 同 task 停泊数组内按键去重
		}
	}
	if p.ParkedAt == 0 {
		p.ParkedAt = time.Now().Unix()
	}
	items = append(items, p)
	dropped := 0
	if over := len(items) - triggerParkedCap; over > 0 {
		items = items[over:]
		dropped = over
	}
	if err := s.saveParkedTriggers(taskID, items); err != nil {
		return err
	}
	if dropped > 0 {
		schedCounters.triggerParkDrops.Add(int64(dropped))
		log.Printf("[trigger] 任务 %d 停泊队列超过上限 %d，丢弃最旧 %d 条", taskID, triggerParkedCap, dropped)
	}
	schedCounters.triggerPausedParks.Add(1)
	return nil
}

// dropParkedTriggers 显式丢弃一条任务的停泊队列并计数（任务不存在/终态/已删除）。
func (s *Server) dropParkedTriggers(taskID int64) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	mu := triggerParkLock(taskID)
	mu.Lock()
	defer mu.Unlock()
	items, err := s.parkedTriggers(taskID)
	n := int64(len(items))
	if err != nil {
		n = 1 // 损坏值至少算一条被丢，保证可观测
	}
	if err := s.saveParkedTriggers(taskID, nil); err != nil {
		log.Printf("[trigger] 任务 %d 停泊队列丢弃失败: %v", taskID, err)
		return
	}
	if n > 0 {
		schedCounters.triggerParkDrops.Add(n)
		log.Printf("[trigger] 任务 %d 停泊队列已丢弃 %d 条（任务不存在/终态）", taskID, n)
	}
}

// drainParkedTriggers 投递一条任务名下停泊的触发事件（resume 出口 + 每 tick 兜底）。
//
// 锁纪律：绝不持停泊锁调 StartTriggeredRun（见 triggerParkLocks 的说明）。
// 每条「持锁认领（从持久队列删除）→ 释放 → 启动」。为什么先认领再启动而不是
// 启动成功后再删：启动后的出队守卫若因任务再次暂停而重新停泊，新条目与旧条目
// 同键时会被去重吞掉，随后按 key 删除就把唯一副本删了（丢事件）。认领先行
// ⇒ 守卫的重停泊一定落成新条目。drain 途中任务再次暂停立即停止（在锁内判定），
// 剩余条目留在数据库里等下一次恢复。
func (s *Server) drainParkedTriggers(taskID int64) {
	if s == nil || s.m == nil || s.m.pg == nil || taskID <= 0 {
		return
	}
	if s.taskPausedByUser(taskID) {
		return
	}
	if s.chatAgentRef() == nil {
		// StartTriggeredRun 会静默丢弃这条发火 ⇒ 宁可留在停泊队列里。
		return
	}
	for {
		mu := triggerParkLock(taskID)
		mu.Lock()
		if s.taskPausedByUser(taskID) {
			mu.Unlock()
			return // 再次暂停：停止 drain，剩余留 DB
		}
		items, err := s.parkedTriggers(taskID)
		if err != nil {
			if errors.Is(err, errParkedCorrupt) {
				// 损坏值原地丢弃（可观测），不让它永久卡住恢复。
				_ = s.saveParkedTriggers(taskID, nil)
				schedCounters.triggerParkDrops.Add(1)
			} else {
				log.Printf("[trigger] 任务 %d 停泊队列读取失败，停止 drain: %v", taskID, err)
			}
			mu.Unlock()
			return
		}
		if len(items) == 0 {
			mu.Unlock()
			return
		}
		head := items[0]
		if err := s.saveParkedTriggers(taskID, items[1:]); err != nil {
			log.Printf("[trigger] 任务 %d 停泊条目认领失败（下轮重试）: %v", taskID, err)
			mu.Unlock()
			return
		}
		mu.Unlock()

		s.StartTriggeredRun(head.AgentKey, head.Title, head.Message, head.TaskID, head.Mergeable, head.TaskDesc, head.TaskGoal)
		schedCounters.triggerParkedDrains.Add(1)
	}
}

// sweepParkedTriggers 是每 tick 的兜底：覆盖绕过 resume 钩子的路径（SetTaskPaused
// 直接改、自动暂停等）与进程重启。任务不存在/终态/已删除 ⇒ 显式丢弃并计数；
// 未暂停 ⇒ drain；仍暂停 ⇒ 原样保留。
func (s *Server) sweepParkedTriggers() error {
	if s == nil || s.m == nil || s.m.pg == nil {
		return nil
	}
	rows, err := s.m.pg.Query(`SELECT key FROM scheduler_state WHERE left(key, length($1)) = $1`, triggerParkedPrefix)
	if err != nil {
		log.Printf("[trigger] 停泊队列键读取失败，中止本轮 sweep: %v", err)
		return err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			_ = rows.Close()
			log.Printf("[trigger] 停泊队列键解析失败，中止本轮 sweep: %v", err)
			return err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		log.Printf("[trigger] 停泊队列键迭代失败，中止本轮 sweep: %v", err)
		return err
	}
	if err := rows.Close(); err != nil {
		log.Printf("[trigger] 停泊队列键游标关闭失败，中止本轮 sweep: %v", err)
		return err
	}
	for _, k := range keys {
		idStr := strings.TrimPrefix(k, triggerParkedPrefix)
		taskID, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil || taskID <= 0 || strconv.FormatInt(taskID, 10) != idStr {
			_, _ = s.m.pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, k)
			schedCounters.triggerParkDrops.Add(1)
			log.Printf("[trigger] 停泊键 %q 非法，已丢弃", k)
			continue
		}
		t, ok := s.m.Task(idStr)
		if !ok || t == nil {
			s.dropParkedTriggers(taskID) // 任务已删除/不在本进程任务表
			continue
		}
		lifecycle := t.lifecycleSnapshot()
		if isTerminalStatus(lifecycle.Status) {
			s.dropParkedTriggers(taskID) // 终态任务不会再恢复
			continue
		}
		if lifecycle.Paused {
			continue
		}
		s.drainParkedTriggers(taskID)
	}
	return nil
}
