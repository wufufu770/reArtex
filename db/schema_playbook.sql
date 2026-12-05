-- I-02（0.15.212）Playbook 武器库——幂等 DDL（仿 schema_context_snapshot.sql 模式，
-- 不改 RESERVED 的 db/schema.sql）。由 db.EnsurePlaybookSchema 按 *sql.DB 一次防抖应用。
--
-- playbooks：validator-PASS 的 critical/high finding 沉淀的成功攻击链快照（只读，
-- 不含真实目标地址——复用 validateStrategyNoRealTargetAddresses 口径由 server 层把关）。
--   - playbook_key = SHA-256(vulnclass | 归一化攻击链摘要)，同键命中 SuccessCount+1 不重复建；
--   - severity 只允许 critical/high（CHECK 硬校验）；
--   - fingerprint = Playbook 适用特征的 SimHash（差异登记：卡面骨架把指纹放
--     playbook_asset_fingerprints（资产粒度），本表另存 playbook 自身指纹——
--     Top-3 先例按「playbook 指纹与任务资产指纹汉明距离」直接匹配，免二级 join）。
CREATE TABLE IF NOT EXISTS playbooks (
    id                BIGSERIAL PRIMARY KEY,
    playbook_key      TEXT NOT NULL UNIQUE,
    severity          TEXT NOT NULL CHECK (severity IN ('critical','high')),
    vulnclass         TEXT NOT NULL DEFAULT '',
    chain_steps       JSONB NOT NULL DEFAULT '[]',
    applies_to        JSONB NOT NULL DEFAULT '[]',
    validate_mark     TEXT NOT NULL DEFAULT '',
    fingerprint       BIGINT NOT NULL DEFAULT 0,
    success_count     BIGINT NOT NULL DEFAULT 1,
    source_finding_id BIGINT NOT NULL DEFAULT 0,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_playbook_fingerprint ON playbooks(fingerprint);

-- playbook_asset_fingerprints：资产端点的 SimHash 指纹（变体意图派发找同簇用）。
CREATE TABLE IF NOT EXISTS playbook_asset_fingerprints (
    asset_id   BIGINT PRIMARY KEY,
    simhash    BIGINT NOT NULL,
    features   JSONB NOT NULL DEFAULT '[]',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_playbook_asset_fp ON playbook_asset_fingerprints(simhash);
