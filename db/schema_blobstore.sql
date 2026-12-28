-- 统一 BlobStore 的逻辑归属与单任务配额（架构交付任务 1.1）。
--
-- 与 db/schema.sql 并行应用的独立幂等 DDL，由 db.EnsureBlobStoreSchema 应用。
-- 严禁触碰 audit_events / audit_anchors（审计链保护）。
--
-- 物理字节复用 <root>/_blobs/sha256/<h[:2]>/<h>.bin 布局（与 traffic 同构，
-- 只读复用，不重写 traffic/renderstore/evidence 三套物理存储）：同一 hash 全库
-- 只落一份物理文件；本表用 (task_id, blob_hash) 主键记录**逻辑归属**，
-- 同内容不同任务 = 一份物理文件 + 多条逻辑引用。

CREATE TABLE IF NOT EXISTS blobstore_refs (
    task_id         BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    blob_hash       TEXT NOT NULL CHECK (blob_hash ~ '^[0-9a-f]{64}$'),
    byte_size       BIGINT NOT NULL CHECK (byte_size >= 0),
    -- temp = 未挂证据的临时大输出（受 TTL 回收）；
    -- evidence = 已挂到证据体系的对象（TTL 永不回收）。
    state           TEXT NOT NULL DEFAULT 'temp' CHECK (state IN ('temp', 'evidence')),
    -- 未引用时间：temp 行为写入时刻；evidence 行恒 NULL。
    unreferenced_at TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, blob_hash)
);
CREATE INDEX IF NOT EXISTS idx_blobstore_refs_hash ON blobstore_refs(blob_hash);
CREATE INDEX IF NOT EXISTS idx_blobstore_refs_ttl ON blobstore_refs(unreferenced_at)
    WHERE state = 'temp';

-- 单任务字节配额：没有配置行 ⇒ 用 blobstore.DefaultQuotaBytes；
-- quota_bytes = 0 表示无可用配额（fail-closed，没有「不限量」取值）。
CREATE TABLE IF NOT EXISTS blobstore_task_quotas (
    task_id     BIGINT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    quota_bytes BIGINT NOT NULL CHECK (quota_bytes >= 0),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
