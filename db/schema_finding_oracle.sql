-- E-02（0.15.171）程序化验证 oracle 的运行台账。幂等 DDL 单独成文件（仿
-- schema_finding_validation.sql 模式，不改 schema.sql），由 EnsureFindingOracleSchema
-- 按 *sql.DB 一次防抖应用。
-- 与 finding_retests 正交：oracle 是机械结论（唯一 token 探针），retest 是会话结论。
CREATE TABLE IF NOT EXISTS finding_oracle_runs (
    id          BIGSERIAL PRIMARY KEY,
    finding_id  BIGINT NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL CHECK (kind IN ('rce','xss','ssrf')),
    token       TEXT NOT NULL,
    verdict     TEXT NOT NULL CHECK (verdict IN ('pass','fail','unsupported')),
    assertion   TEXT NOT NULL DEFAULT '',
    detail      TEXT NOT NULL DEFAULT '',
    effect_pre_existed BOOLEAN NOT NULL DEFAULT FALSE,
    elapsed_ms  BIGINT NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_oracle_finding ON finding_oracle_runs (finding_id, created_at DESC);
