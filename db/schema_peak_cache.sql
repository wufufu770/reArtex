-- 任务 3.1：peaksearch 三路检索的跨任务共享缓存 + 单任务次数上限（跨重启持久）。
-- 与 knowledge_cache 同范式（确定性键 + TTL + 写失效 + 调度器周期清扫 + 有界容量），
-- 人工专属纪律零放宽：本表只读检索结果与配额，不放提议正文、不触 strategies/legacy
-- 原子写面、不注册任何 agent 工具。
CREATE TABLE IF NOT EXISTS peak_search_cache (
    cache_key   TEXT PRIMARY KEY,
    scope       TEXT NOT NULL,
    pathway     TEXT NOT NULL DEFAULT '',
    result      JSONB NOT NULL,
    hit_count   INTEGER NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    last_hit_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_peak_search_cache_scope_exp ON peak_search_cache(scope, expires_at);
CREATE INDEX IF NOT EXISTS idx_peak_search_cache_exp ON peak_search_cache(expires_at);

-- 单任务提议/检索次数上限（≤3 次/任务），落库保证跨重启持久。
CREATE TABLE IF NOT EXISTS peak_task_usage (
    task_id       BIGINT PRIMARY KEY,
    search_count  INTEGER NOT NULL DEFAULT 0,
    last_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
