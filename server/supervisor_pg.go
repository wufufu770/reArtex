package server

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
)

// pgStore 把监督器的读写落到 PostgreSQL。行锁在 db.MutateSupervisor 里。
type pgStore struct {
	pg *db.DB
}

// NewPGSupervisor 返回落库的监督器。pg 为空时返回错误，不退回内存实现，
// 免得调用方以为状态已经持久化。
func NewPGSupervisor(pg *db.DB) (*Supervisor, error) {
	if pg == nil {
		return nil, fmt.Errorf("监督器缺少数据库")
	}
	return newSupervisor(&pgStore{pg: pg}, time.Now), nil
}

func (p *pgStore) taskID(raw string) (int64, error) {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("监督器任务 id 无效: %q", raw)
	}
	return n, nil
}

func (p *pgStore) load(ctx context.Context, taskID string) (SupervisorState, time.Time, error) {
	n, err := p.taskID(taskID)
	if err != nil {
		return "", time.Time{}, err
	}
	state, entered, err := p.pg.SupervisorSnapshot(ctx, n)
	if err != nil {
		return "", time.Time{}, err
	}
	st := SupervisorState(state)
	if !st.Valid() {
		return "", time.Time{}, fmt.Errorf("监督器读到未知状态 %q", state)
	}
	return st, entered, nil
}

func (p *pgStore) history(ctx context.Context, taskID string) ([]SupRecord, error) {
	n, err := p.taskID(taskID)
	if err != nil {
		return nil, err
	}
	rows, err := p.pg.ListSupervisorHistory(ctx, n)
	if err != nil {
		return nil, err
	}
	out := make([]SupRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, SupRecord{
			From:   SupervisorState(row.From),
			To:     SupervisorState(row.To),
			Event:  row.Event,
			Actor:  row.Actor,
			Reason: row.Reason,
			At:     row.At,
		})
	}
	return out, nil
}

func (p *pgStore) mutate(ctx context.Context, taskID string, decide func(SupervisorState) TransitionDecision) (TransitionDecision, error) {
	n, err := p.taskID(taskID)
	if err != nil {
		return TransitionDecision{}, err
	}
	var dec TransitionDecision
	from, to, applied, err := p.pg.MutateSupervisor(ctx, n, func(current string) (string, string, string, string, bool) {
		dec = decide(SupervisorState(current))
		dec.From = SupervisorState(current)
		if !dec.Accepted || dec.Noop {
			dec.To = SupervisorState(current)
			return current, dec.Event, dec.Actor, dec.Reason, false
		}
		return string(dec.To), dec.Event, dec.Actor, dec.Reason, true
	})
	if err != nil {
		return TransitionDecision{}, err
	}
	dec.From = SupervisorState(from)
	if !applied {
		dec.To = SupervisorState(from)
		return dec, nil
	}
	dec.To = SupervisorState(to)
	dec.Accepted = true
	dec.Noop = false
	return dec, nil
}
