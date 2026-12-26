-- 运行度量（P0 评估基线）—— 幂等 DDL，db/metrics.go 应用。
-- llm_profile_prices：模型档单价（每百万 tokens）。经济配置，运维可编辑；
-- 键 = profile name（改名属重建，价格重录）。不进 llm_profiles 的手写 CRUD。
CREATE TABLE IF NOT EXISTS llm_profile_prices (
    profile_name      TEXT PRIMARY KEY,
    currency          TEXT NOT NULL DEFAULT 'CNY',
    per_m_input       DOUBLE PRECISION NOT NULL DEFAULT 0,
    per_m_output      DOUBLE PRECISION NOT NULL DEFAULT 0,
    per_m_cache_read  DOUBLE PRECISION NOT NULL DEFAULT 0,
    per_m_cache_write DOUBLE PRECISION NOT NULL DEFAULT 0,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 存量库迁移（COST-NO-DOUBLECOUNT-1）：0.18.208 在 CREATE TABLE 中新增了
-- per_m_cache_write，但只执行 CREATE TABLE IF NOT EXISTS 的存量库不会补列，
-- 导致 priceCols 查询报 42703、5 个 API 稳定 500。幂等补列，零语义变更。
ALTER TABLE llm_profile_prices
    ADD COLUMN IF NOT EXISTS per_m_cache_write DOUBLE PRECISION NOT NULL DEFAULT 0;
