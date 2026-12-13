-- 删除审批状态机扩展到八值（AUTO-49 / 0.18.27）。
--
-- 为什么单独成文件：db/schema_delete_approvals.sql 是 AUTO-25 起的既有幂等 DDL，
-- 本轮各卡一律不改它；存量表的演进走「独立幂等 DDL 文件 + Ensure*Schema +
-- db.Open 启动接线 + markRuntimeSchemasReady 登记」的既定管线（见 db/db.go 迁移块、
-- db/role.go、db/schema_ready_test.go）。
--
-- ── 这次扩的是什么 ───────────────────────────────────────────────────────
-- 状态 CHECK 从五值扩到八值，补 queued / executing / failed：
--   pending → approved | denied | expired
--   approved → queued
--   queued → executing
--   executing → consumed | failed
-- denied / expired / consumed / failed 是终态（无出边）。failed **不自动重试**
-- （重复执行风险），需要再次执行时重新发起审批。
--
-- 「批准 ≠ 执行」：批准 API 只把 pending 翻 approved 并入队到 queued，**不执行任何
-- 工具**；queued → executing → consumed/failed 的执行腿由 AUTO-57 的宿主回放执行器
-- 承担。本文件只放行这三个状态值落库，不实现执行腿。
--
-- ── 幂等与并发安全 ───────────────────────────────────────────────────────
-- * 表不存在（EnsureDeleteApprovalsSchema 还没跑）⇒ 直接返回，不建表；
-- * 约束已含 queued/executing/failed ⇒ 直接返回——**每次启动都不重排热表约束**；
-- * 两个连接同时应用 ⇒ pg_advisory_xact_lock 串行化「读定义 → 换约束」，后到的
--   连接重读定义后走幂等分支；
-- * 换约束用 ADD ... NOT VALID + VALIDATE CONSTRAINT：ADD 只短暂持锁，校验走
--   SHARE UPDATE EXCLUSIVE，不长时间阻塞读写。
--
-- ── 存量数据校验（换约束前，本文件内已做；手工复核用同一份 SQL）──────────
--   SELECT status, count(*) FROM delete_approvals GROUP BY status ORDER BY 1;
--   -- 任何不在八值内的 status 都会让本文件 RAISE EXCEPTION 并整体回滚（不半途换约束）：
--   SELECT count(*) FROM delete_approvals
--    WHERE status NOT IN ('pending','approved','denied','expired','consumed',
--                         'queued','executing','failed');
--
-- ── 运维：备份 / 回滚 ────────────────────────────────────────────────────
-- 备份（迁移前，只读导出；DSN 用占位符，勿写进提交信息或日志）：
--   pg_dump -t delete_approvals "$DSN" > delete_approvals.bak.sql
--
-- 回滚（恢复五值约束；先确认没有新三值的行，否则 ADD 会失败）：
--   SELECT count(*) FROM delete_approvals
--    WHERE status IN ('queued','executing','failed');
--   ALTER TABLE delete_approvals DROP CONSTRAINT IF EXISTS delete_approvals_status_check;
--   ALTER TABLE delete_approvals ADD CONSTRAINT delete_approvals_status_check
--       CHECK (status IN ('pending','approved','denied','expired','consumed'));
--   （回滚前应先让批准 API 下线：批准路径会写 queued，五值约束在位时该写入会被
--     23514 拒掉 ⇒ 批准返回 500，不静默放行。）

DO $$
DECLARE
    rel     regclass := to_regclass('delete_approvals');
    r       record;
    has_new boolean := false;
BEGIN
    IF rel IS NULL THEN
        RETURN; -- 台账还没建：本文件只做约束演进，不建表
    END IF;

    -- 并发安全：同一把事务级咨询锁串行化「读约束定义 → 换约束」。
    PERFORM pg_advisory_xact_lock(hashtext('artex.delete_approvals.status_check'));

    FOR r IN
        SELECT c.conname, pg_get_constraintdef(c.oid) AS def
          FROM pg_constraint c
         WHERE c.conrelid = rel AND c.contype = 'c'
           AND pg_get_constraintdef(c.oid) ILIKE '%status%'
    LOOP
        IF r.def LIKE '%''queued''%' AND r.def LIKE '%''executing''%' AND r.def LIKE '%''failed''%' THEN
            has_new := true;
        END IF;
    END LOOP;

    IF has_new THEN
        RETURN; -- 已就位：幂等，不重排热表约束
    END IF;

    -- 先校验存量数据：任何超出八值的 status 都让整段 DDL 回滚（不半途换约束）。
    IF EXISTS (SELECT 1 FROM delete_approvals
                WHERE status NOT IN ('pending','approved','denied','expired','consumed',
                                     'queued','executing','failed')) THEN
        RAISE EXCEPTION 'delete_approvals 存在超出八值状态机的 status，拒绝换约束（先清理脏数据，校验 SQL 见本文件注释）';
    END IF;

    -- 丢掉本表上所有与 status 相关的 CHECK（按名字动态删；表上只有状态这一个 CHECK），
    -- 再加八值约束。留着旧的五值约束会让 queued/executing/failed 写不进去。
    FOR r IN
        SELECT c.conname
          FROM pg_constraint c
         WHERE c.conrelid = rel AND c.contype = 'c'
           AND pg_get_constraintdef(c.oid) ILIKE '%status%'
    LOOP
        EXECUTE format('ALTER TABLE delete_approvals DROP CONSTRAINT %I', r.conname);
    END LOOP;

    ALTER TABLE delete_approvals
        ADD CONSTRAINT delete_approvals_status_check
        CHECK (status IN ('pending','approved','denied','expired','consumed',
                          'queued','executing','failed')) NOT VALID;

    ALTER TABLE delete_approvals VALIDATE CONSTRAINT delete_approvals_status_check;
END $$;

COMMENT ON CONSTRAINT delete_approvals_status_check ON delete_approvals IS
    '删除审批状态机八值（AUTO-49）：pending → approved|denied|expired；approved → queued；queued → executing；executing → consumed|failed；其余转移非法';
