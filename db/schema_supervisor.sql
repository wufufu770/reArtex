-- D-01B 监督器状态与迁移历史。
--
-- 为什么单独成文件：db/schema.sql 是 RESERVED。scripts/db-role-bootstrap.sh
-- 会按 db/schema_*.sql 幂等应用本文件；启动期再由
-- db.EnsureSupervisorSchema 用迁移连接补一次。
--
-- 卡面把这段 DDL 并进 D-02 的 schema_plan_dag.sql。D-02 还没做，不能等那张表。
-- 这里先单独落。D-02 落地时不要再改这些列的含义。
--
-- supervisor_history.task_id 按卡面引用 explorations(id)，不是 tasks.id。
-- 引擎里的任务 id 是 tasks.id，查询时用 tasks.exploration_id 去连。
--
-- supervisor_enabled 默认 false。现有循环不读这列，所以存量任务行为不变。
-- supervisor_entered_at 是进入当前状态的时间。存量行用迁移时刻填上，
-- 打开开关时若仍是 PREPARING，由 Go 侧把进入时间拨到现在，避免一打开就超时。
--
-- CHECK 不能靠 ADD COLUMN IF NOT EXISTS 顺带幂等：列已在时整句跳过，
-- 约束不会补上。所以列与命名约束分开，约束先 DROP 再 ADD（启动迁移锁内）。

ALTER TABLE tasks ADD COLUMN IF NOT EXISTS supervisor_enabled BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE explorations ADD COLUMN IF NOT EXISTS supervisor_state TEXT NOT NULL DEFAULT 'PREPARING';
ALTER TABLE explorations ADD COLUMN IF NOT EXISTS supervisor_entered_at TIMESTAMPTZ NOT NULL DEFAULT now();

ALTER TABLE explorations DROP CONSTRAINT IF EXISTS ck_explorations_supervisor_state;
ALTER TABLE explorations ADD CONSTRAINT ck_explorations_supervisor_state
    CHECK (supervisor_state IN (
        'PREPARING','PLANNING','EXECUTING','VERIFYING','WAITING',
        'PAUSED','COMPLETING','DONE','FAILED','ABORTED'
    ));

CREATE TABLE IF NOT EXISTS supervisor_history (
    id          BIGSERIAL PRIMARY KEY,
    task_id     BIGINT NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    from_state  TEXT NOT NULL,
    to_state    TEXT NOT NULL,
    event_kind  TEXT NOT NULL,
    actor       TEXT NOT NULL DEFAULT 'system',
    reason      TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE supervisor_history DROP CONSTRAINT IF EXISTS ck_supervisor_history_states;
ALTER TABLE supervisor_history ADD CONSTRAINT ck_supervisor_history_states
    CHECK (
        from_state IN (
            'PREPARING','PLANNING','EXECUTING','VERIFYING','WAITING',
            'PAUSED','COMPLETING','DONE','FAILED','ABORTED'
        )
        AND to_state IN (
            'PREPARING','PLANNING','EXECUTING','VERIFYING','WAITING',
            'PAUSED','COMPLETING','DONE','FAILED','ABORTED'
        )
    );

CREATE INDEX IF NOT EXISTS idx_supervisor_history_task ON supervisor_history(task_id, created_at);
CREATE INDEX IF NOT EXISTS idx_tasks_supervisor_enabled
    ON tasks(id) WHERE supervisor_enabled AND deleted_at IS NULL;
