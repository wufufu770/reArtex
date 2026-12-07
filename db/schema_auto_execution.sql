-- AUTO-05 任务执行档迁移（tasks 九列：difficulty_mode / execution_depth /
-- execution_depth_mode / execution_topology / resolved_topology /
-- auto_confidence / auto_reason / auto_decided_at / auto_fallback）。
--
-- 为什么单独成文件：db/schema.sql 是 RESERVED（C-01 同款纪律）。
-- scripts/db-role-bootstrap.sh 会按 db/schema_*.sql 幂等应用本文件；
-- 启动期再由 db.EnsureAutoExecutionSchema 用迁移连接补一次。
--
-- 存量任务纪律（卡面原文）：difficulty_mode / execution_depth_mode 首次
-- 落列先标 'manual'——存量任务不是 AUTO 分类产物，升级后不得被自动改写；
-- 列默认随即翻成 'auto'，新任务默认走 AUTO 判定。execution_depth 存量统一
-- 'standard'（默认档），resolved_topology 统一 'single'（不派生语义）。
-- 全程只动列与默认，不 UPDATE 任何既有行。
--
-- CHECK 不能靠 ADD COLUMN IF NOT EXISTS 顺带幂等（C-01 同款）：列已在时
-- 整句跳过，约束不会补上。所以列与命名约束分开，约束先 DROP 再 ADD
-- （启动迁移锁内）。约束命名沿用本仓 ck_tasks_* 惯例（卡面骨架写的是
-- tasks_*_ck，骨架本身声明「不应直接原样运行」，以仓库惯例为准）。

ALTER TABLE tasks ADD COLUMN IF NOT EXISTS difficulty_mode TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE tasks ALTER COLUMN difficulty_mode SET DEFAULT 'auto';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS execution_depth TEXT NOT NULL DEFAULT 'standard';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS execution_depth_mode TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE tasks ALTER COLUMN execution_depth_mode SET DEFAULT 'auto';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS execution_topology TEXT NOT NULL DEFAULT 'auto';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS resolved_topology TEXT NOT NULL DEFAULT 'single';
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS auto_confidence REAL NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS auto_reason JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS auto_decided_at TIMESTAMPTZ;
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS auto_fallback BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS ck_tasks_difficulty_mode;
ALTER TABLE tasks ADD CONSTRAINT ck_tasks_difficulty_mode
    CHECK (difficulty_mode IN ('auto', 'manual'));

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS ck_tasks_execution_depth;
ALTER TABLE tasks ADD CONSTRAINT ck_tasks_execution_depth
    CHECK (execution_depth IN ('quick', 'standard', 'deep', 'comprehensive'));

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS ck_tasks_execution_depth_mode;
ALTER TABLE tasks ADD CONSTRAINT ck_tasks_execution_depth_mode
    CHECK (execution_depth_mode IN ('auto', 'manual'));

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS ck_tasks_execution_topology;
ALTER TABLE tasks ADD CONSTRAINT ck_tasks_execution_topology
    CHECK (execution_topology IN ('auto', 'single', 'delegated'));

ALTER TABLE tasks DROP CONSTRAINT IF EXISTS ck_tasks_resolved_topology;
ALTER TABLE tasks ADD CONSTRAINT ck_tasks_resolved_topology
    CHECK (resolved_topology IN ('single', 'delegated'));

CREATE INDEX IF NOT EXISTS idx_tasks_auto_topology
    ON tasks(resolved_topology, updated_at DESC)
    WHERE deleted_at IS NULL;
