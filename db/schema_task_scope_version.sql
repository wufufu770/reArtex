-- 任务授权范围版本（AUTO-45 / 0.18.21）
--
-- 为什么单独成文件：db/schema.sql 是保留文件（go:embed 基线），存量表的演进一律
-- 走独立幂等 DDL 文件 + Ensure*Schema + db.Open 启动接线 + markRuntimeSchemasReady
-- 的既定管线（见 db/db.go 迁移块、db/role.go、db/schema_ready_test.go）。
--
-- ── 这份版本号是什么、不是什么 ───────────────────────────────────────────
-- 本表维护的是【授权范围变更计数】：task_scope 行每发生一次 INSERT / UPDATE /
-- DELETE（含 assets / companies / tasks 外键级联删除），该任务的 version 自增 1。
-- 它是**审批绑定与回放比对**用的版本：审批单绑定当时的 version，回放时再读一次，
-- 不等即判定「范围已变更、旧审批失效」。
--
-- ⚠️ 它与既有水位 ScopeVersionForTask（db/task_intelligence.go:84，
--    COALESCE(MAX(id),0) FROM task_scope）是**两件事**，不要混用：
--      * 水位 = 事件信封里的范围水位（events/dispatcher.go:216,223 → db/events.go），
--        用途是 TI 对象的关联标注，语义是「当前最大范围行 id」；
--      * 水位**不覆盖撤销**：删掉最大 id 的行后水位会回落，删掉非最大 id 的行后
--        水位完全不变，外键级联删除同样不抬水位 ⇒ 用它做审批绑定会漏判撤销。
--    **审批侧禁止使用水位**，一律读 db.ScopeVersionOf（本表）。
--    本卡不改 ScopeVersionForTask 的语义（server/ti_api.go:165 与
--    db/task_intelligence_test.go:155 TestScopeVersionWatermark 依赖它）。
--
-- ── 存储位置取舍：独立表，不加 tasks 列 ───────────────────────────────────
-- 放在独立窄表 task_scope_version 而不是 tasks.scope_version 列，理由四条：
--   1) 不碰热表行：范围写入按资产逐行插入（一个大任务几百次），若每次都 UPDATE
--      tasks 那一行，会与任务状态更新/删除（DeleteTaskCascadePrepared 先
--      SELECT ... FOR UPDATE 锁 tasks 行）争同一把行锁，并放大死锁面；
--   2) 不触发 trg_tasks_upd（schema.sql:571 BEFORE UPDATE → set_updated_at）：
--      范围变更会顺带改 tasks.updated_at，改变既有列表排序等行为——本卡要求
--      「回填与维护不得改变任何既有行为」；
--   3) 窄表 + 无索引列被更新 ⇒ 走 HOT 更新，配合 fillfactor 抑制膨胀；
--   4) 与归档恢复兼容：restore 先整任务删 task_scope 再回填，版本照常自增。
--   ⚠️ 刻意**不加** REFERENCES tasks(id) ON DELETE CASCADE：删任务时级联删除
--      task_scope 会触发本表触发器回写，若版本行已被同一次级联删掉，回写会因
--      父行已不存在而报 23503，整条 DELETE FROM tasks 失败。故版本行允许成为
--      孤儿（读取侧 ScopeVersionOf 以 tasks 行存在为前提，孤儿行不可达）；
--      清理 SQL 见文件末尾「运维」小节。

CREATE TABLE IF NOT EXISTS task_scope_version (
    task_id    BIGINT PRIMARY KEY,
    version    BIGINT NOT NULL DEFAULT 0 CHECK (version >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
) WITH (fillfactor = 70);

-- ── 触发器函数：一次行变更 = 该任务版本 +1 ───────────────────────────────
-- 安全性：SECURITY INVOKER（默认），依赖 db/role_grants.sql 的
-- GRANT ... ON ALL TABLES IN SCHEMA public + ALTER DEFAULT PRIVILEGES
-- （db.Open 每次启动在 Ensure*Schema 之后重授一次，新表自动进授权范围）。
-- 不做 SECURITY DEFINER：避免引入一个超级用户拥有的函数面。
--
-- 递增时机：task_scope 的 INSERT / UPDATE / DELETE **全部**递增，不加
-- 「值未变则跳过」的 WHEN 条件——方向 fail-closed：宁可多失效一次审批，
-- 也不漏判一次范围变更。UPDATE 若把行迁到另一个 task（OLD.task_id <>
-- NEW.task_id），两个任务各 +1。
--
-- 并发与原子性：单条 INSERT ... ON CONFLICT (task_id) DO UPDATE SET
-- version = task_scope_version.version + 1 由 PostgreSQL 在行锁下原子完成，
-- 并发事务在同一个 task_id 行上串行化（后一个等前一个提交后按最新值再 +1），
-- 因此严格单调、不丢增量。跨任务迁移时按 task_id 升序依次自增，
-- 固定加锁次序，避免两个事务以相反次序锁两行形成死锁。
CREATE OR REPLACE FUNCTION task_scope_version_bump() RETURNS trigger
LANGUAGE plpgsql AS $fn$
DECLARE
    v_old   BIGINT := NULL;
    v_new   BIGINT := NULL;
    v_first BIGINT;
    v_last  BIGINT;
    tid     BIGINT;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        v_old := OLD.task_id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        v_new := NEW.task_id;
    END IF;
    -- LEAST/GREATEST 忽略 NULL：单边为 NULL 时两边都等于那一个非空值。
    v_first := LEAST(v_old, v_new);
    v_last  := GREATEST(v_old, v_new);

    -- STEP3 A-P1-1：ScopeDigestForTask 的输入还包含「通过 task_relations
    -- 继承该任务范围的直接目标任务」（db/task_assets_context.go directTaskContextCTE）。
    -- 来源任务增删/修改 task_scope（含资产/公司级联删除）会改变目标任务的有效范围，
    -- 必须同步 bump 目标任务版本，否则 ScopeDigestForTask 命中陈旧缓存 ⇒ 范围绕过。
    -- 收集直接受影响任务 + 全部依赖其范围的目标任务，按 task_id 升序原子加锁。
    FOR tid IN
        SELECT DISTINCT u FROM unnest(
            ARRAY[v_first, v_last] ||
            ARRAY(SELECT task_id FROM task_relations
                  WHERE source_task_id = v_first OR source_task_id = v_last)
        ) AS u
        WHERE u IS NOT NULL
        ORDER BY 1
    LOOP
        INSERT INTO task_scope_version(task_id, version, updated_at)
        VALUES (tid, 1, now())
        ON CONFLICT (task_id) DO UPDATE
            SET version = task_scope_version.version + 1,
                updated_at = now();
    END LOOP;
    RETURN NULL; -- AFTER 行级触发器：返回值被忽略
END;
$fn$;

-- ── 触发器：幂等且不重复拿表级锁 ─────────────────────────────────────────
-- 触发器已在 ⇒ 什么都不做（CREATE TRIGGER 需要 task_scope 的 SHARE ROW
-- EXCLUSIVE 锁，热表上每次启动都 DROP+CREATE 会阻塞并发写入；schema.sql 的
-- uq_task_scope_v2 一次性迁移注释记录过同类教训）。函数体走上面的
-- CREATE OR REPLACE，定义变更不需要重建触发器；若将来必须改触发器定义，
-- 换新触发器名并在这里补一条一次性 DROP。
DO $trg$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
         WHERE tgrelid = 'task_scope'::regclass
           AND tgname = 'trg_task_scope_version'
           AND NOT tgisinternal
    ) THEN
        EXECUTE 'CREATE TRIGGER trg_task_scope_version
                 AFTER INSERT OR UPDATE OR DELETE ON task_scope
                 FOR EACH ROW EXECUTE FUNCTION task_scope_version_bump()';
    END IF;
END
$trg$;

-- ── 历史回填 ──────────────────────────────────────────────────────────────
-- 规则（幂等，重复执行不递增）：
--   * 已有 task_scope 行的任务 → version = 1（基线：该任务的范围非空，历史上
--     至少发生过一次范围变更；不回填行数，行数与本版本语义无关）；
--   * 没有 task_scope 行的任务 → **不建行**，读取侧 ScopeVersionOf 返回 0
--     （该任务的范围自迁移以来从未变更过）。
-- 回填只写本表：不写 task_scope、不写 tasks、不触发范围重分类、不改变任何
-- 既有行为；本表没有 task_scope 上的触发器，故回填不会自我递增。
INSERT INTO task_scope_version(task_id, version, updated_at)
SELECT t.id, 1, now()
  FROM tasks t
 WHERE EXISTS (SELECT 1 FROM task_scope ts WHERE ts.task_id = t.id)
ON CONFLICT (task_id) DO NOTHING;

-- ── 运维：备份 / 校验 / 回滚 ─────────────────────────────────────────────
-- 备份（迁移前，只读导出；DSN 用占位符，勿写进提交信息或日志）：
--   pg_dump -t task_scope_version -t task_scope "$DSN" > task_scope_version.bak.sql
--
-- 校验（迁移后）：
--   -- 触发器在位
--   SELECT tgname FROM pg_trigger WHERE tgrelid='task_scope'::regclass AND NOT tgisinternal;
--   -- 有范围行的任务都有版本行且 >= 1（期望 0）
--   SELECT count(*) FROM (SELECT DISTINCT task_id FROM task_scope) s
--    LEFT JOIN task_scope_version v ON v.task_id = s.task_id
--    WHERE v.task_id IS NULL OR v.version < 1;
--   -- 单调性由应用侧断言钉住，见 db/task_scope_version_test.go
--
-- 回滚（撤销本卡全部效果，不动 task_scope 任何一行）：
--   DROP TRIGGER IF EXISTS trg_task_scope_version ON task_scope;
--   DROP FUNCTION IF EXISTS task_scope_version_bump();
--   DROP TABLE IF EXISTS task_scope_version;
--   （删表后 db.ScopeVersionOf 会因表缺失报错 ⇒ 审批侧按 fail-closed 拒绝，
--     不会静默放行；回滚前应先让读取方下线。）
--
-- 孤儿行清理（删任务后的残留版本行，可选、幂等）：
--   DELETE FROM task_scope_version v
--    WHERE NOT EXISTS (SELECT 1 FROM tasks t WHERE t.id = v.task_id);
