-- K-01（0.15.226）Nuclei POC 库与订阅：三表按卡面 DDL。
-- 模板是只读引用面：入库只经同步器（拉取→解析→入库三步，任何一步失败都记
-- nuclei_sync_runs，不静默丢弃）；db 层不提供任何模板写接口（检索 API 与 agent
-- 工具全部只读）。
CREATE TABLE IF NOT EXISTS nuclei_subscriptions (
    id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE, kind TEXT NOT NULL,
    url TEXT NOT NULL, schedule TEXT NOT NULL DEFAULT '', enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE TABLE IF NOT EXISTS nuclei_templates (
    id TEXT PRIMARY KEY, name TEXT, severity TEXT, tags TEXT[] DEFAULT '{}',
    cve_ids TEXT[] DEFAULT '{}', source_id BIGINT REFERENCES nuclei_subscriptions(id),
    path TEXT NOT NULL, updated_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS idx_nuclei_templates_sev ON nuclei_templates(severity);
CREATE INDEX IF NOT EXISTS idx_nuclei_templates_fts
    ON nuclei_templates USING gin(to_tsvector('english', coalesce(id,'')||' '||coalesce(name,'')));
CREATE TABLE IF NOT EXISTS nuclei_sync_runs (
    id BIGSERIAL PRIMARY KEY, source_id BIGINT NOT NULL, started_at TIMESTAMPTZ NOT NULL,
    finished_at TIMESTAMPTZ, added INT NOT NULL DEFAULT 0, updated INT NOT NULL DEFAULT 0,
    removed INT NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '');
