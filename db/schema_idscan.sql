-- K-05（0.15.231）idscan 离线身份扫描器：指纹库 + 候选表（卡面 DDL 逐字）。
-- 指纹条目须带来源（应用层 SaveIDScanSignature 是唯一写入口，空来源拒绝入库）。
CREATE TABLE IF NOT EXISTS idscan_signatures (
    id BIGSERIAL PRIMARY KEY, product TEXT NOT NULL, field TEXT NOT NULL,
    pattern TEXT NOT NULL, confidence TEXT NOT NULL DEFAULT 'medium',
    source TEXT NOT NULL DEFAULT '', UNIQUE(product, field, pattern));
CREATE TABLE IF NOT EXISTS idscan_candidates (
    id BIGSERIAL PRIMARY KEY, asset_id BIGINT NOT NULL, product TEXT NOT NULL,
    confidence TEXT NOT NULL, has_traffic BOOLEAN NOT NULL DEFAULT FALSE,
    status TEXT NOT NULL DEFAULT 'pending',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(asset_id, product));
-- 卡面 DDL 之外的可复核性列（幂等 ALTER）：命中依据（字段:匹配值）、最佳命中指纹、
-- 最近一次命中时间与复核时间——「输出可复核的候选清单」需要知道为什么命中。
ALTER TABLE idscan_candidates ADD COLUMN IF NOT EXISTS matched_on TEXT NOT NULL DEFAULT '';
ALTER TABLE idscan_candidates ADD COLUMN IF NOT EXISTS signature_id BIGINT NOT NULL DEFAULT 0;
ALTER TABLE idscan_candidates ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();
ALTER TABLE idscan_candidates ADD COLUMN IF NOT EXISTS reviewed_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_idscan_candidates_status ON idscan_candidates(status, has_traffic, id);
