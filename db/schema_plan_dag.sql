-- D-02A Plan DAG（规划层元数据）。
--
-- 为什么单独成文件：db/schema.sql 是 RESERVED。scripts/db-role-bootstrap.sh
-- 会按 db/schema_*.sql 幂等应用本文件；启动期再由
-- db.EnsurePlanDagSchema 用迁移连接补一次。
--
-- 不放监督器的列。那些列已经在 db/schema_supervisor.sql，含义不变。
-- 本文件不改探索表上的监督器状态列，也不建监督器历史表。
--
-- plan_nodes.node_id 引用 exploration_nodes(id)，不复制意图行。
-- 单独的外键不保证 node_id 与 exploration_id 属于同一次探索，
-- 读写层会拒绝跨探索写入。
--
-- plan_edges.from_node / to_node 引用 plan_nodes.id，不是 exploration_nodes.id。
-- rel=depends_on 表示 from_node 依赖 to_node：to 还没 completed 时，
-- from 不会出现在 ReadyNodes。derived_from / yields 与
-- db/constants.go 的 RelDerivedFrom / RelYields 同字，只记账，不挡住就绪。
--
-- 检查点的 snapshot 不是权威。重启恢复以 exploration_nodes.state 为准。
-- checkpoint_id 在骨架里没有外键。这里补上，删检查点时把指针置空。

CREATE TABLE IF NOT EXISTS plan_nodes (
    id              BIGSERIAL PRIMARY KEY,
    exploration_id  BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    node_id         BIGINT NOT NULL REFERENCES exploration_nodes(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL DEFAULT 'step' CHECK (kind IN ('step', 'milestone')),
    status          TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'in_progress', 'completed', 'failed', 'skipped')),
    priority        INT NOT NULL DEFAULT 0,
    budget_tokens   INT NOT NULL DEFAULT 0,
    max_retries     INT NOT NULL DEFAULT 2,
    retries_used    INT NOT NULL DEFAULT 0,
    checkpoint_id   BIGINT,
    version         INT NOT NULL DEFAULT 1,
    payload         JSONB NOT NULL DEFAULT '{}',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (exploration_id, node_id)
);

CREATE TABLE IF NOT EXISTS plan_edges (
    id              BIGSERIAL PRIMARY KEY,
    exploration_id  BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    from_node       BIGINT NOT NULL REFERENCES plan_nodes(id) ON DELETE CASCADE,
    to_node         BIGINT NOT NULL REFERENCES plan_nodes(id) ON DELETE CASCADE,
    rel             TEXT NOT NULL DEFAULT 'depends_on' CHECK (rel IN ('depends_on', 'derived_from', 'yields')),
    UNIQUE (exploration_id, from_node, to_node, rel),
    CHECK (from_node <> to_node)
);

CREATE TABLE IF NOT EXISTS plan_checkpoints (
    id              BIGSERIAL PRIMARY KEY,
    exploration_id  BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    round_no        BIGINT NOT NULL DEFAULT 0,
    snapshot        JSONB NOT NULL DEFAULT '{}',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_plan_nodes_exp ON plan_nodes(exploration_id, status);
CREATE INDEX IF NOT EXISTS idx_plan_cp_exp_round ON plan_checkpoints(exploration_id, round_no DESC);
-- ReadyNodes 按 from_node 找 depends_on。骨架没有这张索引。
CREATE INDEX IF NOT EXISTS idx_plan_edges_exp_from ON plan_edges(exploration_id, from_node);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'fk_plan_nodes_checkpoint'
    ) THEN
        ALTER TABLE plan_nodes
            ADD CONSTRAINT fk_plan_nodes_checkpoint
            FOREIGN KEY (checkpoint_id) REFERENCES plan_checkpoints(id) ON DELETE SET NULL;
    END IF;
END $$;
