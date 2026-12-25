-- D 组 2C：DB 原生幂等步骤账（run_steps）——独立幂等 DDL。
--
-- 适用范围（严格边界）：
--   - 只用于「可安全幂等重放的业务步骤」：同 (workflow_id, step_key) 重复触发时，
--     由本表的主键 + payload_hash 裁定跳过与复用已有 result；
--   - 不存一次性 SoD 凭证 / 审批凭据 / 原始密钥（那是 internal/sod 与凭据层的职责）；
--   - 不进审计链（audit_events / 审计 HMAC 链完全独立，本表只是业务幂等台账）；
--   - 不改变主执行引擎（server/engine.go）与任何安全判定。
--
-- status：claimed = 本事务已认领、业务尚未完成；completed = 已落 result。
-- 认领与完成都走调用方事务 ⇒ 事务回滚时认领自动撤销、不落账。

CREATE TABLE IF NOT EXISTS run_steps (
    workflow_id  TEXT NOT NULL,
    step_key     TEXT NOT NULL,
    payload_hash TEXT NOT NULL,
    result       JSONB,
    status       TEXT NOT NULL DEFAULT 'claimed'
                 CHECK (status IN ('claimed', 'completed')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (workflow_id, step_key)
);
