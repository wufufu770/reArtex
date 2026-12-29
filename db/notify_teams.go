package db

// L-03（0.15.241）团队通知：notify_teams（群组）+ notify_team_routes（群组×
// 事件类型×渠道路由）。路由查询是分发的唯一真相源（消费方在 FanOutPendingEvents）：
// 只要存在任一群组，事件只按启用的路由投递；无路由 = 不发，不回退「发给全部渠道」。
// 未采用群组的部署（零群组）保持既有行为不变——兼容纪律见 FanOutPendingEvents 注释。

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"sync"
)

//go:embed schema_notify_teams.sql
var notifyTeamsSchemaSQL string

// notifyTeamsSchemaReady 记录某个连接已经建过团队路由表。
var notifyTeamsSchemaReady sync.Map

// EnsureNotifyTeamsSchema 应用 L-03 幂等 DDL。启动迁移块应用一次、
// markRuntimeSchemasReady 打就位标记，运行期懒执行变空操作
// （受限角色无 DDL 权限——v0.9.16 事故的既定修法）。
func (d *DB) EnsureNotifyTeamsSchema() error {
	if _, ok := notifyTeamsSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(notifyTeamsSchemaSQL); err != nil {
		return fmt.Errorf("应用团队通知 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	notifyTeamsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// NotifyTeam 是一个通知群组（如「红队群」「值班群」）。
type NotifyTeam struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
}

// NotifyTeamRoute 是群组的一条路由：某事件类型发到某渠道。
type NotifyTeamRoute struct {
	ID        int64  `json:"id"`
	TeamID    int64  `json:"team_id"`
	EventKind string `json:"event_kind"`
	ChannelID int64  `json:"channel_id"`
	Enabled   bool   `json:"enabled"`
}

// CreateNotifyTeam 建群组。重名是配置错误（UNIQUE 约束原样透传给调用方转 400）。
func (d *DB) CreateNotifyTeam(ctx context.Context, name, note string) (int64, error) {
	var id int64
	err := d.QueryRowContext(ctx,
		`INSERT INTO notify_teams(name, note) VALUES($1,$2) RETURNING id`, name, note).Scan(&id)
	return id, err
}

// ListNotifyTeams 返回全部群组，按 id 稳定排序。
func (d *DB) ListNotifyTeams(ctx context.Context) ([]*NotifyTeam, error) {
	rows, err := d.QueryContext(ctx, `SELECT id, name, note FROM notify_teams ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*NotifyTeam{}
	for rows.Next() {
		var t NotifyTeam
		if err := rows.Scan(&t.ID, &t.Name, &t.Note); err != nil {
			return nil, err
		}
		out = append(out, &t)
	}
	return out, rows.Err()
}

// GetNotifyTeam 取单个群组；不存在返回 ok=false（调用方转 404）。
func (d *DB) GetNotifyTeam(ctx context.Context, id int64) (*NotifyTeam, bool, error) {
	var t NotifyTeam
	err := d.QueryRowContext(ctx, `SELECT id, name, note FROM notify_teams WHERE id=$1`, id).
		Scan(&t.ID, &t.Name, &t.Note)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &t, true, nil
}

// DeleteNotifyTeam 删群组（路由随 ON DELETE CASCADE 消失），幂等。
func (d *DB) DeleteNotifyTeam(ctx context.Context, id int64) error {
	_, err := d.ExecContext(ctx, `DELETE FROM notify_teams WHERE id=$1`, id)
	return err
}

// ListNotifyTeamRoutes 返回某群组的全部路由（含停用的——矩阵要能显示「配过但
// 关掉」的状态，只回启用的会让开关失忆）。
func (d *DB) ListNotifyTeamRoutes(ctx context.Context, teamID int64) ([]*NotifyTeamRoute, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT id, team_id, event_kind, channel_id, enabled FROM notify_team_routes WHERE team_id=$1 ORDER BY id`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*NotifyTeamRoute{}
	for rows.Next() {
		var rt NotifyTeamRoute
		if err := rows.Scan(&rt.ID, &rt.TeamID, &rt.EventKind, &rt.ChannelID, &rt.Enabled); err != nil {
			return nil, err
		}
		out = append(out, &rt)
	}
	return out, rows.Err()
}

// SetNotifyTeamRoutes 整体替换某群组的路由（矩阵「保存」的落库形态：前端一次
// 提交整张打勾矩阵，后端一个事务里先清后插，避免半新半旧的中间态）。整组替换
// 也天然处理「取消勾选」——不存在的路由就是没有，无需逐条启停语义。
func (d *DB) SetNotifyTeamRoutes(ctx context.Context, teamID int64, routes []NotifyTeamRoute) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // 提交成功后是 no-op
	if _, err := tx.ExecContext(ctx, `DELETE FROM notify_team_routes WHERE team_id=$1`, teamID); err != nil {
		return err
	}
	for i := range routes {
		rt := routes[i]
		if rt.TeamID != teamID {
			rt.TeamID = teamID // 路径参数是唯一权威，体里带错也按路径算
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notify_team_routes(team_id, event_kind, channel_id, enabled) VALUES($1,$2,$3,$4)
			 ON CONFLICT (team_id, event_kind, channel_id) DO UPDATE SET enabled=EXCLUDED.enabled`,
			rt.TeamID, rt.EventKind, rt.ChannelID, rt.Enabled); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// notifyTeamsQueryer 兼容 *DB（连接池）与 *sql.Tx（同一事务快照），
// 让分派事务内的配置读取沿同一条连接完成，避免渠道与路由读到混合快照。
type notifyTeamsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// listNotifyTeamRoutesAll 是 ListNotifyTeamRoutesAll 与 ListNotifyTeamRoutesAllTx
// 共有的查询与脱敏口径（只返回路由配置列，不带任何凭据）。
func listNotifyTeamRoutesAll(ctx context.Context, q notifyTeamsQueryer) ([]*NotifyTeamRoute, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT id, team_id, event_kind, channel_id, enabled FROM notify_team_routes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*NotifyTeamRoute{}
	for rows.Next() {
		var rt NotifyTeamRoute
		if err := rows.Scan(&rt.ID, &rt.TeamID, &rt.EventKind, &rt.ChannelID, &rt.Enabled); err != nil {
			return nil, err
		}
		out = append(out, &rt)
	}
	return out, rows.Err()
}

// ListNotifyTeamRoutesAll 返回全部群组的全部路由——FanOutPendingEvents 每 tick
// 装载一次的形态（渠道量与群组量都是「人手配的几条」，全量读比逐 kind 打库便宜，
// 也避免一个 tick 里 N 个事件类型打 N 次库）。
func (d *DB) ListNotifyTeamRoutesAll(ctx context.Context) ([]*NotifyTeamRoute, error) {
	return listNotifyTeamRoutesAll(ctx, d)
}

// ListNotifyTeamRoutesAllTx 是 ListNotifyTeamRoutesAll 的事务内版本，
// 供 FanOutPendingEvents 与渠道列表/shared 锁行共享同一个事务快照。
func (d *DB) ListNotifyTeamRoutesAllTx(ctx context.Context, tx *sql.Tx) ([]*NotifyTeamRoute, error) {
	return listNotifyTeamRoutesAll(ctx, tx)
}

// ResolveNotifyChannelIDs 返回某事件类型当前启用的路由指向的全部渠道 id
// （跨群组并集去重）。这是路由分发读侧的唯一入口；渠道是否 enabled 由
// FanOutPendingEvents 的启用渠道列表自然收窄，这里不重复判。
func (d *DB) ResolveNotifyChannelIDs(ctx context.Context, eventKind string) ([]int64, error) {
	rows, err := d.QueryContext(ctx,
		`SELECT DISTINCT channel_id FROM notify_team_routes WHERE event_kind=$1 AND enabled`, eventKind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// hasNotifyTeams 是 HasNotifyTeams 与 HasNotifyTeamsTx 共有的查询实现。
func hasNotifyTeams(ctx context.Context, q notifyTeamsQueryer) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notify_teams)`).Scan(&exists)
	return exists, err
}

// HasNotifyTeams 报告是否已建任一群组。FanOutPendingEvents 用它区分
// 「未采用团队路由」与「已采用」两种分发口径（兼容闸，见其函数注释）。
func (d *DB) HasNotifyTeams(ctx context.Context) (bool, error) {
	return hasNotifyTeams(ctx, d)
}

// HasNotifyTeamsTx 是 HasNotifyTeams 的事务内版本（与锁行/渠道读取同快照）。
func (d *DB) HasNotifyTeamsTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	return hasNotifyTeams(ctx, tx)
}
