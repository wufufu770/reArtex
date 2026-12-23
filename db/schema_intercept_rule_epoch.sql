-- INTERCEPT-EPOCH-1：拦截规则版本 epoch。
--
-- 为什么需要：拦截规则与 intercept_enabled_tools 在进程内是懒加载缓存
-- （intercept.Interceptor.cached / enabledTools），Invalidate() 只在同进程的
-- 写路径调用。外部直接改库（另一个进程、psql、API 读库与运行期分叉）时缓存
-- 没有 TTL，运行期会一直用旧值。本表把「规则面发生过变更」变成一个可轮询的
-- 单调版本号：拦截器每秒最多读一次，版本变化即失效缓存；60s ticker 仍是兜底。
--
-- 为什么不在 schema.sql 里改：schema.sql 是保留文件（go:embed 基线），存量
-- 演进一律走独立幂等 DDL + Ensure*Schema + 启动接线 + markRuntimeSchemasReady
-- 的既定管线（见 db/db.go 迁移块、db/role.go、db/schema_ready_test.go）。
--
-- 递增来源（AFTER 行级触发器，本文件创建）：
--   * intercept_rules 的 INSERT / UPDATE / DELETE；
--   * settings 中只关心 intercept_enabled_tools 一个键的 INSERT / UPDATE /
--     DELETE（同值写也递增：值没变不代表语义没变，宁可多失效一次）。
-- 不处理 TRUNCATE：代码路径没有 TRUNCATE，60s ticker 兜底。
--
-- 单行表 + fillfactor=70：每次递增都是同一行的 HOT 更新，留出页内空间抑制膨胀。
CREATE TABLE IF NOT EXISTS intercept_rule_epoch (
    id         BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (id = TRUE),
    version    BIGINT NOT NULL DEFAULT 0 CHECK (version >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
) WITH (fillfactor = 70);

INSERT INTO intercept_rule_epoch(id, version) VALUES (TRUE, 0)
ON CONFLICT (id) DO NOTHING;

-- ── 触发器函数：一次相关行变更 = 版本 +1 ──────────────────────────────────
-- 安全性：SECURITY INVOKER（默认），依赖 db/role_grants.sql 的
-- GRANT ... ON ALL TABLES IN SCHEMA public + ALTER DEFAULT PRIVILEGES
-- （db.Open 每次启动在 Ensure*Schema 之后重授一次，新表自动进授权范围）。
-- 不做 SECURITY DEFINER：避免引入一个超级用户拥有的函数面。
--
-- 并发与原子性：单条 INSERT ... ON CONFLICT (id) DO UPDATE SET
-- version = e.version + 1 由 PostgreSQL 在行锁下原子完成，并发事务在同一行上
-- 串行化 ⇒ 版本严格单调、不丢增量。
CREATE OR REPLACE FUNCTION intercept_rule_epoch_bump() RETURNS trigger
LANGUAGE plpgsql AS $fn$
BEGIN
    -- settings 只关心 intercept_enabled_tools：其它键的写入不改变规则面。
    IF TG_TABLE_NAME = 'settings' THEN
        IF TG_OP = 'DELETE' THEN
            IF OLD.key <> 'intercept_enabled_tools' THEN
                RETURN NULL;
            END IF;
        ELSIF TG_OP = 'INSERT' THEN
            IF NEW.key <> 'intercept_enabled_tools' THEN
                RETURN NULL;
            END IF;
        ELSE -- UPDATE：键本身是主键，正常不改；两端任一命中都算规则面变更
            IF OLD.key <> 'intercept_enabled_tools'
               AND NEW.key <> 'intercept_enabled_tools' THEN
                RETURN NULL;
            END IF;
        END IF;
    END IF;
    INSERT INTO intercept_rule_epoch AS e(id, version, updated_at)
    VALUES (TRUE, 1, now())
    ON CONFLICT (id) DO UPDATE
        SET version = e.version + 1,
            updated_at = now();
    RETURN NULL; -- AFTER 行级触发器：返回值被忽略
END;
$fn$;

-- ── 触发器：幂等且不重复拿表级锁 ──────────────────────────────────────────
-- 触发器已在 ⇒ 什么都不做（CREATE TRIGGER 需要表的 SHARE ROW EXCLUSIVE 锁，
-- 热表上每次启动都 DROP+CREATE 会阻塞并发写入；schema.sql 的 uq_task_scope_v2
-- 一次性迁移注释记录过同类教训）。函数体走 CREATE OR REPLACE，定义变更不需要
-- 重建触发器；若将来必须改触发器定义，换新触发器名并在这里补一次 DROP。
DO $trg$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
         WHERE tgrelid = 'intercept_rules'::regclass
           AND tgname = 'trg_intercept_rules_epoch'
           AND NOT tgisinternal
    ) THEN
        EXECUTE 'CREATE TRIGGER trg_intercept_rules_epoch
                 AFTER INSERT OR UPDATE OR DELETE ON intercept_rules
                 FOR EACH ROW EXECUTE FUNCTION intercept_rule_epoch_bump()';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_trigger
         WHERE tgrelid = 'settings'::regclass
           AND tgname = 'trg_settings_intercept_epoch'
           AND NOT tgisinternal
    ) THEN
        EXECUTE 'CREATE TRIGGER trg_settings_intercept_epoch
                 AFTER INSERT OR UPDATE OR DELETE ON settings
                 FOR EACH ROW EXECUTE FUNCTION intercept_rule_epoch_bump()';
    END IF;
END
$trg$;
