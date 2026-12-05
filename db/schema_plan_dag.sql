-- D-02A 计划 DAG。
--
-- 为什么单独成文件：db/schema.sql 是 RESERVED。scripts/db-role-bootstrap.sh
-- 会按 db/schema_*.sql 幂等应用本文件；启动期再由 db.EnsurePlanDagSchema
-- 用迁移连接补一次。
--
-- 不放监督器的列。D-01B 已经把 supervisor_state / supervisor_entered_at /
-- supervisor_history / tasks.supervisor_enabled 写在 db/schema_supervisor.sql。
-- 那几列的含义不在这里改。
--
-- 计划节点不是意图行的副本。node_id 指向已经存在的 exploration_nodes。
-- 单列外键挡不住「把别的探索的节点挂进来」。触发器按 (exploration_id, node_id)
-- 再对一次。不在 exploration_nodes 上加索引：意图写入是现有热路径，
-- 这张表还没人读的时候不给它加写放大。
--
-- 边的 from_node / to_node 是 plan_nodes.id，不是 exploration_nodes.id。
-- depends_on 的方向是「from 完成之后才能做 to」。

CREATE TABLE IF NOT EXISTS plan_nodes (
    id              BIGSERIAL PRIMARY KEY,
    exploration_id  BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    node_id         BIGINT NOT NULL REFERENCES exploration_nodes(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL DEFAULT 'step'
                      CHECK (kind IN ('step', 'milestone')),
    status          TEXT NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'in_progress', 'completed', 'failed', 'skipped')),
    priority        INT NOT NULL DEFAULT 0,
    budget_tokens   INT NOT NULL DEFAULT 0 CHECK (budget_tokens >= 0),
    max_retries     INT NOT NULL DEFAULT 2 CHECK (max_retries >= 0),
    retries_used    INT NOT NULL DEFAULT 0 CHECK (retries_used >= 0),
    checkpoint_id   BIGINT,
    version         INT NOT NULL DEFAULT 1 CHECK (version >= 1),
    payload         JSONB NOT NULL DEFAULT '{}',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (exploration_id, node_id),
    UNIQUE (exploration_id, id)
);

CREATE TABLE IF NOT EXISTS plan_edges (
    id              BIGSERIAL PRIMARY KEY,
    exploration_id  BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    from_node       BIGINT NOT NULL,
    to_node         BIGINT NOT NULL,
    rel             TEXT NOT NULL DEFAULT 'depends_on'
                      CHECK (rel IN ('depends_on', 'derived_from', 'yields')),
    UNIQUE (exploration_id, from_node, to_node, rel),
    CHECK (from_node <> to_node),
    FOREIGN KEY (exploration_id, from_node)
        REFERENCES plan_nodes (exploration_id, id) ON DELETE CASCADE,
    FOREIGN KEY (exploration_id, to_node)
        REFERENCES plan_nodes (exploration_id, id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS plan_checkpoints (
    id              BIGSERIAL PRIMARY KEY,
    exploration_id  BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    round_no        BIGINT NOT NULL DEFAULT 0 CHECK (round_no >= 0),
    snapshot        JSONB NOT NULL DEFAULT '{}',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_plan_nodes_exp ON plan_nodes (exploration_id, status);
CREATE INDEX IF NOT EXISTS idx_plan_edges_to ON plan_edges (exploration_id, to_node);
CREATE INDEX IF NOT EXISTS idx_plan_cp_exp_round ON plan_checkpoints (exploration_id, round_no DESC);

-- 同一条计划节点必须挂在同一条探索的节点上。
-- 应用路径还会在 INSERT ... SELECT 里再滤一次；这里挡住绕过 Go 的直写。
CREATE OR REPLACE FUNCTION plan_nodes_same_exploration() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM public.exploration_nodes en
        WHERE en.id = NEW.node_id AND en.exploration_id = NEW.exploration_id
    ) THEN
        RAISE EXCEPTION '计划节点必须属于同一条探索'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS trg_plan_nodes_same_exp ON plan_nodes;
CREATE TRIGGER trg_plan_nodes_same_exp
    BEFORE INSERT OR UPDATE OF node_id, exploration_id ON plan_nodes
    FOR EACH ROW EXECUTE FUNCTION plan_nodes_same_exploration();

DROP TRIGGER IF EXISTS trg_plan_nodes_upd ON plan_nodes;
CREATE TRIGGER trg_plan_nodes_upd
    BEFORE UPDATE ON plan_nodes
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();
