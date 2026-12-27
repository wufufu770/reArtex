package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const maxBatchControlIDs = 100

type taskControlResult struct {
	ID     string `json:"id"`
	Paused bool   `json:"paused"`
	Queued bool   `json:"queued"`
	Status string `json:"status"`
	// F1（方案 v9.2 §3.5）：resume 时带回当前 blocked 意图数——UI 据此提示
	// 「有 N 个被拦意图，是否一并重跑」。不带这个数，恢复后任务容易空转：
	// planner 派新方向，blocked 尾巴原地不动。pause 恒为 0。
	BlockedIntents int `json:"blocked_intents,omitempty"`
}

type intentControlResult struct {
	ID      int64             `json:"id"`
	State   string            `json:"state"`
	Deleted *db.IntentCleanup `json:"deleted,omitempty"`
}

// parsedTaskID carries one requested batch id together with whether it parsed.
// Invalid ids are kept rather than dropped so the response can name them.
type parsedTaskID struct {
	id    string
	valid bool
}

// normalizeBatchTaskIDs trims, canonicalizes and de-duplicates the ids of one
// batch request while preserving the caller's order. Shared by every batch
// endpoint so they agree on what counts as a duplicate.
func normalizeBatchTaskIDs(raw []string) []parsedTaskID {
	seen := map[string]bool{}
	seenInvalid := map[string]bool{}
	taskIDs := make([]parsedTaskID, 0, len(raw))
	for _, item := range raw {
		trimmed := strings.TrimSpace(item)
		id, valid := canonicalTaskID(trimmed)
		if !valid {
			if seenInvalid[trimmed] {
				continue
			}
			seenInvalid[trimmed] = true
			taskIDs = append(taskIDs, parsedTaskID{id: trimmed})
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		taskIDs = append(taskIDs, parsedTaskID{id: id, valid: true})
	}
	return taskIDs
}

type batchControlItem struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Status string `json:"status,omitempty"`
	Queued bool   `json:"queued,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (s *Server) resumeAdmissionMode(t *Task) string {
	if t == nil {
		return "resume"
	}
	lifecycle := t.lifecycleSnapshot()
	if lifecycle.QueueMode == "bootstrap" {
		return "bootstrap"
	}
	if lifecycle.FirstRunAt == 0 {
		goals, err := t.Store.ListByKind(db.KindGoal, 1)
		if err == nil && len(goals) == 0 {
			return "bootstrap"
		}
	}
	return "resume"
}

// applyTaskControl is shared by the single and batch endpoints. Task resume is
// deliberately limited to paused tasks; reruns and finding follow-ups use
// admitTask directly when they need to revive a terminal task.
func (s *Server) applyTaskControl(t *Task, action string) (taskControlResult, error) {
	return s.applyTaskControlWithCause(t, action, agent.AbortPausedByUser)
}

// autoPauseTaskOnLLMQuota 是「模型链耗尽 → 任务自动暂停」的引擎回调（v0.10.1，
// 用户拍板：额度用完 ⇒ 自动暂停等人手工恢复）。走人工暂停同一条控制链
// （取消在飞运行 + paused 落库 + 取消主控会话轮次），恢复仍是人工动作；
// 换配置时额度阻塞意图由 ReplaceTaskLLMProfiles 自动重开。
func (s *Server) autoPauseTaskOnLLMQuota(taskID string) {
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		return
	}
	if _, err := s.applyTaskControlWithCause(t, "pause", agent.AbortPausedByUser); err != nil {
		// 已暂停/终态/删除中——语义上都无需再暂停；记一条日志即可。
		log.Printf("[task] #%s 额度自动暂停未执行: %v", taskID, err)
		return
	}
	log.Printf("[task] #%s 因模型链耗尽自动暂停（等待人工恢复）", taskID)
}

// 暂停控制链的良性竞争性结果：语义上「已经达到无需再暂停」的状态，同步版
// autoPauseTaskOnLLMQuotaSync 据此判定暂停已落实（不是基础设施失败）。
var (
	errTaskDeletingCannotPause = errors.New("任务正在删除，无法控制")
	errTaskTerminalCannotPause = errors.New("终态任务不能执行暂停")
	errTaskAlreadyPaused       = errors.New("任务已经暂停")
)

// autoPauseTaskOnLLMQuotaSync 是 settleTask 额度分支的同步自动暂停：与异步版
// autoPauseTaskOnLLMQuota 复用同一条 applyTaskControlWithCause("pause") 控制链，
// 但把落库结果同步上抛，供 settleTask 在清 settling 前确认暂停已提交。
func (s *Server) autoPauseTaskOnLLMQuotaSync(taskID string) error {
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		return fmt.Errorf("task %s not found", taskID)
	}
	if _, err := s.applyTaskControlWithCause(t, "pause", agent.AbortPausedByUser); err != nil {
		switch {
		case errors.Is(err, errTaskAlreadyPaused), errors.Is(err, errTaskTerminalCannotPause), errors.Is(err, errTaskDeletingCannotPause):
			// 已被异步回调/人工先暂停、或已终态/删除中：无需再暂停，收尾门可安全清除。
			return nil
		default:
			return err
		}
	}
	log.Printf("[task] #%s 因模型链耗尽同步自动暂停（等待人工恢复）", taskID)
	return nil
}

func (s *Server) applyTaskControlWithCause(t *Task, action string, pauseCause error) (taskControlResult, error) {
	// F1（方案 v9.2 §3.5）：成功与失败都落显式日志。此前失败静默（错误只进
	// HTTP 409 body）——用户点「重新开始」没生效时服务端一条日志都没有，排障
	// 无从下手（2026-11-08 任务 #1 现场）。单点包裹覆盖 pause/resume 全部分支。
	out, err := s.applyTaskControlInner(t, action, pauseCause)
	if err != nil {
		log.Printf("[task] #%s %s 失败: %v", t.ID, action, err)
		return out, err
	}
	log.Printf("[task] #%s %s%s", t.ID,
		map[string]string{"pause": "已暂停", "resume": "已继续"}[action],
		resumeBlockedSuffix(out))
	return out, nil
}

// resumeBlockedSuffix 是 resume 成功日志的补充段：blocked 尾巴数（0 不打）。
func resumeBlockedSuffix(out taskControlResult) string {
	if out.BlockedIntents > 0 {
		return fmt.Sprintf("（另有 %d 个 blocked 意图未重跑）", out.BlockedIntents)
	}
	return ""
}

func (s *Server) applyTaskControlInner(t *Task, action string, pauseCause error) (taskControlResult, error) {
	if t == nil {
		return taskControlResult{}, fmt.Errorf("task not found")
	}
	out := taskControlResult{ID: t.ID}
	switch action {
	case "pause":
		s.concMu.Lock()
		defer s.concMu.Unlock()
		current, exists := s.m.Task(t.ID)
		if !exists || current != t || s.engine.IsDeleting(t.ID) {
			return out, errTaskDeletingCannotPause
		}
		if !s.engine.beginTaskOperation(t.ID) {
			return out, errTaskDeletingCannotPause
		}
		defer s.engine.decInflight(t.ID)
		lifecycle := t.lifecycleSnapshot()
		if isTerminalStatus(lifecycle.Status) {
			return out, errTaskTerminalCannotPause
		}
		if lifecycle.Paused {
			return out, errTaskAlreadyPaused
		}
		wasQueued := lifecycle.Queued
		wasEnginePaused := s.engine.IsPaused(t.ID)
		if pauseCause == nil {
			pauseCause = agent.AbortPausedByUser
		}
		s.engine.Pause(t.ID, pauseCause)
		if err := s.m.ApplyTaskPause(t.ID); err != nil {
			if !wasEnginePaused && !wasQueued {
				s.engine.Resume(t)
			}
			return out, err
		}
		// Main Agent is independently cancellable. Only cancel its current turn
		// after the persistent pause commits, so a failed control request is fully
		// compensated and does not lose an otherwise valid conversation turn.
		s.cancelTaskChat(t.ID, agent.AbortChatPausedWithTask)
		out.Paused, out.Status = true, "paused"
		go s.reconcileConcurrency()
	case "resume":
		queued, err := s.admitPausedTask(t)
		if err != nil {
			return out, err
		}
		out.Queued = queued
		out.Status = map[bool]string{true: "queued", false: "running"}[queued]
		// A2b（0.15.42，v0.15.11 交接实锤）：用户要它跑 = 清除软截止（若有）。
		// 旧版 resume 不清 drain：任务显示「已恢复」但 planner/claim 双闸仍在，
		// 用户看到的还是卡死——误导源之一。幂等：未 drain 时零副作用。
		if s.engine.Drained(t.ID) {
			s.engine.Drain(t.ID, false)
		}
		// LOOP-TRIG-1：恢复已放行后，把暂停期间停泊的 agent 触发事件投递出去。
		// 失败路径在上面已提前 return；每 tick 的 sweep 是同一出口的兜底
		// （队列弹出后重复调用是空操作）。
		if taskID, perr := strconv.ParseInt(t.ID, 10, 64); perr == nil {
			s.drainParkedTriggers(taskID)
		}
		// LOOP-WAKE-1：恢复已真正放行后，把暂停期间积压的会话接力唤醒投递出去。
		// queued=true 时引擎仍暂停（并发满只入队），等 startAdmittedTask 拿到
		// 运行槽并 engine.Resume 后再 drain（那里已接同一出口）。
		if !queued {
			s.drainPausedSessionWakes(t.ID)
		}
		// F1 语义补全：恢复成功后统计 blocked 尾巴数带回 UI。计数失败不阻塞
		// 恢复本身（best-effort——它只是提示，不是恢复链路的组成部分）。
		if t.Store != nil {
			if n, cerr := t.Store.CountIntentsInState("blocked"); cerr == nil && n > 0 {
				out.BlockedIntents = n
			}
		}
	default:
		return out, fmt.Errorf("action must be pause|resume")
	}
	return out, nil
}

// intentSummaryOf 取意图 payload 里的 summary,供删除通知在意图节点消失(真删除)前留档。
func intentSummaryOf(n *db.Node) string {
	if n == nil {
		return ""
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok {
			return s
		}
	}
	return ""
}

func (s *Server) applyIntentControl(ctx context.Context, t *Task, iid int64, action, reason, mode string) (intentControlResult, error) {
	out := intentControlResult{ID: iid}
	node, err := t.Store.GetNode(iid)
	if err != nil {
		return out, err
	}
	if node == nil {
		if inherited, sourceErr := t.Store.GetNodeWithSources(iid); sourceErr == nil && inherited != nil && inherited.Inherited {
			return out, fmt.Errorf("继承意图为只读，不能控制")
		}
		return out, fmt.Errorf("intent not found")
	}
	if node.Kind != db.KindIntent {
		return out, fmt.Errorf("node is not an intent")
	}
	switch action {
	case "pause":
		if node.State != "running" {
			return out, fmt.Errorf("仅运行中的意图可以暂停")
		}
		if err := s.engine.ControlWork(ctx, iid, "pause"); err != nil {
			return out, err
		}
		out.State = "paused"
	case "resume":
		if node.State != "paused" {
			return out, fmt.Errorf("仅已暂停的意图可以恢复")
		}
		changed, err := t.Store.CompareAndSetIntentState(iid, "paused", "open")
		if err != nil {
			return out, err
		}
		if !changed {
			return out, fmt.Errorf("%w: 意图不再是 paused 状态", db.ErrIntentStateConflict)
		}
		t.Notify()
		out.State = "open"
	case "cancel":
		// 删除支持两种模式:
		//   soft(默认,假删除):意图停到 state='deleted'、删除原因记入 delete_reason 字段,
		//     保留意图节点与全部产出/血缘,不再在图上另挂 fact。
		//   hard(真删除):物理删除该意图及"仅由它支撑"的独占子孙节点(级联到叶子),避免留下
		//     孤立数据;共享节点、goal、任务根事实保留。
		// 两种模式都用 cancelled 触发告知 planner(意图内容 + 删除原因),让它据此重规划。
		if node.State != "running" && node.State != "paused" && node.State != "open" {
			return out, fmt.Errorf("仅待领/运行中/已暂停的意图可以删除")
		}
		reason = strings.TrimSpace(reason)
		if reason == "" {
			return out, fmt.Errorf("请填写删除原因")
		}
		if node.State == "running" {
			if err := s.engine.ControlWork(ctx, iid, "cancel"); err != nil {
				return out, err
			}
		}
		summary := intentSummaryOf(node)
		if mode == "hard" {
			cleanup, err := t.Store.CancelIntent(iid)
			if err != nil {
				return out, err
			}
			s.cancelWorkerSide(t.ID, t.ExpID, iid)
			t.NotifyCancelled(iid, summary, reason)
			out.Deleted = &cleanup
			out.State = "" // 节点已删除,前端据 Deleted 从列表移除
		} else {
			if _, err := t.Store.SoftDeleteIntent(iid, reason); err != nil {
				return out, err
			}
			s.cancelWorkerSide(t.ID, t.ExpID, iid)
			t.NotifyCancelled(iid, summary, reason)
			out.State = db.StateIntentDeleted
		}
	default:
		return out, fmt.Errorf("action must be pause|resume|cancel")
	}
	return out, nil
}

func (s *Server) controlTasksBatch(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	var req struct {
		TaskIDs []string `json:"task_ids"`
		Action  string   `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "bad json: "+err.Error())
		return
	}
	if req.Action != "pause" && req.Action != "resume" {
		writeErr(w, 400, "action must be pause|resume")
		return
	}
	taskIDs := normalizeBatchTaskIDs(req.TaskIDs)
	if len(taskIDs) == 0 || len(taskIDs) > maxBatchControlIDs {
		writeErr(w, 400, fmt.Sprintf("task_ids 数量必须为 1-%d", maxBatchControlIDs))
		return
	}
	items := make([]batchControlItem, 0, len(taskIDs))
	for _, parsed := range taskIDs {
		item := batchControlItem{ID: parsed.id}
		if !parsed.valid {
			item.Error = "bad task id"
			items = append(items, item)
			continue
		}
		t, ok := s.m.Task(parsed.id)
		if !ok {
			item.Error = "task not found"
			items = append(items, item)
			continue
		}
		result, err := s.applyTaskControl(t, req.Action)
		if err != nil {
			item.Error = err.Error()
		} else {
			item.OK, item.Status, item.Queued = true, result.Status, result.Queued
		}
		items = append(items, item)
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// taskSettle 人工有序收尾（方案 v3 缺陷 C7）：走完整 settle 时序落终态，
// 区别于硬 cancel（control=pause）。已终态/删除中 → 409。
func (s *Server) taskSettle(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "任务 id 不合法")
		return
	}
	t, exists := s.m.Task(strconv.FormatInt(id, 10))
	if !exists || t == nil {
		writeErr(w, 404, "任务不存在")
		return
	}
	if !s.engine.SettleOrderly(t) {
		writeErr(w, 409, "任务已处于终态或正在删除，无法收尾")
		return
	}
	writeJSON(w, 202, map[string]any{"ok": true, "task_id": t.ID})
}
