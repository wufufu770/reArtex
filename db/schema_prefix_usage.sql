-- 1A 前缀净成本账本（纯观测旁写，不放宽任何门控）——幂等 DDL，db/prefix_usage.go 应用。
-- 每次 llm_usage 记账旁写一行；任何字段"未采集"都落稳定空值/0，不猜测归因。
CREATE TABLE IF NOT EXISTS llm_prefix_usage (
    id                  BIGSERIAL PRIMARY KEY,
    ts                  TIMESTAMPTZ NOT NULL DEFAULT now(),
    task_id             TEXT,
    exploration_id      BIGINT,
    session_id          TEXT,
    agent_key           TEXT,      -- lane（llm_usage.worker）
    model               TEXT,
    profile             TEXT,
    breakpoint_hash     TEXT,      -- 断点布局 hash（未采集 = ''）
    prefix_fingerprint  TEXT,      -- 前缀指纹（未采集 = ''）
    cache_read          INTEGER NOT NULL DEFAULT 0,
    cache_write         INTEGER NOT NULL DEFAULT 0,
    input_tokens        INTEGER NOT NULL DEFAULT 0,
    output_tokens       INTEGER NOT NULL DEFAULT 0,
    micro_clear         INTEGER NOT NULL DEFAULT 0,
    compaction          INTEGER NOT NULL DEFAULT 0,
    handoff             INTEGER NOT NULL DEFAULT 0,
    invalidation_reason TEXT       -- 失效原因码（未观测 = 'unobserved'）
);
CREATE INDEX IF NOT EXISTS idx_llm_prefix_usage_ts    ON llm_prefix_usage(ts);
CREATE INDEX IF NOT EXISTS idx_llm_prefix_usage_task  ON llm_prefix_usage(task_id);
CREATE INDEX IF NOT EXISTS idx_llm_prefix_usage_model ON llm_prefix_usage(model, profile);
