-- L-04（0.15.242）WebFuzz 发包工作台：重放历史 replay_flows。
-- schema 属主说明：schema.sql 是 RESERVED（属主另一单元），本单元 DDL 走
-- 独立幂等文件 + EnsureReplayFlowsSchema（notify_teams 同范式）。
-- 语义要点（卡面 DDL 原样收编）：
--   * 一行 = 一次真实重放：发包走 MITM 项目代理的受控出口（A-01），响应回写；
--     out-of-scope 目标在 API 侧 403 拒发，不落任何行。
--   * flow_id 是来源流量 exchanges.id（可空 = 纯手写包）；exchanges 在每个
--     项目的 SQLite 索引里，PG 侧不设外键（跨库引用，悬空只影响追溯不影响功能）。
--   * capture_png 是 replay_capture 产物路径（renderstore 内容寻址路径），
--     空串 = 尚未出图。
CREATE TABLE IF NOT EXISTS replay_flows (
    id BIGSERIAL PRIMARY KEY, project_id BIGINT NOT NULL, flow_id TEXT NOT NULL DEFAULT '',
    request TEXT NOT NULL, status_code INT NOT NULL DEFAULT 0, response_head TEXT NOT NULL DEFAULT '',
    resp_len INT NOT NULL DEFAULT 0, capture_png TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS idx_replay_flows_project ON replay_flows(project_id);
