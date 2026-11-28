-- Plan DAG 与 Supervisor 持久化（D-01B / D-02，0.15.126）。
--
-- 纪律（与 schema_edge.sql 同款）：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等，启动期由 EnsurePlanDagSchema
--     应用；scripts/db-role-bootstrap.sh 按 db/schema_*.sql glob 幂等应用，无需另登记。
--   - D-01 卡「怎么做 1」：Supervisor 状态与迁移历史和 Plan DAG 共用同一批迁移，
--     避免两次 DDL。
--   - supervisor_history.task_id 引用 explorations(id)：监督器的键是探索（任务
--     1:1 探索，tasks.exploration_id 指向 explorations）；store 层负责把任务 id
--     解析成探索 id，本表只认探索 id。

-- ── Supervisor 持久化（D-01B）───────────────────────────────────────────────
-- 没迁移过的任务按列默认 PREPARING + now()，与内存实现「第一次见到按 PREPARING」
-- 的语义一致。entered_at 是 D-01A memStore 的 st.entered 对应物：MaxStay 超时扫描
-- 与「当前态停留时长」的展示都读它。
ALTER TABLE explorations ADD COLUMN IF NOT EXISTS supervisor_state TEXT NOT NULL DEFAULT 'PREPARING';
ALTER TABLE explorations ADD COLUMN IF NOT EXISTS supervisor_state_entered_at TIMESTAMPTZ NOT NULL DEFAULT now();
-- 幂等补 CHECK：ADD COLUMN 幂等但约束不会顺带补上——先删后加
-- （与 schema_task_difficulty.sql 的 ck_tasks_difficulty 同款手法）。
ALTER TABLE explorations DROP CONSTRAINT IF EXISTS ck_explorations_supervisor_state;
ALTER TABLE explorations ADD CONSTRAINT ck_explorations_supervisor_state
    CHECK (supervisor_state IN
        ('PREPARING','PLANNING','EXECUTING','VERIFYING','WAITING','PAUSED','COMPLETING','DONE','FAILED','ABORTED'));

CREATE TABLE IF NOT EXISTS supervisor_history (
    id BIGSERIAL PRIMARY KEY,
    task_id BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    from_state TEXT NOT NULL,
    to_state TEXT NOT NULL,
    event_kind TEXT NOT NULL,
    actor TEXT NOT NULL DEFAULT 'system',
    reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS idx_supervisor_history_task ON supervisor_history(task_id, created_at);

-- ── Plan DAG（D-02）────────────────────────────────────────────────────────
-- 不复制意图行：node_id 外键引用 exploration_nodes(id)（意图/目标节点已在
-- db/schema.sql），DAG 只存规划层元数据（依赖、优先级、预算、重试、检查点指针、
-- 乐观并发版本号）。重启/bundle 重建后 planner 按库内权威状态重建待办。
CREATE TABLE IF NOT EXISTS plan_nodes (
    id BIGSERIAL PRIMARY KEY,
    exploration_id BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    node_id BIGINT NOT NULL REFERENCES exploration_nodes(id) ON DELETE CASCADE,
    kind TEXT NOT NULL DEFAULT 'step'           CHECK (kind IN ('step','milestone')),
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending','in_progress','completed','failed','skipped')),
    priority INT NOT NULL DEFAULT 0,
    budget_tokens INT NOT NULL DEFAULT 0,        -- 本节点 token 预算（0=继承任务预算）
    max_retries INT NOT NULL DEFAULT 2,
    retries_used INT NOT NULL DEFAULT 0,
    checkpoint_id BIGINT,                        -- 最新检查点（plan_checkpoints.id）
    version INT NOT NULL DEFAULT 1,              -- 乐观并发版本号（读清单→决策→写清单）
    payload JSONB NOT NULL DEFAULT '{}',         -- 步骤描述、准入条件、产物指针
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (exploration_id, node_id));
CREATE INDEX IF NOT EXISTS idx_plan_nodes_exp ON plan_nodes(exploration_id, status);

-- 依赖边：from = 被依赖（前置）节点，to = 依赖方。ReadyNodes 只放行
-- 「全部 from 依赖 completed」的 to 节点。rel 语义对齐 db/constants.go 的
-- RelDerivedFrom / RelYields（血缘/产出），depends_on 是调度语义。
CREATE TABLE IF NOT EXISTS plan_edges (
    id BIGSERIAL PRIMARY KEY,
    exploration_id BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    from_node BIGINT NOT NULL REFERENCES plan_nodes(id) ON DELETE CASCADE,
    to_node BIGINT NOT NULL REFERENCES plan_nodes(id) ON DELETE CASCADE,
    rel TEXT NOT NULL DEFAULT 'depends_on' CHECK (rel IN ('depends_on','derived_from','yields')),
    UNIQUE (exploration_id, from_node, to_node, rel));

-- 检查点：每轮 planner 结束 + 每个意图结算后各写一条；snapshot 是加速不是权威
-- （权威永远是 exploration_nodes 的真实 state，RebuildAfterRestart 按它回位）。
CREATE TABLE IF NOT EXISTS plan_checkpoints (
    id BIGSERIAL PRIMARY KEY,
    exploration_id BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    round_no BIGINT NOT NULL DEFAULT 0,          -- 对齐 explorations.round_no
    snapshot JSONB NOT NULL DEFAULT '{}',        -- {nodes:[{id,status,version}], frontier:[...]}
    created_at TIMESTAMPTZ NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS idx_plan_cp_exp_round ON plan_checkpoints(exploration_id, round_no DESC);

-- ── 意图租约（D-05，0.15.128）────────────────────────────────────────────────
-- running 意图带有时限租约：worker 心跳续租；崩了（panic/LLM 挂起/run 卡住）
-- 租约过期后自动回 open 可被重新认领。claimed_by/claimed_at 由此从「观测数据」
-- 升级为调度依据（T5 注释的旧口径作废——两条认领路径都必须写这三个列）。
-- NULL = 旧行无租约（兼容：心跳对 NULL 也放行续租，回收器只回收显式过期的行）。
ALTER TABLE exploration_nodes ADD COLUMN IF NOT EXISTS lease_expires_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS idx_nodes_lease_sweep
    ON exploration_nodes(state, lease_expires_at) WHERE state = 'running';
