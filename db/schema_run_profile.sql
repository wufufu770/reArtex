-- 运行档位（Run Profile）表（D-03-W1，0.15.142）。
--
-- 纪律（与 schema_worker_knowledge.sql 同款）：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等，启动期由 EnsureRunProfileSchema
--     应用；scripts/db-role-bootstrap.sh 按 db/schema_*.sql glob 幂等应用。
--   - 独立表方案：tasks 表无 run_profile 列（核对确认）——档位是任务的操作
--     语义面，单独建表便于审计与乐观锁。
--   - 模型侧零写路径：本表只经人工变更通道（D-03-W3 API，requireAuth）写；
--     agent 工具清单不存在改档工具（W2 grep 测试钉死）。created_by/updated_by
--     恒为人工身份。
--   - 预算/并发上限列先落库不接线（D-13 自适应算力消费）；0 = 未设。
--   - 无记录默认 L1 不是放行而是最严档（T3 一律升级人工）——GetOrDefault 的
--     fail-closed 口径见 db/run_profile.go。

CREATE TABLE IF NOT EXISTS run_profiles (
    id             BIGSERIAL PRIMARY KEY,
    task_id        BIGINT      NOT NULL UNIQUE REFERENCES tasks(id) ON DELETE CASCADE,
    level          TEXT        NOT NULL DEFAULT 'L1' CHECK (level IN ('L1','L2','L3')),
    budget_tokens  BIGINT      NOT NULL DEFAULT 0,  -- D-13 消费；0=未设
    max_concurrency INT        NOT NULL DEFAULT 0,  -- D-13 消费；0=未设
    created_by     TEXT        NOT NULL DEFAULT 'human',
    updated_by     TEXT        NOT NULL DEFAULT 'human',
    version        INT         NOT NULL DEFAULT 1,  -- 乐观锁（人工变更通道）
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now());
