-- CVE 反向匹配 hint 去重台账（B-04）——与 db/schema.sql 并行应用的幂等 DDL。
--
-- 为什么单独成文件：db/schema.sql 是 RESERVED 文件（见 db/schema_biz.sql 同款
-- 纪律），本单元的新表走独立幂等文件，由 db/cve_match.go 的 EnsureCVEMatchSchema
-- 在访问层首次使用时应用（CREATE TABLE IF NOT EXISTS，重复应用零副作用）。
--
-- cve_hints 回答「同一（任务，资产，CVE）只挂一次 hint」（原卡 B-04 去重要求）：
--   - uq_cve_hints_triple 唯一约束是幂等闸：重跑同步 / 并发批次重复产出时
--     INSERT ON CONFLICT DO NOTHING 静默收敛，绝不出第二行；
--   - verdict CHECK 只收 affected/maybe：not_affected 在匹配层（B-04C）已被剔除，
--     数据层再封一道——「不判定为受影响」的记录绝不可能以 hint 名义存在；
--   - node_id 是 hint 发出后的探索节点 ID（B-04F 发出成功才落行——发出失败的
--     批次不留占位，下批重试；快速路径 HasCVEHint + 唯一闸双保险）；
--   - task_id/asset_id 故意不挂外键：这是去重台账不是关系图，任务/资产的删除
--     清理顺序不受它牵制（孤儿行只是永远不会再次命中的键，无读路径消费）。
CREATE TABLE IF NOT EXISTS cve_hints (
    id         BIGSERIAL PRIMARY KEY,
    task_id    BIGINT      NOT NULL,
    asset_id   BIGINT      NOT NULL,
    cve_id     TEXT        NOT NULL,
    verdict    TEXT        NOT NULL,
    node_id    BIGINT      NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_cve_hints_triple UNIQUE (task_id, asset_id, cve_id),
    CONSTRAINT ck_cve_hints_verdict CHECK (verdict IN ('affected', 'maybe'))
);
CREATE INDEX IF NOT EXISTS idx_cve_hints_task ON cve_hints(task_id);

-- 任务 3.1：按「组件名 + 精确版本」的跨任务共享缓存（与 cve_hints per-task 台账
-- 物理隔离——绝不改 uq_cve_hints_triple 唯一约束与既有 hint 点查）。
--   - cache_key = SHA-256(scope + ecosystem + component + exact_version + extra)，
--     extra 为区间求值的规范化 JSON（不同 CVE 区间不串缓存）；
--   - verdict CHECK 只收 B-05 三态与 unverified——绝不把未验证结果写成确定结论；
--   - 30 分钟 TTL（沿用 knowledge_cache 口径）+ 容量封顶 + 显式写失效 +
--     调度器周期清扫；上游不可达时调用方不写缓存。
CREATE TABLE IF NOT EXISTS cve_component_cache (
    cache_key     TEXT PRIMARY KEY,
    scope         TEXT NOT NULL,
    component     TEXT NOT NULL DEFAULT '',
    exact_version TEXT NOT NULL DEFAULT '',
    cve_id        TEXT NOT NULL DEFAULT '',
    verdict       TEXT NOT NULL DEFAULT 'unverified',
    source        TEXT NOT NULL DEFAULT '',
    result        JSONB NOT NULL,
    hit_count     INTEGER NOT NULL DEFAULT 0,
    fetched_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    last_hit_at   TIMESTAMPTZ,
    CONSTRAINT ck_cve_component_cache_verdict CHECK (verdict IN ('affected','not_affected','maybe','unverified'))
);
CREATE INDEX IF NOT EXISTS idx_cve_component_cache_comp ON cve_component_cache(component, exact_version, expires_at);
CREATE INDEX IF NOT EXISTS idx_cve_component_cache_exp ON cve_component_cache(expires_at);
