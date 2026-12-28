package db

// 任务 2.2：MITM 流量的 intent_id 归属校验/活动轨迹回填 + 资产图入图与探索图锚定。
//
// 所有写入都复用平台既有入口（AssetStore.UpsertEndpoint 的 (url,method) 唯一索引、
// anchorAssetsInScope 的范围判定、exploration_anchors 的 ON CONFLICT DO NOTHING），
// 不重写任何范围 SQL，也不触碰 Tier-0（db/nkey.go / audit_events / audit_anchors）。

import (
	"context"
	"errors"
	"fmt"
)

// TrafficEndpointReq 是一条已通过 allowlist/静态过滤的流量入图请求。
type TrafficEndpointReq struct {
	TaskID   int64
	IntentID int64 // 0 = 由活动轨迹回填
	URL      string
	Method   string
	Params   []map[string]any
}

// ResolveTrafficIntent 校验显式 intent_id 是否属于 taskID 的探索图；为 0 时从
// 活动轨迹（该任务探索图中唯一的 running intent）回填。无活动轨迹或存在多条
// running intent（归属有歧义）时返回 0，不猜测、不跨任务借用。
func (d *DB) ResolveTrafficIntent(ctx context.Context, taskID, intentID int64) (int64, error) {
	if taskID <= 0 {
		return 0, nil
	}
	if intentID > 0 {
		var ok bool
		err := d.QueryRowContext(ctx, `
SELECT EXISTS(
  SELECT 1 FROM exploration_nodes n
  JOIN tasks t ON t.exploration_id = n.exploration_id
  WHERE t.id=$1 AND n.id=$2 AND n.kind='intent'
)`, taskID, intentID).Scan(&ok)
		if err != nil {
			return 0, fmt.Errorf("校验流量意图归属失败: %w", err)
		}
		if !ok {
			return 0, nil // 外来/已删除意图：不采信
		}
		return intentID, nil
	}
	rows, err := d.QueryContext(ctx, `
SELECT n.id FROM exploration_nodes n
JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE t.id=$1 AND n.kind='intent' AND n.state='running'
ORDER BY n.id LIMIT 2`, taskID)
	if err != nil {
		return 0, fmt.Errorf("按活动轨迹回填意图失败: %w", err)
	}
	defer rows.Close()
	var found int64
	var count int
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		found, count = id, count+1
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if count != 1 {
		return 0, nil
	}
	return found, nil
}

// ActiveIntentForTasks 在给定项目委派任务中解析唯一活动的 running intent，返回
// (taskID, intentID)；无活动意图或存在歧义时返回 (0, 0)（fail-closed）。
// 供项目 MITM 代理的浏览器通道流量按活动轨迹回填归属。
func (d *DB) ActiveIntentForTasks(ctx context.Context, taskIDs []int64) (int64, int64) {
	if len(taskIDs) == 0 {
		return 0, 0
	}
	rows, err := d.QueryContext(ctx, `
SELECT t.id, n.id FROM exploration_nodes n
JOIN tasks t ON t.exploration_id = n.exploration_id
WHERE t.id = ANY($1::bigint[]) AND n.kind='intent' AND n.state='running'
ORDER BY n.id LIMIT 2`, taskIDs)
	if err != nil {
		return 0, 0
	}
	defer rows.Close()
	var taskID, intentID int64
	var count int
	for rows.Next() {
		if err := rows.Scan(&taskID, &intentID); err != nil {
			return 0, 0
		}
		count++
	}
	if err := rows.Err(); err != nil || count != 1 {
		return 0, 0
	}
	return taskID, intentID
}

// RecordTrafficEndpoint 把一条流量写进资产图并按归属幂等锚定探索图。
//
// 返回 (assetID, resolvedIntentID, error)：assetID 由 UpsertEndpoint 的
// ON CONFLICT (url, method) 去重；锚定只走 AnchorInScope 同一套范围判定
// （anchorAssetsInScope + exploration_anchors ON CONFLICT DO NOTHING）。
func (d *DB) RecordTrafficEndpoint(ctx context.Context, req TrafficEndpointReq) (int64, int64, error) {
	if req.TaskID <= 0 {
		return 0, 0, errors.New("流量入图缺少任务归属")
	}
	if req.URL == "" || req.Method == "" {
		return 0, 0, errors.New("流量入图缺少 url/method")
	}
	intentID, err := d.ResolveTrafficIntent(ctx, req.TaskID, req.IntentID)
	if err != nil {
		return 0, 0, err
	}
	if req.IntentID > 0 && intentID == 0 {
		return 0, 0, fmt.Errorf("意图 %d 不属于任务 %d，拒绝入图", req.IntentID, req.TaskID)
	}
	assetID, err := d.Assets().UpsertEndpoint(UpsertEndpointReq{
		URL:    req.URL,
		Method: req.Method,
		Params: req.Params,
		TaskID: req.TaskID,
	})
	if err != nil {
		return 0, 0, err
	}
	if intentID > 0 {
		if err := d.anchorAssetsInScope(req.TaskID, []int64{assetID}); err != nil {
			return 0, 0, err
		}
		if _, err := d.ExecContext(ctx, `INSERT INTO exploration_anchors(node_id,asset_id)
			VALUES ($1,$2) ON CONFLICT DO NOTHING`, intentID, assetID); err != nil {
			return 0, 0, err
		}
	}
	return assetID, intentID, nil
}
