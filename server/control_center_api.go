package server

// 控制中心只读聚合 API（D-10-W1，0.15.153）。
//
// 职责：面向控制中心只读视图，把 Supervisor / Plan DAG / Worker 池 / 预算近似 /
// 异常计数一次聚合返回（GET /api/control-center/summary?task={id}），并提供
// Plan DAG 游标分页（GET /api/control-center/tasks/{id}/dag）。
//
// 纪律：
//   - 只读聚合，不造第二真相源：所有分区直接读既有表/服务（Supervisor、
//     plan_nodes、worker_capabilities、exploration_nodes、llm_usage、exceptions）。
//   - 单分区降级：任一子数据源失败 → 该分区置 null 并在 errors[section] 记录错误，
//     不影响整体 HTTP 200 与其余分区返回。
//   - 查询有界：summary 单次最多 9 条 SQL（≤10，无 N+1）。
//   - 鉴权：挂在 Server.Handler() 的 requireAuth 中间件内，与 /api/tasks 同口径。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

const (
	ccDefaultDAGPageLimit = 50
	ccMaxDAGPageLimit     = 200
	ccMaxHistoryItems     = 20
)

// ── 响应 DTO ──────────────────────────────────────────────────────────────────

type ccSummaryResponse struct {
	TaskID        string              `json:"task_id"`
	ExpID         int64               `json:"exp_id"`
	GeneratedAt   time.Time           `json:"generated_at"`
	Supervisor    *ccSupervisorDTO    `json:"supervisor"`
	DAG           *ccDAGCountsDTO     `json:"dag"`
	WorkerPool    *ccWorkerPoolDTO    `json:"worker_pool"`
	Budget        *ccBudgetDTO        `json:"budget"`
	Exceptions    *ccExceptionsDTO    `json:"exceptions"`
	AutoProfile   *ccAutoProfileDTO   `json:"auto_profile"`
	DeletePending *ccDeletePendingDTO `json:"delete_pending"`
	Errors        map[string]string   `json:"errors,omitempty"`
}

type ccSupervisorTransitionDTO struct {
	From   SupervisorState `json:"from"`
	To     SupervisorState `json:"to"`
	Event  string          `json:"event"`
	Actor  string          `json:"actor"`
	Reason string          `json:"reason"`
	At     time.Time       `json:"at"`
}

type ccSupervisorDTO struct {
	State         SupervisorState             `json:"state"`
	EnteredAt     time.Time                   `json:"entered_at"`
	StaySeconds   int64                       `json:"stay_seconds"`
	RecentHistory []ccSupervisorTransitionDTO `json:"recent_history"`
}

type ccDAGCountsDTO struct {
	Pending    int `json:"pending"`
	InProgress int `json:"in_progress"`
	Completed  int `json:"completed"`
	Failed     int `json:"failed"`
	Skipped    int `json:"skipped"`
	Total      int `json:"total"`
}

type ccWorkerItemDTO struct {
	WorkerName        string   `json:"worker_name"`
	Capabilities      []string `json:"capabilities"`
	RunningIntentID   *int64   `json:"running_intent_id,omitempty"`
	LeaseExpiresAt    *string  `json:"lease_expires_at,omitempty"`
	LeaseRemainingSec *int64   `json:"lease_remaining_sec,omitempty"`
}

type ccWorkerPoolDTO struct {
	Workers      []ccWorkerItemDTO `json:"workers"`
	ActiveCount  int               `json:"active_count"`
	RunningCount int               `json:"running_count"`
}

type ccBudgetDTO struct {
	TokensUsed int64  `json:"tokens_used"`
	TokenLimit int64  `json:"token_limit"`
	Approx     bool   `json:"approx"`
	Source     string `json:"source"`
}

type ccExceptionsDTO struct {
	OpenCount          int `json:"open_count"`
	PendingReviewCount int `json:"pending_review_count"`
}

// ccAutoProfileDTO 是任务 AUTO 判定档的控制台面（AUTO-44 卡面第 2 条：
// 「控制台增加 AUTO 决策、深度、拓扑」——字段与详情视图 taskLevelView 同源，
// 现读 tasks 行，不做展示兜底）。
type ccAutoProfileDTO struct {
	DifficultyMode     string  `json:"difficulty_mode"`
	ExecutionDepth     string  `json:"execution_depth"`
	ExecutionDepthMode string  `json:"execution_depth_mode"`
	ResolvedTopology   string  `json:"resolved_topology"`
	AutoFallback       bool    `json:"auto_fallback"`
	AutoConfidence     float64 `json:"auto_confidence"`
}

// ccDeletePendingDTO 是删除待确认的控制台面（AUTO-44 卡面第 2 条：人工
// 审批仅在删除时出现——pending 计数按 task 维度现读 delete_approvals）。
type ccDeletePendingDTO struct {
	PendingCount int `json:"pending_count"`
}

type ccDAGNodeDTO struct {
	ID           int64           `json:"id"`
	NodeID       int64           `json:"node_id"`
	Kind         string          `json:"kind"`
	Status       string          `json:"status"`
	Priority     int             `json:"priority"`
	BudgetTokens int             `json:"budget_tokens"`
	MaxRetries   int             `json:"max_retries"`
	RetriesUsed  int             `json:"retries_used"`
	CheckpointID *int64          `json:"checkpoint_id,omitempty"`
	Version      int             `json:"version"`
	Payload      json.RawMessage `json:"payload"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

type ccDAGPageResponse struct {
	TaskID     string         `json:"task_id"`
	ExpID      int64          `json:"exp_id"`
	Items      []ccDAGNodeDTO `json:"items"`
	HasMore    bool           `json:"has_more"`
	NextBefore int64          `json:"next_before,omitempty"`
	Total      int            `json:"total"`
}

// ── 可替换的数据源函数表（生产走真实 PG/Supervisor，单测可注入单分区故障）─────

type ccDataSource struct {
	readSupervisor  func(ctx context.Context, t *Task) (*ccSupervisorDTO, error)
	readDAGCounts   func(ctx context.Context, t *Task) (*ccDAGCountsDTO, error)
	readWorkerPool  func(ctx context.Context, t *Task) (*ccWorkerPoolDTO, error)
	readBudget      func(ctx context.Context, t *Task) (*ccBudgetDTO, error)
	readExceptions  func(ctx context.Context, t *Task) (*ccExceptionsDTO, error)
	readAutoProfile func(ctx context.Context, t *Task) (*ccAutoProfileDTO, error)
	readDeletePend  func(ctx context.Context, t *Task) (*ccDeletePendingDTO, error)
}

func (s *Server) defaultCCDataSource() ccDataSource {
	return ccDataSource{
		readSupervisor:  s.ccReadSupervisor,
		readDAGCounts:   s.ccReadDAGCounts,
		readWorkerPool:  s.ccReadWorkerPool,
		readBudget:      s.ccReadBudget,
		readExceptions:  s.ccReadExceptions,
		readAutoProfile: s.ccReadAutoProfile,
		readDeletePend:  s.ccReadDeletePending,
	}
}

// ccReadAutoProfile 现读任务行的 AUTO 判定档（AUTO-06 落库面 → 控制台面；
// 行不存在按分区错误处理，不猜默认档——与 taskRowOf 同纪律）。
func (s *Server) ccReadAutoProfile(_ context.Context, t *Task) (*ccAutoProfileDTO, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("数据库未就绪")
	}
	id, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("任务 id 非法: %s", t.ID)
	}
	row, err := s.m.pg.GetTask(id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("任务行不存在: %s", t.ID)
	}
	return &ccAutoProfileDTO{
		DifficultyMode:     row.DifficultyMode,
		ExecutionDepth:     row.ExecutionDepth,
		ExecutionDepthMode: row.ExecutionDepthMode,
		ResolvedTopology:   row.ResolvedTopology,
		AutoFallback:       row.AutoFallback,
		AutoConfidence:     row.AutoConfidence,
	}, nil
}

// ccReadDeletePending 现读任务维度的 pending 删除审批计数（只数 pending——
// approved/consumed/expired/rejected 不占「待确认」）。
func (s *Server) ccReadDeletePending(_ context.Context, t *Task) (*ccDeletePendingDTO, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("数据库未就绪")
	}
	id, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil || id <= 0 {
		return nil, fmt.Errorf("任务 id 非法: %s", t.ID)
	}
	rows, err := s.m.pg.Query(
		`SELECT COUNT(*) FROM delete_approvals WHERE task_id=$1 AND status=$2`,
		id, db.DeleteApprovalPending,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &ccDeletePendingDTO{}
	if rows.Next() {
		if err := rows.Scan(&out.PendingCount); err != nil {
			return nil, err
		}
	}
	return out, rows.Err()
}

// ── HTTP 处理器 ───────────────────────────────────────────────────────────────

// controlCenterSummary 处理 GET /api/control-center/summary?task={id}。
func (s *Server) controlCenterSummary(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.URL.Query().Get("task"))
	if taskID == "" {
		writeErr(w, http.StatusBadRequest, "缺少必填查询参数 task")
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	resp := s.buildControlCenterSummary(r.Context(), t, s.defaultCCDataSource())
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) buildControlCenterSummary(ctx context.Context, t *Task, ds ccDataSource) ccSummaryResponse {
	resp := ccSummaryResponse{
		TaskID:      t.ID,
		ExpID:       t.ExpID,
		GeneratedAt: time.Now().UTC(),
	}
	errs := map[string]string{}

	if v, err := ds.readSupervisor(ctx, t); err != nil {
		errs["supervisor"] = err.Error()
	} else {
		resp.Supervisor = v
	}
	if v, err := ds.readDAGCounts(ctx, t); err != nil {
		errs["dag"] = err.Error()
	} else {
		resp.DAG = v
	}
	if v, err := ds.readWorkerPool(ctx, t); err != nil {
		errs["worker_pool"] = err.Error()
	} else {
		resp.WorkerPool = v
	}
	if v, err := ds.readBudget(ctx, t); err != nil {
		errs["budget"] = err.Error()
	} else {
		resp.Budget = v
	}
	if v, err := ds.readExceptions(ctx, t); err != nil {
		errs["exceptions"] = err.Error()
	} else {
		resp.Exceptions = v
	}
	// AUTO-44（卡面第 2 条）：AUTO 判定档与删除待确认进控制台摘要——
	// 与其余分区同款：单分区失败进 Errors 不拖垮整摘要。
	if v, err := ds.readAutoProfile(ctx, t); err != nil {
		errs["auto_profile"] = err.Error()
	} else {
		resp.AutoProfile = v
	}
	if v, err := ds.readDeletePend(ctx, t); err != nil {
		errs["delete_pending"] = err.Error()
	} else {
		resp.DeletePending = v
	}
	if len(errs) > 0 {
		resp.Errors = errs
	}
	return resp
}

// controlCenterTaskDAG 处理 GET /api/control-center/tasks/{id}/dag。
// 分页口径复用 ExplorationStore.ListByKindPage：before 游标（id < before）+
// limit + ORDER BY id DESC LIMIT limit+1 判断 has_more。
func (s *Server) controlCenterTaskDAG(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	if taskID == "" {
		writeErr(w, http.StatusBadRequest, "缺少任务 id")
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "数据库未就绪")
		return
	}

	var before int64
	if raw := strings.TrimSpace(r.URL.Query().Get("before")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "before 参数必须为非负整数")
			return
		}
		before = v
	}
	limit := ccDefaultDAGPageLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeErr(w, http.StatusBadRequest, "limit 参数必须为正整数")
			return
		}
		if v > ccMaxDAGPageLimit {
			v = ccMaxDAGPageLimit
		}
		limit = v
	}
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	if statusFilter != "" && !ccValidPlanNodeStatus(statusFilter) {
		writeErr(w, http.StatusBadRequest, "status 参数非法")
		return
	}

	var total int
	if err := s.m.pg.QueryRow(
		`SELECT COUNT(*) FROM plan_nodes WHERE exploration_id=$1 AND ($2 = '' OR status=$2)`,
		t.ExpID, statusFilter,
	).Scan(&total); err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("查询 DAG 总数失败: %v", err))
		return
	}

	rows, err := s.m.pg.Query(
		`SELECT id, node_id, kind, status, priority, budget_tokens,
		        max_retries, retries_used, checkpoint_id, version,
		        payload, created_at, updated_at
		   FROM plan_nodes
		  WHERE exploration_id=$1
		    AND ($2 = '' OR status=$2)
		    AND ($3 <= 0 OR id < $3)
		  ORDER BY id DESC
		  LIMIT $4`,
		t.ExpID, statusFilter, before, limit+1,
	)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("查询 DAG 节点失败: %v", err))
		return
	}
	defer rows.Close()

	items := make([]ccDAGNodeDTO, 0, limit)
	for rows.Next() {
		var item ccDAGNodeDTO
		var cpID sql.NullInt64
		var payload []byte
		if err := rows.Scan(
			&item.ID, &item.NodeID, &item.Kind, &item.Status, &item.Priority, &item.BudgetTokens,
			&item.MaxRetries, &item.RetriesUsed, &cpID, &item.Version,
			&payload, &item.CreatedAt, &item.UpdatedAt,
		); err != nil {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("扫描 DAG 节点失败: %v", err))
			return
		}
		if cpID.Valid {
			v := cpID.Int64
			item.CheckpointID = &v
		}
		if len(payload) > 0 {
			item.Payload = json.RawMessage(payload)
		} else {
			item.Payload = json.RawMessage(`{}`)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("遍历 DAG 节点失败: %v", err))
		return
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	var nextBefore int64
	if hasMore && len(items) > 0 {
		nextBefore = items[len(items)-1].ID
	}

	writeJSON(w, http.StatusOK, ccDAGPageResponse{
		TaskID:     t.ID,
		ExpID:      t.ExpID,
		Items:      items,
		HasMore:    hasMore,
		NextBefore: nextBefore,
		Total:      total,
	})
}

func ccValidPlanNodeStatus(s string) bool {
	switch s {
	case db.PlanNodePending, db.PlanNodeInProgress, db.PlanNodeCompleted, db.PlanNodeFailed, db.PlanNodeSkipped:
		return true
	}
	return false
}

// ── 五个只读子数据源（合计数 ≤ 9 条 SQL，无 N+1）──────────────────────────────

func (s *Server) ccReadSupervisor(ctx context.Context, t *Task) (*ccSupervisorDTO, error) {
	if s.m == nil {
		return nil, fmt.Errorf("manager 未就绪")
	}
	sup := s.m.Supervisor()
	if sup == nil {
		return nil, fmt.Errorf("supervisor 未就绪")
	}
	cur, err := sup.Current(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	enteredAt, err := sup.EnteredAt(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	hist, err := sup.History(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	if len(hist) > ccMaxHistoryItems {
		hist = hist[len(hist)-ccMaxHistoryItems:]
	}
	recent := make([]ccSupervisorTransitionDTO, 0, len(hist))
	for _, h := range hist {
		recent = append(recent, ccSupervisorTransitionDTO{
			From:   h.From,
			To:     h.To,
			Event:  h.Event,
			Actor:  h.Actor,
			Reason: h.Reason,
			At:     h.At,
		})
	}
	stay := int64(time.Since(enteredAt).Seconds())
	if stay < 0 {
		stay = 0
	}
	return &ccSupervisorDTO{
		State:         cur,
		EnteredAt:     enteredAt,
		StaySeconds:   stay,
		RecentHistory: recent,
	}, nil
}

func (s *Server) ccReadDAGCounts(_ context.Context, t *Task) (*ccDAGCountsDTO, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("数据库未就绪")
	}
	rows, err := s.m.pg.Query(
		`SELECT status, COUNT(*) FROM plan_nodes WHERE exploration_id=$1 GROUP BY status`,
		t.ExpID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := &ccDAGCountsDTO{}
	for rows.Next() {
		var st string
		var cnt int
		if err := rows.Scan(&st, &cnt); err != nil {
			return nil, err
		}
		switch st {
		case db.PlanNodePending:
			out.Pending = cnt
		case db.PlanNodeInProgress:
			out.InProgress = cnt
		case db.PlanNodeCompleted:
			out.Completed = cnt
		case db.PlanNodeFailed:
			out.Failed = cnt
		case db.PlanNodeSkipped:
			out.Skipped = cnt
		}
		out.Total += cnt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) ccReadWorkerPool(_ context.Context, t *Task) (*ccWorkerPoolDTO, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("数据库未就绪")
	}
	byName := map[string]*ccWorkerItemDTO{}

	// 查询 1：本任务注册的 worker 能力声明。
	capRows, err := s.m.pg.Query(
		`SELECT worker_name, capability FROM worker_capabilities WHERE task_id=$1 ORDER BY worker_name, capability`,
		t.ExpID,
	)
	if err != nil {
		return nil, err
	}
	defer capRows.Close()
	for capRows.Next() {
		var name, capName string
		if err := capRows.Scan(&name, &capName); err != nil {
			return nil, err
		}
		item, ok := byName[name]
		if !ok {
			item = &ccWorkerItemDTO{WorkerName: name, Capabilities: []string{}}
			byName[name] = item
		}
		item.Capabilities = append(item.Capabilities, capName)
	}
	if err := capRows.Err(); err != nil {
		return nil, err
	}

	// 查询 2：本任务 running 意图与租约剩余时间。
	runRows, err := s.m.pg.Query(
		`SELECT id, COALESCE(claimed_by, ''), lease_expires_at
		   FROM exploration_nodes
		  WHERE exploration_id=$1 AND kind=$2 AND state='running'
		  ORDER BY id`,
		t.ExpID, db.KindIntent,
	)
	if err != nil {
		return nil, err
	}
	defer runRows.Close()

	now := time.Now()
	runningCount := 0
	for runRows.Next() {
		var intentID int64
		var claimedBy string
		var leaseExp sql.NullTime
		if err := runRows.Scan(&intentID, &claimedBy, &leaseExp); err != nil {
			return nil, err
		}
		runningCount++
		name := claimedBy
		if name == "" {
			name = fmt.Sprintf("unclaimed#%d", intentID)
		}
		item, ok := byName[name]
		if !ok {
			item = &ccWorkerItemDTO{WorkerName: name, Capabilities: []string{}}
			byName[name] = item
		}
		idCopy := intentID
		item.RunningIntentID = &idCopy
		if leaseExp.Valid {
			ts := leaseExp.Time.UTC().Format(time.RFC3339)
			item.LeaseExpiresAt = &ts
			rem := int64(leaseExp.Time.Sub(now).Seconds())
			if rem < 0 {
				rem = 0
			}
			item.LeaseRemainingSec = &rem
		}
	}
	if err := runRows.Err(); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(byName))
	for k := range byName {
		names = append(names, k)
	}
	sort.Strings(names)
	workers := make([]ccWorkerItemDTO, 0, len(names))
	for _, name := range names {
		workers = append(workers, *byName[name])
	}
	return &ccWorkerPoolDTO{
		Workers:      workers,
		ActiveCount:  len(workers),
		RunningCount: runningCount,
	}, nil
}

func (s *Server) ccReadBudget(_ context.Context, t *Task) (*ccBudgetDTO, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("数据库未就绪")
	}
	used, err := s.m.pg.TotalTokensForTask(t.ID)
	if err != nil {
		return nil, err
	}
	var limit int64
	if v, ok, err := s.m.pg.GetSetting(TaskBudgetTokensSettingKey); err == nil && ok {
		if n, perr := strconv.ParseInt(strings.TrimSpace(v), 10, 64); perr == nil && n > 0 {
			limit = n
		}
	}
	return &ccBudgetDTO{
		TokensUsed: used,
		TokenLimit: limit,
		Approx:     true,
		Source:     "llm_usage_aggregate",
	}, nil
}

func (s *Server) ccReadExceptions(_ context.Context, t *Task) (*ccExceptionsDTO, error) {
	if s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("数据库未就绪")
	}
	rows, err := s.m.pg.Query(
		`SELECT status, COUNT(*)
		   FROM exceptions
		  WHERE task_id=$1 AND status IN ($2, $3)
		  GROUP BY status`,
		t.ExpID, db.ExceptionStatusOpen, db.ExceptionStatusPendingReview,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := &ccExceptionsDTO{}
	for rows.Next() {
		var st string
		var cnt int
		if err := rows.Scan(&st, &cnt); err != nil {
			return nil, err
		}
		switch st {
		case db.ExceptionStatusOpen:
			out.OpenCount = cnt
		case db.ExceptionStatusPendingReview:
			out.PendingReviewCount = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ── D-12-W3：异常列表与处置端点 ───────────────────────────────────────────────

type ccExceptionActionDTO struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Tier        int    `json:"tier"`
	AutoAllowed bool   `json:"auto_allowed"`
}

type ccExceptionItemDTO struct {
	ID                 int64                  `json:"id"`
	TaskID             int64                  `json:"task_id"`
	Kind               string                 `json:"kind"`
	Status             string                 `json:"status"`
	RaisedBy           string                 `json:"raised_by"`
	Payload            json.RawMessage        `json:"payload"`
	CreatedAt          time.Time              `json:"created_at"`
	DefaultDisposition string                 `json:"default_disposition"`
	Actions            []ccExceptionActionDTO `json:"actions"`
}

type ccExceptionListResponse struct {
	TaskID string               `json:"task_id"`
	ExpID  int64                `json:"exp_id"`
	Items  []ccExceptionItemDTO `json:"items"`
	Total  int                  `json:"total"`
}

type ccExceptionResolveRequest struct {
	Action string `json:"action"`
	Note   string `json:"note"`
}

type ccExceptionResolveReceipt struct {
	OK            bool   `json:"ok"`
	ExceptionID   int64  `json:"exception_id"`
	Action        string `json:"action"`
	ResolvedBy    string `json:"resolved_by"`
	Resolution    string `json:"resolution"`
	AuditRecorded bool   `json:"audit_recorded"`
	// CC-EXCEPTION-ACTION-VIS-1：异常锁已结算，但 Tier≤2 动作失败时如实回显，
	// 避免前端显示「已处置」而暂停/收尾实际未发生。
	ActionError string `json:"action_error,omitempty"`
}

// controlCenterTaskExceptions 处理 GET /api/control-center/tasks/{id}/exceptions。
// 返回本任务全部 open 异常，附带按类分层的动作清单（Tier 1/2 可自动，Tier 3 人工二次确认）。
func (s *Server) controlCenterTaskExceptions(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	if taskID == "" {
		writeErr(w, http.StatusBadRequest, "缺少任务 id")
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "数据库未就绪")
		return
	}
	open, err := s.m.pg.OpenByTask(t.ExpID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("查询异常列表失败: %v", err))
		return
	}
	items := make([]ccExceptionItemDTO, 0, len(open))
	for _, ex := range open {
		acts := ActionsFor(ex.Kind)
		actDTOs := make([]ccExceptionActionDTO, 0, len(acts))
		for _, a := range acts {
			actDTOs = append(actDTOs, ccExceptionActionDTO{
				ID:          a.Key,
				Label:       a.Label,
				Tier:        a.Tier,
				AutoAllowed: a.Tier <= 2,
			})
		}
		payload := ex.Payload
		if len(payload) == 0 {
			payload = json.RawMessage(`{}`)
		}
		// AUTO-30：default_disposition 改源 AutoRecoveryFor 六类自动恢复表
		//（人工类显示 human:delete_approvals——处置在专账，异常侧不审批）。
		disp := ""
		if pol, ok := AutoRecoveryFor(ex.Kind); ok {
			if pol.Human {
				disp = "human:" + pol.Redirect
			} else {
				disp = pol.Action
			}
		}
		items = append(items, ccExceptionItemDTO{
			ID:                 ex.ID,
			TaskID:             ex.TaskID,
			Kind:               ex.Kind,
			Status:             ex.Status,
			RaisedBy:           ex.RaisedBy,
			Payload:            payload,
			CreatedAt:          ex.CreatedAt,
			DefaultDisposition: disp,
			Actions:            actDTOs,
		})
	}
	writeJSON(w, http.StatusOK, ccExceptionListResponse{
		TaskID: t.ID,
		ExpID:  t.ExpID,
		Items:  items,
		Total:  len(items),
	})
}

// controlCenterResolveException 处理 POST /api/control-center/tasks/{id}/exceptions/{eid}/resolve。
// 复用 D-11-W4 原子先响应锁与 D-12-W2 处置语义；重复响应返回 409 Conflict。
func (s *Server) controlCenterResolveException(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	eidStr := strings.TrimSpace(r.PathValue("eid"))
	eid, err := strconv.ParseInt(eidStr, 10, 64)
	if taskID == "" || err != nil || eid <= 0 {
		writeErr(w, http.StatusBadRequest, "任务 id 或异常 id 非法")
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "数据库未就绪")
		return
	}
	var req ccExceptionResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体 JSON 非法")
		return
	}
	req.Action = strings.TrimSpace(req.Action)
	req.Note = strings.TrimSpace(req.Note)
	if req.Action == "" {
		writeErr(w, http.StatusBadRequest, "缺少必填字段 action")
		return
	}

	ex, err := s.m.pg.ExceptionByID(eid)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("查询异常失败: %v", err))
		return
	}
	if ex == nil || ex.TaskID != t.ExpID {
		writeErr(w, http.StatusNotFound, "异常不存在")
		return
	}

	var matched *ExceptionAction
	for _, a := range ActionsFor(ex.Kind) {
		if a.Key == req.Action {
			cp := a
			matched = &cp
			break
		}
	}
	if matched == nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("动作 %q 不属于异常类型 %q 的合法处置集", req.Action, ex.Kind))
		return
	}

	actor := runProfileOperator(r, s.jwtKey)
	resolution := fmt.Sprintf("manual:%s", req.Action)
	if req.Note != "" {
		resolution = fmt.Sprintf("manual:%s (%s)", req.Action, req.Note)
	}

	// cannot_judge_safely 的一次性授权/拒绝直接走 D-11-W4 原子先响应锁（含授权/恢复/审计）。
	if ex.Kind == db.ExceptionCannotJudgeSafely && (req.Action == "one_time_grant" || req.Action == "reject_action") {
		if err := s.engine.RespondTierCEscalation(eid, req.Action == "one_time_grant", actor); err != nil {
			if strings.Contains(err.Error(), "终态") {
				writeErr(w, http.StatusConflict, "该异常已被处理")
				return
			}
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if updated, gerr := s.m.pg.ExceptionByID(eid); gerr == nil && updated != nil {
			resolution = updated.Resolution
		}
		writeJSON(w, http.StatusOK, ccExceptionResolveReceipt{
			OK:            true,
			ExceptionID:   eid,
			Action:        req.Action,
			ResolvedBy:    actor,
			Resolution:    resolution,
			AuditRecorded: true,
		})
		return
	}

	// 其余异常：先用 ResolveException 原子 CAS 抢先响应锁并落审计，再按需执行既有 Tier 2 动作。
	if err := s.m.pg.ResolveException(eid, resolution, actor); err != nil {
		if strings.Contains(err.Error(), "终态") {
			writeErr(w, http.StatusConflict, "该异常已被处理")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var actionErr error
	if matched.Tier <= 2 {
		// CC-EXCEPTION-ACTION-VIS-2：所有 Tier≤2 动作都交给 ExecuteAction，
		// 不再只对三个 case 调用；未装配自动执行面的动作必须如实返回 action_error，
		// 不能因不在 switch 内而静默报「已处置」。
		actionErr = s.exceptionCenter().ExecuteAction(t, ex.Kind, req.Action)
	}
	actionErrMsg := ""
	if actionErr != nil {
		actionErrMsg = actionErr.Error()
		log.Printf("[control-center] 异常 %d 已结算但动作 %s 执行失败: %v", eid, req.Action, actionErr)
	}

	writeJSON(w, http.StatusOK, ccExceptionResolveReceipt{
		OK:            true,
		ExceptionID:   eid,
		Action:        req.Action,
		ResolvedBy:    actor,
		Resolution:    resolution,
		AuditRecorded: true,
		ActionError:   actionErrMsg,
	})
}

// ── D-10-W3：控制中心写操作 API（改档 / 暂停 / 恢复 / 中止）──────────────────

type ccActionReceipt struct {
	OK            bool   `json:"ok"`
	TaskID        string `json:"task_id"`
	Action        string `json:"action"`
	Actor         string `json:"actor"`
	AuditID       string `json:"audit_id,omitempty"`
	AuditRecorded bool   `json:"audit_recorded"`
}

// controlCenterTaskProfile 处理 POST /api/control-center/tasks/{id}/profile。
// 复用 D-03-W3 setTaskRunProfile 通道（含乐观锁与 run_profile 审计），不造第二入口。
func (s *Server) controlCenterTaskProfile(w http.ResponseWriter, r *http.Request) {
	s.setTaskRunProfile(w, r)
}

func (s *Server) controlCenterTaskPause(w http.ResponseWriter, r *http.Request) {
	s.controlCenterTaskAction(w, r, "pause")
}

func (s *Server) controlCenterTaskResume(w http.ResponseWriter, r *http.Request) {
	s.controlCenterTaskAction(w, r, "resume")
}

// controlCenterTaskAbort 处理 POST /api/control-center/tasks/{id}/abort。
// 人工中止必须真实收敛库状态（终态 failed + 残留意图清理 + 释放并发槽），
// 不能只 StopTask 拆内存运行时；不同步 Supervisor ABORTED（决策 #3-B）。
func (s *Server) controlCenterTaskAbort(w http.ResponseWriter, r *http.Request) {
	s.controlCenterTaskAction(w, r, "abort")
}

// abortTaskForControlCenter 把任务从 DB 权威状态收敛到 failed 终态，再拆运行时并
// 释放并发槽。先落库后 StopTask：哪怕运行时拆除失败，也不会重启复活或继续占槽；
// 任一前置/落库失败一律返回错误（fail-closed），调用方不得记假 OK 审计。
func (s *Server) abortTaskForControlCenter(t *Task) error {
	if t == nil || s.m == nil || s.m.pg == nil {
		return fmt.Errorf("数据库未就绪，无法中止任务")
	}
	if s.engine == nil {
		return fmt.Errorf("引擎未就绪，无法中止任务")
	}
	n, err := strconv.ParseInt(t.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("任务 id 不合法: %w", err)
	}
	pt, err := s.m.pg.GetTask(n)
	if err != nil {
		return fmt.Errorf("读取任务状态失败: %w", err)
	}
	if pt == nil || isTerminalStatus(pt.Status) {
		return fmt.Errorf("任务已是终态，无法中止")
	}
	// 与 pause/delete 同口径：concMu 下检查删除屏障并原子登记在途操作。
	// StopTask 会无条件清 deleting 屏障，删除进行中的 abort 必须先拒绝，
	// 否则会抹掉删除屏障让清理期里的任务操作逃逸。
	s.concMu.Lock()
	defer s.concMu.Unlock()
	if s.engine.IsDeleting(t.ID) || !s.engine.beginTaskOperation(t.ID) {
		return fmt.Errorf("任务正在删除，无法中止")
	}
	defer s.engine.decInflight(t.ID)
	// SetTaskStatusGuarded 是终态唯一 CAS 通道：won=false 表示其他路径先落终态。
	won, err := s.m.SetTaskStatusGuarded(t.ID, "failed")
	if err != nil {
		return fmt.Errorf("中止终态落库失败: %w", err)
	}
	if !won {
		return fmt.Errorf("任务已被其他路径落定终态")
	}
	// 终态落定后同步取消该任务的在途 main-agent chat turn（与 pause/delete 同口径）：
	// StopTask 只停引擎侧 planner/worker，不碰 chatCancel，漏这一步对话会继续跑。
	s.cancelTaskChat(t.ID, agent.AbortChatStoppedByUser)
	// 停掉 planner/worker/deadline 常驻 goroutine，清进程内状态，避免重启/重放复活。
	s.engine.StopTask(t.ID)
	s.engine.settleIntentsOnConclude(t, "控制中心人工中止：残留非终态意图统一 stopped")
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: "【人工中止】控制中心中止任务：终态记 failed，已释放运行时与并发槽"})
	go s.reconcileConcurrency()
	return nil
}

func (s *Server) controlCenterTaskAction(w http.ResponseWriter, r *http.Request, action string) {
	taskID := strings.TrimSpace(r.PathValue("id"))
	if taskID == "" {
		writeErr(w, http.StatusBadRequest, "缺少任务 id")
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil {
		writeErr(w, http.StatusNotFound, "任务不存在")
		return
	}
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "数据库未就绪")
		return
	}

	auditAction := "control_center.task_" + action
	switch action {
	case "abort":
		auditAction = "control_center.task_aborted"
		if err := s.abortTaskForControlCenter(t); err != nil {
			// 底层错误可能含表名/约束/连接信息：只落日志，固定文案回 409。
			log.Printf("[control-center] 中止失败（task=%s）: %v", t.ID, err)
			writeErr(w, http.StatusConflict, "任务中止未生效（状态已变或落库失败）")
			return
		}
	case "pause":
		auditAction = "control_center.task_paused"
		if _, err := s.applyTaskControl(t, "pause"); err != nil {
			log.Printf("[control-center] 暂停失败（task=%s）: %v", t.ID, err)
			writeErr(w, http.StatusConflict, "任务暂停未生效（状态已变或落库失败）")
			return
		}
	case "resume":
		auditAction = "control_center.task_resumed"
		if _, err := s.applyTaskControl(t, "resume"); err != nil {
			log.Printf("[control-center] 恢复失败（task=%s）: %v", t.ID, err)
			writeErr(w, http.StatusConflict, "任务恢复未生效（状态已变或落库失败）")
			return
		}
	default:
		writeErr(w, http.StatusBadRequest, "不支持的操作")
		return
	}

	actor := runProfileOperator(r, s.jwtKey)
	payload, _ := json.Marshal(map[string]any{
		"task_id": t.ID,
		"exp_id":  t.ExpID,
		"action":  action,
	})
	auditID, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Action:  auditAction,
		Actor:   actor,
		Source:  "control_center",
		Payload: payload,
	})
	// 动作已生效 ⇒ 审计失败是增值层故障：记日志 + 200 + audit_recorded=false，
	// 绝不能回 500 诱导前端重试（重试会撞 409，且动作本身只生效一次）。
	auditRecorded := err == nil
	if err != nil {
		log.Printf("[control-center] 审计写入失败（不回滚已生效动作，task=%s action=%s）: %v", t.ID, action, err)
	}
	writeJSON(w, http.StatusOK, ccActionReceipt{
		OK:            true,
		TaskID:        t.ID,
		Action:        action,
		Actor:         actor,
		AuditID:       auditID,
		AuditRecorded: auditRecorded,
	})
}
