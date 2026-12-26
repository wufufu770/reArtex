-- 图读快照表（D-07-W1，0.15.145）。
--
-- 纪律：
--   - exploration_nodes 是图权威；本表只是读加速（快照）。快照损坏/陈旧不影响
--     正确性——读路径 LoadSnapshot 未命中即全量重算（读路径永不因加速物失败而
--     失败的口径在 W2 接线）。
--   - version 是【写驱动】的派生单调版本（SnapshotVersion = Σcontent_version +
--     COUNT(*)）：任何写（content_version bump / 新节点）都使其严格前进 ⇒ 快照
--     写时失效；planner 轮进（BumpRound）不推版本 ⇒ 无写轮次 0 查询命中
--     （W2「连续 5 轮无写重算 0 次」测试口径）。原方案「写路径提交后 bump
--     round_no」的写路径不在本卡允许文件内（权威写路径禁改），以读侧派生版本
--     承载同一失效语义——不引入第二套持久化版本（round_no 仍只归 BumpRound）。
--   - 每任务一行（task_id 主键，explorations 级联删除）；全部参数化查询；
--     访问层绑定 ExplorationStore（expID）+ 显式 taskID 一致性护栏，不跨任务读。

CREATE TABLE IF NOT EXISTS graph_snapshots (
    task_id    BIGINT      NOT NULL PRIMARY KEY REFERENCES explorations(id) ON DELETE CASCADE,
    version    BIGINT      NOT NULL DEFAULT 0,
    snapshot   JSONB       NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now());

-- CARD-09：SnapshotVersion 覆盖索引。Σcontent_version + COUNT(*) 按 exploration_id
-- 聚合时可走 index-only scan，避免大图扫堆；权威写路径与派生版本公式零改动。
CREATE INDEX IF NOT EXISTS idx_exploration_nodes_snapver
    ON exploration_nodes (exploration_id, content_version);
