-- 删除审批回放凭证（AUTO-56 / 0.18.25）。
--
-- 为什么单独成文件：db/schema.sql 是保留文件（go:embed 基线），存量表的演进一律走
-- 独立幂等 DDL 文件 + Ensure*Schema + db.Open 启动接线 + markRuntimeSchemasReady
-- 的既定管线（见 db/db.go 迁移块、db/role.go、db/schema_ready_test.go）。
--
-- ── 这张表是什么 ─────────────────────────────────────────────────────────
-- 台账 delete_approvals.action_payload 存的是**脱敏后**的 payload（db 层按
-- secretKeyMarkers 键名递归脱敏，原值不落库），宿主回放执行器（AUTO-49）无法据此
-- 重放那一次工具调用。本表以**短期密文**保存**原始入参**，供回放执行器取用：
--   * 密文 = AES-256-GCM，base64(nonce‖ct‖tag)，由 db/crypto.go 的包内私有
--     encryptSecret 产出（Tier-0，只调用不修改）⇒ 读写代码必须留在 db 包内；
--   * AAD 绑定本行标识（"delete-approval-credential:" + approval_id）⇒ 有库写
--     权限者把 A 行密文挪到 B 行也解不开；
--   * TTL：expires_at **不晚于**审批单的 expires_at（写入时取审批的 expires_at，
--     读取时用库内 now() 判定），过期凭证不可读；
--   * 销毁：审批进入 consumed / denied / expired 三种终态时，与状态翻面**同一条
--     语句**（CTE）把 ciphertext 置 NULL 并记 destroyed_at —— 密文不可恢复、不留
--     明文；行保留以便审计；重复销毁幂等（destroyed_at IS NULL 前置条件）。
--
-- ── 为什么不落明文 ───────────────────────────────────────────────────────
-- 原始入参可能含密钥/口令。拿到库口令的人本来就能读明文列，故走应用层加密：没有
-- 主密钥（config.MasterKey，ARTEX_MASTER_KEY_FILE）就解不开。主密钥不可用时
-- **不降级为明文**：建单照常创建但不写凭证行，回放侧读不到凭证即 fail-closed。
--
-- ── 为什么带外键（与 AUTO-45 的取舍相反）────────────────────────────────
-- 本表是**审批的子表**，不是 tasks 的子表：凭证与审批一一对应，审批行被删（任务
-- 级联删除、测试清理）时凭证必须一起消失，否则会留下解不开也用不上的孤儿密文。
-- task_scope_version 刻意不加外键是因为级联删除会与它的触发器回写打架，本表没有
-- 任何触发器，不存在该冲突。
--
-- ── 权限 ─────────────────────────────────────────────────────────────────
-- 受限运行角色靠 db/role_grants.sql 的 GRANT ... ON ALL TABLES IN SCHEMA public
-- + ALTER DEFAULT PRIVILEGES（db.Open 每次启动在 Ensure*Schema 之后重授一次），
-- 新表自动进授权范围；本表不建 SECURITY DEFINER 对象、不建触发器。

CREATE TABLE IF NOT EXISTS delete_approval_credentials (
    approval_id    UUID PRIMARY KEY REFERENCES delete_approvals(id) ON DELETE CASCADE,
    -- 密文（base64(nonce‖ct‖tag)）；销毁后为 NULL。**任何情况下都不存明文。**
    ciphertext     TEXT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- 凭证 TTL：写入时取审批单的 expires_at（不晚于审批）。
    expires_at     TIMESTAMPTZ NOT NULL,
    destroyed_at   TIMESTAMPTZ,
    -- 销毁原因（封闭枚举：consumed / denied / expired / manual），不含任何入参内容。
    destroy_reason TEXT NOT NULL DEFAULT '',
    -- 「活着且有密文」与「已销毁且无密文」二选一：销毁后密文必须不可恢复。
    CONSTRAINT chk_delete_approval_credentials_lifecycle CHECK (
        (destroyed_at IS NULL AND ciphertext IS NOT NULL AND ciphertext <> '')
        OR (destroyed_at IS NOT NULL AND ciphertext IS NULL)
    )
);

-- 存活凭证的到期扫描/清理用（销毁后的行不占索引）。
CREATE INDEX IF NOT EXISTS idx_delete_approval_credentials_alive
    ON delete_approval_credentials (expires_at)
    WHERE destroyed_at IS NULL;

-- ── 运维：备份 / 校验 / 回滚 ─────────────────────────────────────────────
-- 备份（迁移前，只读导出；DSN 用占位符，勿写进提交信息或日志）：
--   pg_dump -t delete_approval_credentials "$DSN" > delete_approval_credentials.bak.sql
--   ⚠️ 备份文件里是**密文**，仍然按敏感件保管（配合主密钥即可还原原始入参）。
--
-- 校验（迁移后）：
--   -- 表在位且外键指向 delete_approvals
--   SELECT to_regclass('public.delete_approval_credentials');
--   SELECT conname, confrelid::regclass FROM pg_constraint
--    WHERE conrelid = 'delete_approval_credentials'::regclass;
--   -- 生命周期约束没被绕过（期望 0）：活着却没有密文 / 销毁了却还留着密文
--   SELECT count(*) FROM delete_approval_credentials
--    WHERE (destroyed_at IS NULL AND (ciphertext IS NULL OR ciphertext = ''))
--       OR (destroyed_at IS NOT NULL AND ciphertext IS NOT NULL);
--   -- 凭证不比审批活得久（期望 0）
--   SELECT count(*) FROM delete_approval_credentials c
--    JOIN delete_approvals a ON a.id = c.approval_id
--    WHERE c.expires_at > a.expires_at;
--
-- 回滚（撤销本卡全部效果，不动 delete_approvals 任何一行）：
--   DROP TABLE IF EXISTS delete_approval_credentials;
--   （删表后 db.DeleteApprovalReplayCredential 会因表缺失报错 ⇒ 回放侧按
--     fail-closed 拒绝，不会静默放行；回滚前应先让回放执行器下线。）
