-- J-01（0.15.219）持久 Owner 上下文——五张新表（幂等应用，仿 schema_strategy.sql
-- 的独立文件模式）。表名按 Plan A 原文：personal_projects / objectives /
-- delegations / preferences / events。
--
-- 单用户系统（深度分析 §1.4）：preferences 的 owner_id 恒为 0（单例 Owner），
-- 用 CHECK 把「第二组 Owner 行」挡在库外——二选一取「写不进去」（比「读不到」
-- 更早失败、更可测试）。
--
-- 凭据纪律：五张表只放偏好/事实/状态，任何凭据类值在写入路径被拒
-- （server/personal_memory.go 的 credentialHit + 审计链），表结构不承载凭据。

CREATE TABLE IF NOT EXISTS personal_projects (
    id          BIGSERIAL PRIMARY KEY,
    company_id  BIGINT REFERENCES companies(id) ON DELETE CASCADE,
    name        TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    status      TEXT NOT NULL DEFAULT 'active'
                CHECK (status IN ('active','paused','completed','archived')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS objectives (
    id         BIGSERIAL PRIMARY KEY,
    project_id BIGINT NOT NULL REFERENCES personal_projects(id) ON DELETE CASCADE,
    title      TEXT NOT NULL,
    -- 可验证的判定标准（C-05 goal_met 闸门同原则：目标必须有可核验的达成口径）。
    criterion  TEXT NOT NULL DEFAULT '',
    status     TEXT NOT NULL DEFAULT 'open'
               CHECK (status IN ('open','met','unmet','abandoned')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS delegations (
    id         BIGSERIAL PRIMARY KEY,
    project_id BIGINT REFERENCES personal_projects(id) ON DELETE SET NULL,
    -- 关联的渗透测试任务（tasks.id）。刻意不设外键直连：任务会归档/删除，
    -- 级联断链会把委派历史一起拖走（委派是事实记录，存活期长于任务）。
    task_id    BIGINT,
    state      TEXT NOT NULL DEFAULT 'created'
               CONSTRAINT delegations_state_machine_check
               CHECK (state IN ('created','planned','queued','running','blocked',
                                'completed','verified','reported','failed')),
    payload    JSONB NOT NULL DEFAULT '{}',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- STEP3 C-P1-3：与 server/personal_delegation.go 的 delegationTransitions 迁移表
-- 状态集合一致的命名 CHECK（旧库只有内联自动命名约束时幂等追加，不破坏既有合法状态）。
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'delegations'::regclass
          AND conname = 'delegations_state_machine_check'
    ) THEN
        ALTER TABLE delegations ADD CONSTRAINT delegations_state_machine_check
            CHECK (state IN ('created','planned','queued','running','blocked',
                             'completed','verified','reported','failed'));
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS preferences (
    id         BIGSERIAL PRIMARY KEY,
    owner_id   BIGINT NOT NULL DEFAULT 0
               CHECK (owner_id = 0), -- 单例 Owner：全库只用 owner_id=0 一组行
    scope      TEXT NOT NULL DEFAULT 'owner'
               CHECK (scope IN ('owner','project','task-hall','chat')),
    scope_ref  BIGINT NOT NULL DEFAULT 0, -- scope=project 时为 project_id，其余为 0
    pref_key   TEXT NOT NULL,
    pref_value TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (owner_id, scope, scope_ref, pref_key)
);

CREATE TABLE IF NOT EXISTS events (
    id          BIGSERIAL PRIMARY KEY,
    event_type  TEXT NOT NULL, -- task_blocked / finding_pending_review / project_idle /...
    project_id  BIGINT REFERENCES personal_projects(id) ON DELETE SET NULL,
    task_id     BIGINT,
    payload     JSONB NOT NULL DEFAULT '{}',
    handled     BOOLEAN NOT NULL DEFAULT false,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_events_unhandled ON events(handled, created_at DESC) WHERE NOT handled;
