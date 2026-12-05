-- K-03（0.15.229）MCP 与插件中心：插件注册表（自带前端页在控制台内嵌展示）。
-- frontend_entry 只允许站内同源相对路径（ValidatePluginFrontendEntry 把关：
-- 拒 http(s)://、// 开头与 .. 穿越）；server_id 级联删除（插件随宿主服务器蒸发）。
CREATE TABLE IF NOT EXISTS mcp_plugins (
    id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL, version TEXT NOT NULL DEFAULT '',
    server_id BIGINT REFERENCES mcp_servers(id) ON DELETE CASCADE,
    frontend_entry TEXT NOT NULL DEFAULT '', enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());
-- name 唯一（SaveMCPPlugin 按 name upsert 的 ON CONFLICT 依据）——独立索引幂等：
-- CREATE TABLE IF NOT EXISTS 不会给已存在的表补约束。
CREATE UNIQUE INDEX IF NOT EXISTS mcp_plugins_name_key ON mcp_plugins(name);
