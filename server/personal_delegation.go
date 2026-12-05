package server

// J-03（0.15.221）委派生命周期状态机（确定性迁移）。
//
// 纪律（卡面口径）：
//   - 迁移只允许迁移表列出的边，其余一律拒绝并记审计链（拒绝也是事实）；
//   - 状态迁移只由确定性代码触发（engine 事件镜像 / 复测结论 / 人工操作），
//     LLM 不在任何写入路径；
//   - completed ≠ verified：复测未通过（无 reproduced=true 的复测结论）不得
//     标 verified——沿用复测结论三态 reproduced/fixed/inconclusive 的口径；
//   - reported / failed 为终态，不可再迁出；任意非终态可进 failed（原因必填）；
//   - 每次成功迁移写一条 events 行（委派时间线的数据源），同时落审计链。

import (
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/Autumn-27/artex/db"
)

// delegationTransitions 是委派状态迁移表（边显式列出，表外一律拒绝）。
// created → planned → queued → running → completed → verified → reported 是主链；
// running ↔ blocked 是阻塞/恢复；任意非终态 → failed。created/planned/queued 允许
// 直跳 running：委派的执行载体是现有 engine，任务可能在委派登记之前已在跑
// （镜像现实，不是放水——反向跳（如 reported → running）仍然不存在）。
var delegationTransitions = map[string][]string{
	"created":   {"planned", "queued", "running", "blocked", "failed"},
	"planned":   {"queued", "running", "blocked", "failed"},
	"queued":    {"running", "blocked", "failed"},
	"running":   {"blocked", "completed", "failed"},
	"blocked":   {"running", "completed", "failed"},
	"completed": {"verified", "failed"},
	"verified":  {"reported", "failed"},
	"reported":  {},
	"failed":    {},
}

// DelegationStateValid 报告状态是否在状态机集合内（CHECK 约束之外的 app 层枚举）。
func DelegationStateValid(state string) bool {
	_, ok := delegationTransitions[state]
	return ok
}

// delegationTaskID 把委派关联的活任务读出来（task_id 无外键，读是唯一锚）。
// 返回 (taskID, ok)；委派没挂任务或任务已删除时 ok=false。
func delegationTaskExists(pg *db.DB, taskID int64) bool {
	if taskID <= 0 {
		return false
	}
	var expID int64
	err := pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&expID)
	return err == nil
}

// delegationHasPassedRetest 报告委派任务是否存在 reproduced=true 的复测结论
// （completed → verified 的确定性证据门；复测未通过就到不了 verified）。
func delegationHasPassedRetest(pg *db.DB, taskID int64) (bool, error) {
	var n int
	err := pg.QueryRow(`
SELECT COUNT(*) FROM finding_retests fr
JOIN findings f ON f.id=fr.finding_id
WHERE f.task_id=$1 AND fr.reproduced IS TRUE`, taskID).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// TransitionDelegation 是委派状态的唯一写入点（确定性迁移）。
// 非法迁移返回错误并落审计（delegation_transition_rejected）；合法迁移 UPDATE +
// 写 events 时间线行 + 落审计（delegation_state_changed）。to=failed 时 reason 必填。
func TransitionDelegation(pg *db.DB, id int64, to string, reason string) error {
	g, err := pg.GetDelegation(id)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("委派不存在")
	}
	if !DelegationStateValid(to) {
		return fmt.Errorf("非法委派状态: %q", to)
	}
	from := g.State
	allowed := false
	for _, nxt := range delegationTransitions[from] {
		if nxt == to {
			allowed = true
			break
		}
	}
	if !allowed {
		_, _ = pg.AppendAuditEvent(db.AuditEvent{
			Actor:    "owner",
			ToolName: "personal_delegation",
			Action:   "delegation_transition_rejected",
			Reason:   fmt.Sprintf("非法迁移 %s -> %s（不在迁移表）", from, to),
			Source:   "personal",
			Payload:  mustJSONValue(map[string]any{"delegation_id": id, "from": from, "to": to}),
		})
		return fmt.Errorf("非法状态迁移 %s -> %s（迁移表外一律拒绝）", from, to)
	}
	if to == "failed" && reason == "" {
		return fmt.Errorf("进 failed 原因必填（异常委派必须可追溯）")
	}
	if to == "verified" {
		// 复测证据门：委派必须挂着活任务且该任务有 reproduced=true 的复测结论。
		if g.TaskID == nil || !delegationTaskExists(pg, *g.TaskID) {
			return fmt.Errorf("到不了 verified：委派没有关联的活任务，无复测证据")
		}
		passed, err := delegationHasPassedRetest(pg, *g.TaskID)
		if err != nil {
			return fmt.Errorf("复测证据读取失败，按未通过处理（fail-closed）: %w", err)
		}
		if !passed {
			return fmt.Errorf("到不了 verified：复测未通过（无 reproduced=true 的复测结论）——委派停在 completed")
		}
	}
	if _, err := pg.Exec(`UPDATE delegations SET state=$2, updated_at=now() WHERE id=$1`, id, to); err != nil {
		return err
	}
	payload := map[string]any{"delegation_id": id, "from": from, "to": to, "reason": reason}
	if _, err := pg.RecordPersonalEvent("delegation_transition", g.ProjectID, g.TaskID, mustJSONValue(payload)); err != nil {
		log.Printf("[personal] 委派 %d 迁移时间线落库失败: %v", id, err)
	}
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "owner",
		ToolName: "personal_delegation",
		Action:   "delegation_state_changed",
		Reason:   reason,
		Source:   "personal",
		Payload:  mustJSONValue(payload),
	}); err != nil {
		log.Printf("[personal] 委派 %d 迁移审计落链失败: %v", id, err)
	}
	return nil
}

// SyncDelegationFromTask 把委派状态镜像到任务的确定性事实（engine 事件驱动口径；
// 由委派详情读面调用——读时同步是确定性代码，不是 LLM 判断）。只沿迁移表向前，
// 不回退、不猜：任务终态（done→completed / failed|timeout→failed）与暂停（→blocked）
// 之外的事实不搬。同步失败只留日志（镜像失败不改变委派自身状态）。
func SyncDelegationFromTask(pg *db.DB, g *db.Delegation) {
	if g == nil || g.TaskID == nil || g.ProjectID == nil {
		return
	}
	if _, ok := delegationTransitions[g.State]; !ok || len(delegationTransitions[g.State]) == 0 {
		return // 终态不镜像
	}
	var status string
	if err := pg.QueryRow(`SELECT status FROM tasks WHERE id=$1 AND deleted_at IS NULL`, *g.TaskID).Scan(&status); err != nil {
		return // 任务不存在/删除：不动委派（事实记录存活期长于任务）
	}
	var to string
	switch status {
	case "done":
		to = "completed"
	case "failed", "timeout":
		to = "failed"
	case "paused":
		to = "blocked"
	default:
		return
	}
	if to == g.State {
		return // 已是目标状态，无事可做（blocked→blocked 等不在迁移表里）
	}
	if err := TransitionDelegation(pg, g.ID, to, "engine 镜像：任务状态 "+status); err != nil {
		log.Printf("[personal] 委派 %d 镜像任务状态 %s 失败: %v", g.ID, status, err)
	}
}

// delegationTimelineRow 是时间线的一行（状态事实或事件事实）。
type delegationTimelineRow struct {
	At        time.Time       `json:"at"`
	Kind      string          `json:"kind"` // state | event
	State     string          `json:"state,omitempty"`
	EventType string          `json:"event_type,omitempty"`
	From      string          `json:"from,omitempty"`
	To        string          `json:"to,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// DelegationTimeline 拼委派的完整时间线：创建 → 迁移事件（events 表按时间正序）
// → 当前状态。全部来自确定性事实，无推测项。
func DelegationTimeline(pg *db.DB, g *db.Delegation) ([]delegationTimelineRow, error) {
	rows := []delegationTimelineRow{{At: g.CreatedAt, Kind: "state", State: "created"}}
	var taskID int64
	if g.TaskID != nil {
		taskID = *g.TaskID
	}
	var projID int64
	if g.ProjectID != nil {
		projID = *g.ProjectID
	}
	events, err := pg.ListPersonalEvents(db.PersonalEventQuery{ProjectID: projID, TaskID: taskID, Limit: 200})
	if err != nil {
		return nil, err
	}
	for _, e := range events {
		if e.EventType != "delegation_transition" {
			continue
		}
		var p struct {
			DelegationID int64  `json:"delegation_id"`
			From         string `json:"from"`
			To           string `json:"to"`
			Reason       string `json:"reason"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil || p.DelegationID != g.ID {
			continue // 其它委派的迁移（同项目/同任务复核时不收）
		}
		rows = append(rows, delegationTimelineRow{
			At: e.CreatedAt, Kind: "event", EventType: e.EventType,
			From: p.From, To: p.To, Reason: p.Reason, Payload: e.Payload,
		})
	}
	rows = append(rows, delegationTimelineRow{At: g.UpdatedAt, Kind: "state", State: g.State})
	return rows, nil
}
