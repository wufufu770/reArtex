-- CARD-08：补齐 task_scope_version 对 task_relations / 来源任务软删的覆盖。
-- 背景：ScopeDigestForTask 的输入包含 directTaskContextCTE（tasks + task_relations
-- + 来源任务 deleted_at IS NULL）。既有 trg_task_scope_version 只覆盖 task_scope
-- 行变更；若只按 ScopeVersionOf 缓存 scopeDigest，继承/软删变更会产生陈旧 digest
-- 并污染 SoD 规整缓存键（范围绕过风险）。本文件只增发版本、不改任何业务表。
-- 复用 db/schema_task_scope_version.sql 的 task_scope_version 表与原子 bump 口径，
-- 按 task_id 升序加锁，避免跨任务反向加锁死锁。

CREATE OR REPLACE FUNCTION task_scope_version_bump_relation() RETURNS trigger
LANGUAGE plpgsql AS $fn$
DECLARE
    ids BIGINT[] := ARRAY[]::BIGINT[];
    id  BIGINT;
BEGIN
    IF TG_OP <> 'INSERT' THEN
        ids := array_append(ids, OLD.task_id);
        ids := array_append(ids, OLD.source_task_id);
    END IF;
    IF TG_OP <> 'DELETE' THEN
        ids := array_append(ids, NEW.task_id);
        ids := array_append(ids, NEW.source_task_id);
    END IF;
    FOR id IN SELECT DISTINCT u FROM unnest(ids) AS u ORDER BY 1 LOOP
        IF id IS NOT NULL THEN
            INSERT INTO task_scope_version(task_id, version, updated_at)
            VALUES (id, 1, now())
            ON CONFLICT (task_id) DO UPDATE
                SET version = task_scope_version.version + 1,
                    updated_at = now();
        END IF;
    END LOOP;
    RETURN NULL;
END;
$fn$;

DO $trg$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
         WHERE tgrelid = 'task_relations'::regclass
           AND tgname = 'trg_scope_version_relations'
           AND NOT tgisinternal
    ) THEN
        EXECUTE 'CREATE TRIGGER trg_scope_version_relations
                 AFTER INSERT OR UPDATE OR DELETE ON task_relations
                 FOR EACH ROW EXECUTE FUNCTION task_scope_version_bump_relation()';
    END IF;
END
$trg$;

-- 任务自身软删/恢复会让它从自己的 context_tasks 消失/回来；来源任务软删/恢复
-- 则会改变依赖它的所有目标任务的 context_tasks 存活集合。两者都改变
-- ScopeDigestForTask 的输入，故统一 incorporate 自身 id + 目标任务 id，去重后
-- 按 task_id 升序原子加锁（fail-closed：宁可多失效一次，不漏一次范围变化）。
-- 归档恢复流程照常兼容：该函数只写 task_scope_version，不碰 tasks / task_scope；
-- 硬删 tasks 不触发 AFTER UPDATE，因此也不会引发外键回写失败。
CREATE OR REPLACE FUNCTION task_scope_version_bump_source_deleted() RETURNS trigger
LANGUAGE plpgsql AS $fn$
DECLARE
    tid BIGINT;
BEGIN
    IF OLD.deleted_at IS NOT DISTINCT FROM NEW.deleted_at THEN
        RETURN NULL;
    END IF;
    FOR tid IN
        SELECT DISTINCT u FROM unnest(
            ARRAY[NEW.id] ||
            ARRAY(SELECT task_id FROM task_relations WHERE source_task_id = NEW.id)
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
    RETURN NULL;
END;
$fn$;

DO $trg$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
         WHERE tgrelid = 'tasks'::regclass
           AND tgname = 'trg_scope_version_tasks_deleted'
           AND NOT tgisinternal
    ) THEN
        EXECUTE 'CREATE TRIGGER trg_scope_version_tasks_deleted
                 AFTER UPDATE OF deleted_at ON tasks
                 FOR EACH ROW EXECUTE FUNCTION task_scope_version_bump_source_deleted()';
    END IF;
END
$trg$;
