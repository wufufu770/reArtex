package server

// ---------- 任务进展会话播报（总控/群聊镜像） ----------
//
// 总控会话（kind='master'）与绑定了任务的群聊（kind='chat' 且 task_id 非空）的
// 核心承诺：「干什么都在群里解决」——引擎的规划、认领、执行结论、漏洞发现，以
// 会话消息的形态播报回发起它的那个群。本文件是这条链路：
//
//	引擎 emitActivity / 认领点 →（hook，engine.go 注入）→ 镜像规则（纯函数降噪）
//	→ 任务→会话路由（缓存）→ session_messages。
//
// 纪律（与唤醒器同款）：
//   - 规则是确定性纯函数，不查库不调模型（mirrorDecision）；
//   - 播报 best-effort：写失败只记日志，绝不影响引擎主链路；
//   - from_agent 不做成员校验（admission 不查发送方），planner / work#3 可直接
//     作为发言人出现在会话流里 —— 时间线的 agentName 有兜底（未知 key 原样显示）。
//
// 已知边界：record_progress 回执绕过 emitActivity（progress_receipt.go 直接
// AppendActivity），本播报看不到它 —— v1 接受；任务终局判定同样暂不播报。

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// mirrorThrottleWindow 是同一 (task, worker, kind) 的播报最小间隔：planner 每轮
// 都有一条 result，60s 内的重复只保留最新一条正文（合并语义，见 onEngineTaskActivity）。
const mirrorThrottleWindow = 60 * time.Second

// mirrorBodyMaxRunes 单条播报正文上限（会话流是扫读面；完整内容在活动流里）。
const mirrorBodyMaxRunes = 800

// taskSessionMirror 持有「任务 → 会话」的路由缓存与节流状态。挂在 Server 上，
// 与唤醒器同款生命周期（in-memory；重启后由 loadTaskSessionBindings 从库里重建）。
// mirrorMergeWindow 是 A6 的播报合并窗口：窗口内同键（task/worker/kind）的
// 活动合并成一条播报（worker 三连发只出一条），窗口由定时器兜底冲刷——
// 「压住等下一次」的旧法会在活动停了之后把尾巴永远留在 pending 里。
const mirrorMergeWindow = 10 * time.Second

// mirrorPendingBodyCap 是单个合并窗口条目可暂存的正文条数上限：高频同键活动
// 不得让 entry.bodies 无界堆积，超限时淘汰最旧未决项、保留最新正文。
const mirrorPendingBodyCap = 32

// mirrorPending 是合并窗口的 accumulating 条目。
type mirrorPending struct {
	bodies  []string    // 窗口内到达的正文（去重后合并）
	timer   *time.Timer // 窗口冲刷
	dropped int         // 已因条数上限淘汰的正文数（仅首次淘汰记日志）
}

type taskSessionMirror struct {
	mu       sync.Mutex
	bindings map[int64]int64           // task id -> session id
	lastSay  map[string]time.Time      // 节流键 "<taskID>:<kind>:<worker>" -> 上次播报时刻
	pending  map[string]*mirrorPending // 合并窗口内的条目（A6），键同 lastSay
}

// newTaskSessionMirror 建空缓存；绑定从库里加载（loadTaskSessionBindings）。
func newTaskSessionMirror() *taskSessionMirror {
	return &taskSessionMirror{
		bindings: map[int64]int64{},
		lastSay:  map[string]time.Time{},
		pending:  map[string]*mirrorPending{},
	}
}

// setLastSayLocked 写入节流时间戳，并顺带按 TTL 清扫过期键（调用方须持 mu）。
// lastSay 的键含 taskID（"<taskID>:<kind>:<worker>"），任务/会话被删除后不会
// 再来播报，因此仍必须靠 TTL 淘汰，否则随任务/worker 组合无界增长。
func (m *taskSessionMirror) setLastSayLocked(key string, now time.Time) {
	ttl := 2 * mirrorThrottleWindow
	for k, ts := range m.lastSay {
		if now.Sub(ts) > ttl {
			delete(m.lastSay, k)
		}
	}
	m.lastSay[key] = now
}

// forgetTask 删除任务→会话路由缓存（任务/会话删除路径调用），
// 避免 bindings 随已删除任务只增不减。
func (s *Server) forgetTask(taskID int64) {
	if s == nil || s.mirror == nil || taskID <= 0 {
		return
	}
	s.mirror.mu.Lock()
	delete(s.mirror.bindings, taskID)
	s.mirror.mu.Unlock()
}

// forgetSession 删除所有指向该会话的路由缓存（会话删除路径调用）。
func (s *Server) forgetSession(sessionID int64) {
	if s == nil || s.mirror == nil || sessionID <= 0 {
		return
	}
	s.mirror.mu.Lock()
	for taskID, sid := range s.mirror.bindings {
		if sid == sessionID {
			delete(s.mirror.bindings, taskID)
		}
	}
	s.mirror.mu.Unlock()
}

// loadTaskSessionBindings 启动时从库加载已绑定的会话（sessions.task_id 非空）。
// 任一读取/Scan/迭代/关闭错误直接上抛，且一条也不装进缓存——绝不装半截路由。
func (s *Server) loadTaskSessionBindings() error {
	if s == nil || s.mirror == nil || s.m.pg == nil {
		return fmt.Errorf("session-mirror 未初始化")
	}
	rows, err := s.m.pg.Query(`SELECT id, task_id FROM sessions WHERE task_id IS NOT NULL`)
	if err != nil {
		log.Printf("[session-mirror] 加载任务会话绑定失败: %v", err)
		return err
	}
	defer rows.Close()
	type binding struct {
		sessID, taskID int64
	}
	var loaded []binding
	for rows.Next() {
		var b binding
		if err := rows.Scan(&b.sessID, &b.taskID); err != nil {
			log.Printf("[session-mirror] 解析任务会话绑定失败: %v", err)
			return err
		}
		loaded = append(loaded, b)
	}
	if err := rows.Err(); err != nil {
		log.Printf("[session-mirror] 迭代任务会话绑定失败: %v", err)
		return err
	}
	if err := rows.Close(); err != nil {
		log.Printf("[session-mirror] 关闭任务会话绑定游标失败: %v", err)
		return err
	}
	for _, b := range loaded {
		s.registerTaskSessionBinding(b.taskID, b.sessID)
	}
	if len(loaded) > 0 {
		log.Printf("[session-mirror] 已加载 %d 条任务会话绑定", len(loaded))
	}
	return nil
}

// registerTaskSessionBinding 登记/刷新一条绑定（首个为准的语义在 db.BindSessionTask，
// 这里的 map 只是路由缓存：同任务重复登记取先到者）。
func (s *Server) registerTaskSessionBinding(taskID, sessionID int64) {
	if taskID <= 0 || sessionID <= 0 {
		return
	}
	s.mirror.mu.Lock()
	defer s.mirror.mu.Unlock()
	if _, ok := s.mirror.bindings[taskID]; !ok {
		s.mirror.bindings[taskID] = sessionID
	}
}

// sessionForTask 取任务绑定的会话 id；缓存未命中回落查库一次（spawn 绑定走
// register，正常不会 miss；这里是兜底）。
func (s *Server) sessionForTask(taskID int64) (int64, bool) {
	s.mirror.mu.Lock()
	sessID, ok := s.mirror.bindings[taskID]
	s.mirror.mu.Unlock()
	if ok {
		return sessID, true
	}
	sess, err := s.m.pg.SessionByTask(taskID)
	if err != nil || sess == nil {
		return 0, false
	}
	s.registerTaskSessionBinding(taskID, sess.ID)
	return sess.ID, true
}

// bindSpawnedTaskToSession 会话内 spawn_task 的绑回：从 run ctx 解析发起会话，
// 绑定成功（或已是主任务）返回 (会话 id, 发起对话 id)；无会话上下文 / 绑不上
// 返回 (0,0)。
//
// 只认 chat 形态的调用：RunInfo.SessionID 是 "conv-<id>" 且 TaskID==0（任务引擎
// 内部的编排 spawn 没有 RunInfo 或带 TaskID，不走这条路）。
func (s *Server) bindSpawnedTaskToSession(ctx context.Context, taskID int64) (int64, int64) {
	ri := agent.RunInfoFrom(ctx)
	if ri.TaskID > 0 || ri.SessionID == "" {
		return 0, 0
	}
	convID, err := strconv.ParseInt(strings.TrimPrefix(ri.SessionID, "conv-"), 10, 64)
	if err != nil || convID <= 0 {
		return 0, 0
	}
	sess, err := s.m.pg.SessionByConversation(convID)
	if err != nil || sess == nil {
		return 0, 0
	}
	ok, err := s.m.pg.BindSessionTask(sess.ID, taskID)
	if err != nil {
		log.Printf("[session-mirror] 会话 %d 绑定任务 %d 失败: %v", sess.ID, taskID, err)
		return 0, 0
	}
	if !ok {
		// 已绑定别的任务：播报路由仍指向主任务会话（spawn 者可在正文里看到子任务号）。
		return sess.ID, convID
	}
	s.registerTaskSessionBinding(taskID, sess.ID)
	return sess.ID, convID
}

// announceSpawnedTask spawn 绑回后的第一条播报（任务号 + 目标），发言人取该
// 对话线程的 agent（谁 spawn 谁署名；查不到对话时以空发言人落库 —— admission
// 不校验发送方，空 = 平台播报）。
func (s *Server) announceSpawnedTask(sessionID, taskID, convID int64, description, goal string) {
	from := ""
	if conv, err := s.m.pg.GetConversation(convID); err == nil && conv != nil {
		from = conv.AgentKey
	}
	body := "【任务】#" + strconv.FormatInt(taskID, 10) + " 已创建并绑定本会话。\n" +
		"描述：" + strings.TrimSpace(description) + "\n目标：" + strings.TrimSpace(goal)
	s.say(sessionID, taskID, from, from, body)
}

// onEngineTaskActivity 是 engine.emitActivity 的镜像 hook：高信号活动按规则转成
// 会话消息。节流：同 (task, worker, kind) 在窗口内的后到者覆盖前待发者（保留最新
// 正文），窗口由 lastSay 时间戳判定 —— 简化合并不起定时器。
func (s *Server) onEngineTaskActivity(taskIDStr string, r db.Activity) {
	taskID, err := strconv.ParseInt(taskIDStr, 10, 64)
	if err != nil || taskID <= 0 {
		return
	}
	sessID, ok := s.sessionForTask(taskID)
	if !ok {
		return
	}
	body, baseKey, ok := mirrorDecision(r)
	if !ok {
		return
	}
	// 合并/节流键必须含 taskID：mirrorDecision 只给 "kind:worker"，若直接用它
	// 作 pending/lastSay 的键，不同任务的同 worker 同 kind 会共享同一个 entry，
	// 首次触发任务的 sessID/taskID 被定时器闭包捕获 ⇒ 任务 B 的正文发到任务 A
	// 的会话、B 会话丢播报。加 taskID 前缀后窗口只合并同一 (task, worker, kind)。
	key := fmt.Sprintf("%d:%s", taskID, baseKey)
	// A6 合并：窗口内同键正文累计，窗口结束一次冲刷成一条（去重、正文封顶）。
	// 节流（mirrorThrottleWindow）照旧管「上一条刚说过就别立刻再说」的高频类。
	now := time.Now()
	s.mirror.mu.Lock()
	if last, seen := s.mirror.lastSay[key]; seen && now.Sub(last) < mirrorThrottleWindow {
		entry, ok := s.mirror.pending[key]
		if !ok {
			entry = &mirrorPending{}
			s.mirror.pending[key] = entry
			key, sessID, taskID := key, sessID, taskID
			entry.timer = time.AfterFunc(mirrorMergeWindow, func() { s.flushMirrorPending(key, sessID, taskID, r.Worker) })
		}
		s.mirror.appendPendingLocked(key, entry, body)
		s.mirror.mu.Unlock()
		return
	}
	s.mirror.setLastSayLocked(key, now)
	s.mirror.mu.Unlock()
	s.say(sessID, taskID, r.Worker, r.Worker, body)
}

// appendPendingLocked 在合并窗口内累积一条正文；高频同键活动超上限时淘汰
// 最旧未决项、保留最新正文（调用方须持 mu）。
func (m *taskSessionMirror) appendPendingLocked(key string, entry *mirrorPending, body string) {
	if len(entry.bodies) < mirrorPendingBodyCap {
		entry.bodies = append(entry.bodies, body)
		return
	}
	copy(entry.bodies, entry.bodies[1:])
	entry.bodies[len(entry.bodies)-1] = body
	if entry.dropped == 0 {
		log.Printf("[mirror] 合并窗口正文条数达上限 %d，淘汰最旧项: key=%s", mirrorPendingBodyCap, key)
	}
	entry.dropped++
}

// flushMirrorPending 把合并窗口内的正文一次性播出去（A6 的窗口冲刷）。
func (s *Server) flushMirrorPending(key string, sessID, taskID int64, worker string) {
	s.mirror.mu.Lock()
	entry, ok := s.mirror.pending[key]
	if !ok {
		s.mirror.mu.Unlock()
		return
	}
	delete(s.mirror.pending, key)
	if entry.timer != nil {
		entry.timer.Stop()
	}
	s.mirror.setLastSayLocked(key, time.Now())
	bodies := entry.bodies
	s.mirror.mu.Unlock()
	// 去重 + 保序合并，总长封顶。
	seen := map[string]bool{}
	merged := ""
	for _, b := range bodies {
		if seen[b] {
			continue
		}
		seen[b] = true
		if merged != "" {
			merged += "\n·\n"
		}
		merged += b
		if len([]rune(merged)) >= mirrorBodyMaxRunes {
			merged = truncateRunes(merged, mirrorBodyMaxRunes)
			break
		}
	}
	if merged != "" {
		s.say(sessID, taskID, worker, worker, merged)
	}
}

// onEngineIntentClaim 是认领点的镜像 hook（engine.go runWorkerStep）：
// 「work#3 认领意图 #4：对 192.168.132.77 做端口探测」。认领是关键节点，不节流。
func (s *Server) onEngineIntentClaim(taskIDStr, workerKey string, intentID int64, summary string) {
	taskID, err := strconv.ParseInt(taskIDStr, 10, 64)
	if err != nil || taskID <= 0 || intentID <= 0 {
		return
	}
	sessID, ok := s.sessionForTask(taskID)
	if !ok {
		return
	}
	summary = strings.TrimSpace(summary)
	body := "认领意图 #" + strconv.FormatInt(intentID, 10)
	if summary != "" {
		body += "：" + truncateRunes(summary, 120)
	}
	s.say(sessID, taskID, workerKey, workerKey, body)
}

// say 写一条播报消息（best-effort）。kind 固定 note；from_agent 允许非成员
// （admission 只校验收件人）。
func (s *Server) say(sessionID, taskID int64, worker, from, body string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return
	}
	m := &db.SessionMessage{SessionID: sessionID, FromAgent: from, Kind: db.SessionMessageKindNote, Body: body}
	if _, err := s.m.pg.AddSessionMessage(m); err != nil {
		log.Printf("[session-mirror] session %d 播报失败（task %d worker %s）: %v", sessionID, taskID, worker, err)
	}
}

// mirrorDecision 是镜像的确定性规则：给定一条引擎活动，判定要不要播报与正文。
// 返回 (正文, 节流键后缀 "kind:worker", 是否播报)；调用方附加 taskID 前缀后
// 才作为 lastSay/pending 的合并键。高信号白名单：
//   - kind='result'（worker/planner 的轮次结论 —— capture.go 的收尾行）
//   - kind='tool_result' 且 tool='report_finding'（漏洞登记确认）
//   - kind='text' 且 worker='system' 且前缀【治理收尾】（任务终局判定播报，
//     0.14.6 B5 收口 v1 妥协——精确前缀匹配，不泛化 text 防洪水）
//
// 其余（thinking/tool_use/usage/round/progress/…）不进会话流。
func mirrorDecision(r db.Activity) (string, string, bool) {
	worker := strings.TrimSpace(r.Worker)
	switch r.Kind {
	case "result":
		if r.IsError {
			return "", "", false
		}
		body := truncateRunes(strings.TrimSpace(r.Summary), mirrorBodyMaxRunes)
		if body == "" {
			return "", "", false
		}
		return body, "result:" + worker, true
	case "tool_result":
		if r.Tool != "report_finding" || r.IsError {
			return "", "", false
		}
		body := strings.TrimSpace(r.Summary)
		if body == "" {
			return "", "", false
		}
		return "发现漏洞：" + truncateRunes(body, mirrorBodyMaxRunes), "finding:" + worker, true
	case "text":
		if worker == "system" && strings.HasPrefix(strings.TrimSpace(r.Summary), "【治理收尾】") {
			body := truncateRunes(strings.TrimSpace(r.Summary), mirrorBodyMaxRunes)
			if body == "" {
				return "", "", false
			}
			return body, "conclude:system", true
		}
	}
	return "", "", false
}
