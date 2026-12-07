package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const (
	maxTaskNameRunes           = 200
	maxTaskMetadataRequestSize = 16 << 10
)

// updateTaskMetadata changes list-only task metadata. It intentionally does not
// touch lifecycle state, scheduling, or the task's immutable description/goal.
// 任务难度（C-01B）也走这里：改的是 tasks.difficulty，下次派发现读该列（C-02），
// 不回写已有意图。JSON 字段是 task_difficulty，不是执行档的 difficulty。
// AUTO 档位（AUTO-06）：execution_depth / execution_topology 显式覆盖即用户
// 锁定（db 层翻 manual/直写 resolved）；运行中的 agent 不能调本 API（工具面
// 没有 task 元数据写工具），宿主侧自动调整走 db.ApplyTaskAutoDecision，不经过
// 这里。每次覆盖写审计事件 task_auto_profile_changed（old/new/source）。
func (s *Server) updateTaskMetadata(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("id")
	if _, ok := s.m.Task(taskID); !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTaskMetadataRequestSize)
	var request struct {
		Name              *string `json:"name"`
		Pinned            *bool   `json:"pinned"`
		TaskDifficulty    *string `json:"task_difficulty"`
		DifficultyReason  *string `json:"difficulty_reason"`
		TaskExecutionMode *string `json:"task_execution_mode"`
		ExecutionDepth    *string `json:"execution_depth"`
		ExecutionTopology *string `json:"execution_topology"`
	}
	if err := decode(r, &request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	if request.Name == nil && request.Pinned == nil && request.TaskDifficulty == nil && request.DifficultyReason == nil && request.TaskExecutionMode == nil && request.ExecutionDepth == nil && request.ExecutionTopology == nil {
		writeErr(w, http.StatusBadRequest, "至少需要提供 name、pinned、task_difficulty、difficulty_reason、task_execution_mode、execution_depth 或 execution_topology")
		return
	}
	if request.Name != nil {
		name := strings.TrimSpace(*request.Name)
		if name == "" {
			writeErr(w, http.StatusBadRequest, "任务名称不能为空")
			return
		}
		if utf8.RuneCountInString(name) > maxTaskNameRunes {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("任务名称最多 %d 个字符", maxTaskNameRunes))
			return
		}
		request.Name = &name
	}
	if request.TaskDifficulty != nil {
		level := strings.TrimSpace(*request.TaskDifficulty)
		if !agent.ValidDifficulty(level) {
			writeErr(w, http.StatusBadRequest, "task_difficulty 必须是 easy、medium、hard、expert 之一")
			return
		}
		request.TaskDifficulty = &level
	}
	if request.DifficultyReason != nil {
		reason := strings.TrimSpace(*request.DifficultyReason)
		request.DifficultyReason = &reason
	}
	if request.TaskExecutionMode != nil {
		mode, err := normalizeTaskExecutionMode(*request.TaskExecutionMode)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		request.TaskExecutionMode = &mode
	}
	if request.ExecutionDepth != nil {
		depth := strings.TrimSpace(*request.ExecutionDepth)
		if !db.ValidTaskExecutionDepth(depth) {
			writeErr(w, http.StatusBadRequest, "execution_depth 必须是 quick、standard、deep、comprehensive 之一")
			return
		}
		request.ExecutionDepth = &depth
	}
	if request.ExecutionTopology != nil {
		topo := strings.TrimSpace(*request.ExecutionTopology)
		if !db.ValidTaskExecutionTopology(topo) {
			writeErr(w, http.StatusBadRequest, "execution_topology 必须是 auto、single、delegated 之一")
			return
		}
		request.ExecutionTopology = &topo
	}
	oldLevel, oldReason, oldMode, _, _, _ := s.taskDifficultyOf(taskID)
	oldDepth, oldTopology := s.taskAutoProfileOf(taskID)
	task, err := s.m.UpdateTaskMetadata(taskID, db.TaskPatch{
		Name: request.Name, Pinned: request.Pinned,
		Difficulty: request.TaskDifficulty, DifficultyReason: request.DifficultyReason,
		ExecutionMode:  request.TaskExecutionMode,
		ExecutionDepth: request.ExecutionDepth, ExecutionTopology: request.ExecutionTopology,
	})
	if err != nil {
		if errors.Is(err, db.ErrTaskDifficultyInvalid) {
			writeErr(w, http.StatusBadRequest, "task_difficulty 必须是 easy、medium、hard、expert 之一")
			return
		}
		if errors.Is(err, db.ErrTaskExecutionModeInvalid) {
			writeErr(w, http.StatusBadRequest, "task_execution_mode 必须是 fast、balanced、super_heavy 之一；留空表示跟随难度")
			return
		}
		if errors.Is(err, db.ErrTaskExecutionDepthInvalid) || errors.Is(err, db.ErrTaskExecutionTopologyInvalid) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if task == nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	newRow := s.taskRowOf(taskID)
	newLevel, newReason, newMode := db.TaskDifficultyMedium, "", ""
	if newRow != nil {
		newLevel, newReason, newMode = newRow.Difficulty, newRow.DifficultyReason, newRow.ExecutionMode
	}
	s.auditTaskDifficulty(taskID, oldLevel, oldReason, newLevel, newReason)
	s.auditTaskExecutionMode(taskID, oldMode, newMode)
	// AUTO-06：执行深度/拓扑显式覆盖的变更留痕（old/new/source/reason）。
	s.auditTaskAutoProfile(taskID, map[string][2]string{
		"execution_depth":    {oldDepth, depthOf(newRow)},
		"execution_topology": {oldTopology, topologyOf(newRow)},
	})
	writeJSON(w, http.StatusOK, taskLevelView(taskDTO(task, s.resolvedTaskStatus(task)), task.Goal, task.Description, newRow))
}

// taskAutoProfileOf 现读任务的执行深度与拓扑（审计 old 值用；读不到给空串，
// 审计侧按「未知→新值」处理，不猜默认）。
func (s *Server) taskAutoProfileOf(taskID string) (depth, topology string) {
	row := s.taskRowOf(taskID)
	return depthOf(row), topologyOf(row)
}

func depthOf(row *db.Task) string {
	if row == nil {
		return ""
	}
	return row.ExecutionDepth
}

func topologyOf(row *db.Task) string {
	if row == nil {
		return ""
	}
	return row.ExecutionTopology
}

// taskRowOf 按 id 现读任务行；manager/库不可用或 id 非法返回 nil（调用方按
// 缺失处理，不猜默认档——与 taskDifficultyOf 的兜底不同，这里不做 medium 假设）。
func (s *Server) taskRowOf(taskID string) *db.Task {
	if s == nil || s.m == nil || s.m.pg == nil {
		return nil
	}
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	row, err := s.m.pg.GetTask(id)
	if err != nil {
		return nil
	}
	return row
}

// normalizeCreateTaskLevel 把创建请求里的 task_difficulty 收成存储指针。
// 空白 = 不传 = 默认 medium（nil）。非法值拒绝，不静默回落。
func normalizeCreateTaskLevel(raw string) (*string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil, nil
	}
	if !agent.ValidDifficulty(v) {
		return nil, errors.New("task_difficulty 必须是 easy、medium、hard、expert 之一")
	}
	return &v, nil
}

// normalizeCreateTaskExecutionMode 把创建请求里的 task_execution_mode 收成落库字符串。
// 空白 = 不覆盖 = 空串。非法值拒绝，不静默改成 balanced，也不写进 0.15.17 的 mode。
func normalizeCreateTaskExecutionMode(raw string) (string, error) {
	return normalizeTaskExecutionMode(raw)
}

// normalizeTaskExecutionMode 接受空串（跟随难度）和 fast/balanced/super_heavy。
// 空白折成空串。auto/simple/medium/hard 是执行档，在这里是非法值。
func normalizeTaskExecutionMode(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" || agent.ValidResourceMode(v) {
		return v, nil
	}
	return "", errors.New("task_execution_mode 必须是 fast、balanced、super_heavy 之一；留空表示跟随难度")
}

// taskLevelView 在任务 DTO 上附加已落库的任务难度、建议，以及资源模式与
// AUTO 判定档（AUTO-06：行读取统一收口到 db.Task 行参数，调用方各自现读）。
// 任务难度键名是 task_difficulty，不用 difficulty。
// 资源模式键名是 task_execution_mode，不用 mode：mode 仍是 0.15.17 执行档。
// default_execution_mode 是「难度 → 默认模式」；effective_execution_mode 是当前生效模式
// （有覆盖用覆盖，否则用默认）。都不把默认模式写回数据库。
// row 为 nil 时按 C-01B 原兜底口径（medium/空串），AUTO 档位给默认档形状
// （standard/auto/single/0/false）——展示兜底不写库。
func taskLevelView(dto TaskDTO, goal, description string, row *db.Task) map[string]any {
	raw, err := json.Marshal(dto)
	out := map[string]any{}
	if err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	stored, reason, executionMode := db.TaskDifficultyMedium, "", ""
	var grade, gradeSummary string
	var gradeScore *float64
	depth, depthMode, topo, resolved, mode := db.TaskExecutionDepthStandard, db.TaskAutoModeAuto, db.TaskExecutionTopologyAuto, db.TaskResolvedTopologySingle, db.TaskAutoModeAuto
	var confidence float64
	var fallback bool
	if row != nil {
		stored, reason, executionMode = row.Difficulty, row.DifficultyReason, row.ExecutionMode
		grade, gradeSummary, gradeScore = row.Grade, row.GradeSummary, row.GradeScore
		depth, depthMode, topo, resolved, mode = row.ExecutionDepth, row.ExecutionDepthMode, row.ExecutionTopology, row.ResolvedTopology, row.DifficultyMode
		confidence, fallback = row.AutoConfidence, row.AutoFallback
	}
	sug, why := agent.SuggestDifficulty(goal, description)
	out["task_difficulty"] = stored
	out["difficulty_reason"] = reason
	out["suggested_difficulty"] = sug
	out["suggested_difficulty_reason"] = why
	def := agent.DefaultExecutionMode(stored)
	eff := agent.ResolveProfile(stored, executionMode)
	out["task_execution_mode"] = executionMode
	out["default_execution_mode"] = string(def)
	out["effective_execution_mode"] = string(eff.Mode)
	// 复测范围和 oracle 只供展示。RequireOracle 为 true 也不拒绝人工复测。
	out["retest_scope"] = eff.RetestScope
	out["require_oracle"] = eff.RequireOracle
	// 评级在终态结算时写入。未评是空串和 null，不是 0 分。
	out["grade"] = grade
	out["grade_summary"] = gradeSummary
	out["grade_score"] = scoreJSON(gradeScore)
	// AUTO 判定档（AUTO-06 响应面）：卡面要求创建/修改响应回显判定结果。
	out["difficulty_mode"] = mode
	out["execution_depth"] = depth
	out["execution_depth_mode"] = depthMode
	out["execution_topology"] = topo
	out["resolved_topology"] = resolved
	out["auto_confidence"] = confidence
	out["auto_fallback"] = fallback
	// AUTO-41（Phase 2 完成条件「每个任务都带自动分类理由」）：auto_reason
	// 随详情视图回显（row.AutoReason 是 jsonb 原文——{"rationale":…}；行
	// 缺失时给空对象形状，展示兜底不写库）。
	if row != nil && len(row.AutoReason) > 0 {
		out["auto_reason"] = json.RawMessage(row.AutoReason)
	} else {
		out["auto_reason"] = json.RawMessage("{}")
	}
	return out
}

func (s *Server) taskDifficultyOf(taskID string) (level, reason, executionMode, grade, gradeSummary string, gradeScore *float64) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return db.TaskDifficultyMedium, "", "", "", "", nil
	}
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || id <= 0 {
		return db.TaskDifficultyMedium, "", "", "", "", nil
	}
	row, err := s.m.pg.GetTask(id)
	if err != nil || row == nil {
		return db.TaskDifficultyMedium, "", "", "", "", nil
	}
	return row.Difficulty, row.DifficultyReason, row.ExecutionMode, row.Grade, row.GradeSummary, row.GradeScore
}

// auditTaskDifficulty 在难度或理由真的变化时写审计链。
// 名称/置顶目前没有审计事件，这里只覆盖难度（卡面要求的变更留痕）。
// 写入失败只记日志：难度已经落库，不把审计故障倒成 500（与 monitor 配置保存同款）。
func (s *Server) auditTaskDifficulty(taskID, oldLevel, oldReason, newLevel, newReason string) {
	if oldLevel == newLevel && oldReason == newReason {
		return
	}
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"task_id":        taskID,
		"old_difficulty": oldLevel,
		"new_difficulty": newLevel,
		"old_reason":     oldReason,
		"new_reason":     newReason,
	})
	if err != nil {
		log.Printf("[task] 难度变更审计载荷编码失败 task=%s: %v", taskID, err)
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "tasks",
		Action:   "task.difficulty",
		Source:   "task-api",
		Reason:   fmt.Sprintf("任务 %s 难度 %s → %s", taskID, oldLevel, newLevel),
		Payload:  payload,
	}); err != nil {
		log.Printf("[task] 难度变更审计写入失败（难度已落库）task=%s: %v", taskID, err)
	}
}

// auditTaskExecutionMode 在资源模式覆盖真的变化时写审计链。
// 创建不记这条（与 task.difficulty 一样，只记修改）。空串表示跟随难度，原样进 payload。
// 写入失败只记日志，不把已落库的修改倒成 500。
func (s *Server) auditTaskExecutionMode(taskID, oldMode, newMode string) {
	if oldMode == newMode {
		return
	}
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"task_id":            taskID,
		"old_execution_mode": oldMode,
		"new_execution_mode": newMode,
	})
	if err != nil {
		log.Printf("[task] 资源模式审计载荷编码失败 task=%s: %v", taskID, err)
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "tasks",
		Action:   "task.execution_mode",
		Source:   "task-api",
		Reason:   fmt.Sprintf("任务 %s 资源模式 %s → %s", taskID, modeAuditLabel(oldMode), modeAuditLabel(newMode)),
		Payload:  payload,
	}); err != nil {
		log.Printf("[task] 资源模式审计写入失败（模式已落库）task=%s: %v", taskID, err)
	}
}

func modeAuditLabel(mode string) string {
	if mode == "" {
		return "跟随难度"
	}
	return mode
}

// auditTaskAutoProfile 在 AUTO 档位（执行深度/拓扑）真的变化时写审计事件
// task_auto_profile_changed（AUTO-06 卡面：old/new/source/reason）。changes
// 的字段 old==new 时剔除；全等则不写事件。写入失败只记日志：修改已落库，
// 不把审计故障倒成 500（与 task.difficulty 审计同款）。
func (s *Server) auditTaskAutoProfile(taskID string, changes map[string][2]string) {
	filtered := map[string]any{}
	for field, pair := range changes {
		if pair[0] == pair[1] {
			continue
		}
		filtered[field] = map[string]string{"old": pair[0], "new": pair[1]}
	}
	if len(filtered) == 0 {
		return
	}
	if s == nil || s.m == nil || s.m.pg == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"task_id": taskID,
		"source":  "operator",
		"changes": filtered,
	})
	if err != nil {
		log.Printf("[task] AUTO 档位审计载荷编码失败 task=%s: %v", taskID, err)
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "operator",
		ToolName: "tasks",
		Action:   "task_auto_profile_changed",
		Source:   "task-api",
		Reason:   fmt.Sprintf("任务 %s 用户显式覆盖 AUTO 档位（%d 项）", taskID, len(filtered)),
		Payload:  payload,
	}); err != nil {
		log.Printf("[task] AUTO 档位审计写入失败（修改已落库）task=%s: %v", taskID, err)
	}
}
