-- K-11 小程序静态审计结果（db/miniprogram_audits.go EnsureMiniprogramAuditSchema
-- 的幂等 DDL）。每类结果合并为一份 JSONB（MiniappAuditResult 原样序列化）；
-- 密钥类在序列化前就只含指纹+位置（A-13 口径），库里结构上放不下明文。
CREATE TABLE IF NOT EXISTS miniprogram_audits (
    id BIGSERIAL PRIMARY KEY,
    app_id TEXT NOT NULL,
    result JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());

CREATE INDEX IF NOT EXISTS idx_miniprogram_audits_app ON miniprogram_audits(app_id);
