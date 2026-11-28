package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 监督器 PG 持久化（D-01B，0.15.126）：把 D-01A 的内存状态机落到
// explorations.supervisor_state / supervisor_history，进程重启状态不丢。
//
// 纪律（与 memStore 逐条对齐）：
//   - mutate 在同一事务里 SELECT ... FOR UPDATE 行锁读态 → decide → 校验转移表 →
//     写态 + 写历史，防并发迁移（memStore 用互斥锁，这里是行锁）。
//   - 终态只进不出 / 非法迁移拒绝且状态不变 / Noop 不写历史——全部复用
//     TransitionAllowed 在 store 层再校验一遍（decide 回调里已校验一次，双保险）。
//   - taskID 是 tasks.id（字符串形态）；explorations 通过 tasks.exploration_id
//     解析——监督器的键面是任务，存储的键面是探索（1:1），两套 id 不混用。
//   - 没见过的任务 load 返回 PREPARING + 零值时间（列默认值语义，与内存一致）；
//     任务行不存在时 mutate 报错（fail-closed：历史无法挂靠，不猜）。
//   - 引擎事件接线不在本批（D-01A 起声明为下一批、默认关闭）；本批只交付
//     装配就绪的持久化 store 与恢复语义。

// pgSupervisorStore 是 supervisorStore 的 PostgreSQL 实现（explorations 行 +
// supervisor_history 表，DDL 见 db/schema_plan_dag.sql）。
type pgSupervisorStore struct {
	pg  *db.DB
	now func() time.Time
}

// NewDatabaseSupervisor 返回落库的监督器：状态与迁移历史写 PostgreSQL，
// 重启后按库内状态恢复。pg 为 nil 时回退内存实现（单机无库形态）。
func NewDatabaseSupervisor(pg *db.DB) *Supervisor {
	if pg == nil {
		return NewMemorySupervisor()
	}
	return newSupervisor(&pgSupervisorStore{pg: pg, now: time.Now}, time.Now)
}

// resolveExploration 把任务 id（字符串形态）解析成探索 id。任务不存在（含已删）
// 返回 0——load 语义按「没见过」处理，mutate 语义按错误处理。
func (s *pgSupervisorStore) resolveExploration(taskID string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(taskID), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("任务 id %q 不可解析", taskID)
	}
	var expID int64
	err = s.pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL`, id).Scan(&expID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if expID <= 0 {
		return 0, fmt.Errorf("任务 %s 没有探索", taskID)
	}
	return expID, nil
}

func (s *pgSupervisorStore) load(_ context.Context, taskID string) (SupervisorState, time.Time, error) {
	expID, err := s.resolveExploration(taskID)
	if err != nil {
		return "", time.Time{}, err
	}
	if expID <= 0 {
		// 没见过的任务：PREPARING + 零值时间，与 memStore.ensure 的语义一致。
		return SupPreparing, time.Time{}, nil
	}
	var st SupervisorState
	var entered sql.NullTime
	if err := s.pg.QueryRow(`SELECT supervisor_state, supervisor_state_entered_at
		FROM explorations WHERE id=$1`, expID).Scan(&st, &entered); err != nil {
		return "", time.Time{}, err
	}
	if !st.Valid() {
		return "", time.Time{}, fmt.Errorf("探索 %d 的监督器状态 %q 不合法", expID, string(st))
	}
	return st, entered.Time, nil
}

func (s *pgSupervisorStore) mutate(ctx context.Context, taskID string, decide func(SupervisorState) TransitionDecision) (TransitionDecision, error) {
	expID, err := s.resolveExploration(taskID)
	if err != nil {
		return TransitionDecision{}, err
	}
	if expID <= 0 {
		return TransitionDecision{}, fmt.Errorf("任务 %s 不存在，监督器迁移拒绝落库", taskID)
	}
	tx, err := s.pg.Begin()
	if err != nil {
		return TransitionDecision{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var cur SupervisorState
	var entered sql.NullTime
	// FOR UPDATE：同一任务的并发迁移在此串行化（memStore 的互斥锁对应物）。
	if err := tx.QueryRowContext(ctx, `SELECT supervisor_state, supervisor_state_entered_at
		FROM explorations WHERE id=$1 FOR UPDATE`, expID).Scan(&cur, &entered); err != nil {
		return TransitionDecision{}, err
	}
	if !cur.Valid() {
		return TransitionDecision{}, fmt.Errorf("探索 %d 的监督器状态 %q 不合法", expID, string(cur))
	}

	dec := decide(cur)
	dec.From = cur
	if !dec.Accepted || dec.Noop {
		dec.To = cur
		return dec, tx.Commit()
	}
	// store 层再校验一次转移表（与 memStore 同款双保险）。
	if !dec.To.Valid() || !TransitionAllowed(cur, dec.To) {
		dec.Accepted = false
		dec.To = cur
		if dec.Reason == "" {
			dec.Reason = "不在转移表"
		}
		return dec, tx.Commit()
	}
	at := s.now()
	if dec.Event == "" {
		dec.Event = SupEventProposal
	}
	if dec.Actor == "" {
		dec.Actor = SupActorSystem
	}
	if _, err := tx.ExecContext(ctx, `UPDATE explorations
		SET supervisor_state=$1, supervisor_state_entered_at=$2 WHERE id=$3`,
		string(dec.To), at, expID); err != nil {
		return TransitionDecision{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO supervisor_history
		(task_id, from_state, to_state, event_kind, actor, reason, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		expID, string(cur), string(dec.To), dec.Event, dec.Actor, dec.Reason, at); err != nil {
		return TransitionDecision{}, err
	}
	if err := tx.Commit(); err != nil {
		return TransitionDecision{}, err
	}
	return dec, nil
}

func (s *pgSupervisorStore) history(_ context.Context, taskID string) ([]SupRecord, error) {
	expID, err := s.resolveExploration(taskID)
	if err != nil {
		return nil, err
	}
	if expID <= 0 {
		return []SupRecord{}, nil
	}
	rows, err := s.pg.Query(`SELECT from_state, to_state, event_kind, actor, reason, created_at
		FROM supervisor_history WHERE task_id=$1 ORDER BY created_at ASC, id ASC`, expID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SupRecord{}
	for rows.Next() {
		var rec SupRecord
		var from, to, event string
		if err := rows.Scan(&from, &to, &event, &rec.Actor, &rec.Reason, &rec.At); err != nil {
			return nil, err
		}
		rec.From, rec.To, rec.Event = SupervisorState(from), SupervisorState(to), event
		out = append(out, rec)
	}
	return out, rows.Err()
}
