-- 删除审批单绑定**建单侧运行面身份**（AUTO-59 / 0.18.38）。
--
-- 为什么单独成文件：db/schema_delete_approvals.sql 是 AUTO-25 起的既有幂等 DDL，
-- 历卡一律不改；存量表的演进走「独立幂等 DDL 文件 + Ensure*Schema + db.Open 启动
-- 接线 + markRuntimeSchemasReady 登记」的既定管线（范例见
-- db/schema_delete_approval_scope_version.sql）。
--
-- ── 这三列是什么 ─────────────────────────────────────────────────────────
-- 审批单记下**发起那一次删除的运行面**三面，核销时与回放那一次逐字比对：
--   agent_key   = agent.AgentKeyFrom(ctx)          （哪条 lane：worker / auditor …）
--   intent_id   = agent.RunInfo.IntentID           （哪个意图；> 0 才受 SoD 管）
--   working_dir = permission.Context.WorkingDir    （= 执行时 ToolContext.WorkingDir）
-- 三者合起来才把「同一份 argv」升格为「同一批文件」：相对路径按同一基目录解析，
-- 且交叉意图不得互相借用审批单（AUTO-58 记录的跨目录目标借用）。
--
-- ── 为什么 NULLABLE 且无 DEFAULT ─────────────────────────────────────────
-- NULL = 「建单时没有绑定运行面身份」= 存量行（建在本列之前）。
-- 核销谓词是精确相等，NULL 永不等于任何值（SQL 三值逻辑）⇒ 存量单不可核销
-- （fail-closed）；到期由既有 ExpireDeleteApprovals 翻 expired 并销毁凭证。
-- 刻意**不写** DEFAULT ''/0：''、0、'/'、进程 cwd 都是「看起来像绑定了」的假值，
-- intent_id=0 更等于「不受 SoD 管」（见 agent/sod_scope.go）——用默认值等于伪造身份。
-- 新行永远非 NULL：db.CreateDeleteApproval 先在 Go 侧校验（空值直接拒建单）；
-- 下面的 CHECK 是给未来回归用的兜底（NOT VALID 加、随后 VALIDATE 既有存量行）。
--
-- ── 并发首启（42710）────────────────────────────────────────────────────
-- ADD COLUMN IF NOT EXISTS 本身幂等；约束段是「查 → 加」两步，两个连接同时首启
-- 可能撞 duplicate_object（42710：另一个连接刚加上同名约束）。
-- 处理：捕获 42710 后按「已在位即忽略」处理（不加咨询锁，也不引入新的锁面）。
-- 撞到的一方跳过后照样执行 VALIDATE CONSTRAINT：约束此时已存在，校验幂等
-- （后到者在锁上等待，随后看到已校验、空转返回）。
--
-- ── 为什么没有索引 ───────────────────────────────────────────────────────
-- 三列只在核销语句的 WHERE 里与主键行一起判定（同一行、一次索引查找），不单独
-- 做过滤面，故不加索引。
--
-- ── 运维：校验 / 回滚 ────────────────────────────────────────────────────
-- 校验（迁移后）：
--   SELECT column_name, is_nullable, data_type FROM information_schema.columns
--    WHERE table_name='delete_approvals'
--      AND column_name IN ('agent_key','intent_id','working_dir');   -- 三列均 YES
--   SELECT count(*) FROM delete_approvals WHERE agent_key IS NOT NULL; -- 存量行应为 0
--
-- 回滚（撤销本卡全部效果）：
--   ALTER TABLE delete_approvals DROP CONSTRAINT IF EXISTS delete_approvals_run_identity_binding;
--   ALTER TABLE delete_approvals
--       DROP COLUMN IF EXISTS agent_key, DROP COLUMN IF EXISTS intent_id,
--       DROP COLUMN IF EXISTS working_dir;
--   （回滚前应让核销侧下线：核销语句引用这三列，列不在 ⇒ 语句报错 ⇒ 闸门侧按
--     基础设施故障 fail-closed 拒绝，不会静默放行。）

ALTER TABLE delete_approvals
    ADD COLUMN IF NOT EXISTS agent_key   TEXT,
    ADD COLUMN IF NOT EXISTS intent_id   BIGINT,
    ADD COLUMN IF NOT EXISTS working_dir TEXT;

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
         WHERE conrelid = 'delete_approvals'::regclass
           AND conname  = 'delete_approvals_run_identity_binding'
    ) THEN
        BEGIN
            ALTER TABLE delete_approvals
                ADD CONSTRAINT delete_approvals_run_identity_binding CHECK (
                        (agent_key   IS NULL OR btrim(agent_key)   <> '')
                    AND (intent_id   IS NULL OR intent_id > 0)
                    AND (working_dir IS NULL OR btrim(working_dir) <> '')
                ) NOT VALID;
        EXCEPTION WHEN duplicate_object THEN
            -- 42710：并发首启时另一连接刚加上同名约束 ⇒ 已在位，按幂等忽略。
            -- 捕获后这次 ADD 的子事务已回滚，下面照样 VALIDATE。
            NULL;
        END;
        ALTER TABLE delete_approvals VALIDATE CONSTRAINT delete_approvals_run_identity_binding;
    END IF;
END $$;

COMMENT ON COLUMN delete_approvals.agent_key IS
    '建单侧运行面身份：agent lane key（agent.AgentKeyFrom(ctx) 口径）；NULL=未绑定（存量行），核销必失败';
COMMENT ON COLUMN delete_approvals.intent_id IS
    '建单侧运行面身份：agent.RunInfo.IntentID（>0；SoD 受管判据，见 agent/sod_scope.go）；NULL=未绑定，核销必失败';
COMMENT ON COLUMN delete_approvals.working_dir IS
    '建单侧运行面身份：permission.Context.WorkingDir（=执行时 ToolContext.WorkingDir，见 third_party/norma/harness/tools.go）；NULL=未绑定，核销必失败';
