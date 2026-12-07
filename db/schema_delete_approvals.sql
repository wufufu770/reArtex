-- 删除审批台账（任务包 reartex-agent-task-pack-v1 §7.5 / 卡 AUTO-25）。
-- db/schema.sql 由别的单元持有（RESERVED），本单元不改它；独立幂等 DDL 文件，
-- 启动期经 EnsureDeleteApprovalsSchema 应用——库里没表这件事要在启动期暴露，
-- 而不是等删除闸在运行期报「关系不存在」。
--
-- 状态流：pending → approved/denied/expired → consumed（一次性核销）。
-- 审批仅对这一条 action_digest 生效（一次一议），不形成永久 allowlist；
-- 不允许 * 、模糊匹配或模型挑选资源 ID 后静默批量删除。
--
-- 脱敏：action_payload 只保存执行所需的最小参数，写库前经 deterministic
-- 脱敏（db.delete_approvals.go redactSecrets 递归剔除 secret 形键值），
-- 剔除项原值不落库。

CREATE TABLE IF NOT EXISTS delete_approvals (
    id              UUID PRIMARY KEY,
    task_id         BIGINT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    session_id      TEXT NOT NULL DEFAULT '',
    tool_name       TEXT NOT NULL,
    target_refs     JSONB NOT NULL DEFAULT '[]'::jsonb,
    action_payload  JSONB NOT NULL,
    action_digest   TEXT NOT NULL,
    reason          TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending','approved','denied','expired','consumed')),
    requested_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at      TIMESTAMPTZ NOT NULL,
    approved_by     TEXT NOT NULL DEFAULT '',
    approved_at     TIMESTAMPTZ,
    consumed_at     TIMESTAMPTZ,
    result_summary  TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_delete_approvals_pending
    ON delete_approvals(status, expires_at)
    WHERE status = 'pending';
