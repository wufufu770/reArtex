-- 删除审批单绑定任务授权范围版本（AUTO-48 / 0.18.26）。
--
-- 为什么单独成文件：db/schema_delete_approvals.sql 是 AUTO-25 起的既有幂等 DDL，
-- 本轮各卡一律不改它；存量表的演进走「独立幂等 DDL 文件 + Ensure*Schema +
-- db.Open 启动接线 + markRuntimeSchemasReady 登记」的既定管线（见 db/db.go 迁移块、
-- db/role.go、db/schema_ready_test.go）。
--
-- ── 这一列是什么 ─────────────────────────────────────────────────────────
-- 审批单在建单时记下**当时**的任务授权范围版本（db/task_scope_version.go 的
-- ScopeVersionOf 口径：task_scope 行每发生一次 INSERT / UPDATE / DELETE 含外键
-- 级联删除，version 自增 1）。宿主回放核销时，语句内再读一次**当前**版本并要求
-- 相等 ⇒ 范围一旦变更，旧审批失效、必须重新审批。
--
-- 「已批准」因此被拆成两段：审批有效性（这一列 + status + expires_at + 全绑定）
-- 与当前执行许可（闸核重跑的 scope 校验与动作识别）。批准状态永远不构成白名单。
--
-- ── 默认值口径 ───────────────────────────────────────────────────────────
-- NOT NULL DEFAULT 0：0 是合法版本值（该任务的范围自迁移以来从未变更过，见
-- db/task_scope_version.go）。存量行（建在本列之前）取 0：
--   * 若该任务此后发生过范围变更（当前版本 >= 1）⇒ 核销条件不成立 ⇒ 旧审批失效
--     （fail-closed，符合本卡目标）；
--   * 若该任务的范围自迁移以来确实没变过（当前版本仍为 0）⇒ 审批继续有效——
--     范围没变就没有「旧审批失效」的理由。
-- 建单路径**不会**写 0 冒充「未变更」：db.CreateDeleteApproval 用
-- db.ScopeVersionOf 读版本，读不到（任务不存在/报错）即 fail-closed 不建单。
--
-- ── 为什么没有索引 ───────────────────────────────────────────────────────
-- 该列只在核销语句的 WHERE 里与主键行一起判定（同一行、一次索引查找），不单独
-- 做过滤面，故不加索引。
--
-- ── 运维：备份 / 校验 / 回滚 ─────────────────────────────────────────────
-- 备份（迁移前，只读导出；DSN 用占位符，勿写进提交信息或日志）：
--   pg_dump -t delete_approvals "$DSN" > delete_approvals.bak.sql
--
-- 校验（迁移后）：
--   -- 列在位且非空
--   SELECT count(*) FROM information_schema.columns
--    WHERE table_name='delete_approvals' AND column_name='scope_version'
--      AND is_nullable='NO' AND data_type='bigint';
--   -- 存量行均为 0（DEFAULT 落值）
--   SELECT count(*) FROM delete_approvals WHERE scope_version IS NULL;
--
-- 回滚（撤销本卡全部效果）：
--   ALTER TABLE delete_approvals DROP COLUMN IF EXISTS scope_version;
--   （回滚前应先让核销侧下线：核销语句引用该列，列不在 ⇒ 语句报错 ⇒ 闸门侧
--     按基础设施故障 fail-closed 拒绝，不会静默放行。）

ALTER TABLE delete_approvals
    ADD COLUMN IF NOT EXISTS scope_version BIGINT NOT NULL DEFAULT 0;

COMMENT ON COLUMN delete_approvals.scope_version IS
    '建单时的任务授权范围版本（db.ScopeVersionOf 口径）；回放核销时必须等于当前版本，范围变更即令旧审批失效';
