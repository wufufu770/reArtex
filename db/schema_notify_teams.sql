-- L-03（0.15.241）团队通知：群组 × 事件类型 × 渠道 三维路由矩阵。
-- schema 属主说明：schema.sql 是 RESERVED（属主另一单元），本单元 DDL 走
-- 独立幂等文件 + EnsureNotifyTeamsSchema（bg_task / intercept_kind 同范式）。
-- 语义要点：
--   * 路由是分发唯一真相源：只要存在任一群组，事件按「启用的路由」分发；
--     某事件类型没有任何启用路由 = 该事件不投递（fail-closed，不回退广播）。
--   * event_kind 不加 CHECK：词表在 notify.EventKinds（代码层校验），新增
--     事件类型扩词表即可，无需迁移。
--   * channel_id ON DELETE CASCADE：渠道删除时路由自动消失，不留悬空路由。
CREATE TABLE IF NOT EXISTS notify_teams (
    id   BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS notify_team_routes (
    id         BIGSERIAL PRIMARY KEY,
    team_id    BIGINT NOT NULL REFERENCES notify_teams(id) ON DELETE CASCADE,
    event_kind TEXT NOT NULL,
    channel_id BIGINT NOT NULL REFERENCES notification_channels(id) ON DELETE CASCADE,
    enabled    BOOLEAN NOT NULL DEFAULT TRUE,
    UNIQUE(team_id, event_kind, channel_id)
);

CREATE INDEX IF NOT EXISTS idx_notify_team_routes_event ON notify_team_routes(event_kind);
