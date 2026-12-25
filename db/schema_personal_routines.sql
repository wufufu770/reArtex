-- PA-DUET-3（0.18.234）Owner 例行巡检（Routines）——独立幂等 DDL（仿 db/schema_personal.sql）。
--
-- 纪律：
--   - 单例 Owner：owner_id 恒为 0，用 CHECK 挡住第二组 Owner 行（与 preferences 同口径）；
--   - 动作枚举冻结在四个确定性只读巡检动作：只产出 events / 待审草稿，绝不自动创建或
--     启动渗透任务，绝不直写 tasks / delegations 状态；
--   - 同 (routine_id, window_key) 幂等由 personal_routine_runs 的 UNIQUE 约束在库层兜底，
--     调度器每 tick 去重写由该约束裁定（暂停/删除即时生效：调度器只读 enabled 行，
--     且认领时再验一次 enabled）；
--   - 只存配置/窗口/待审草稿，不承载凭据、不承载自由文本 system prompt。

CREATE TABLE IF NOT EXISTS personal_routines (
    id             BIGSERIAL PRIMARY KEY,
    owner_id       BIGINT NOT NULL DEFAULT 0 CHECK (owner_id = 0),
    name           TEXT NOT NULL,
    action         TEXT NOT NULL
                   CHECK (action IN ('check_blocked','digest_findings',
                                     'remind_objective_criterion','scan_token_budget')),
    interval_hours BIGINT NOT NULL DEFAULT 24 CHECK (interval_hours BETWEEN 1 AND 168),
    enabled        BOOLEAN NOT NULL DEFAULT true,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_personal_routines_enabled
    ON personal_routines(enabled) WHERE enabled;

CREATE TABLE IF NOT EXISTS personal_routine_runs (
    id          BIGSERIAL PRIMARY KEY,
    routine_id  BIGINT NOT NULL REFERENCES personal_routines(id) ON DELETE CASCADE,
    window_key  TEXT NOT NULL,
    action      TEXT NOT NULL
                CHECK (action IN ('check_blocked','digest_findings',
                                  'remind_objective_criterion','scan_token_budget')),
    -- 待审草稿（确定性模板 JSON，绝不自动执行、绝不写入任务状态）
    draft       JSONB NOT NULL DEFAULT '{}',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (routine_id, window_key)
);

CREATE INDEX IF NOT EXISTS idx_personal_routine_runs_created
    ON personal_routine_runs(created_at DESC);
