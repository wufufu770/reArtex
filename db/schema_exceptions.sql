-- 异常登记表（D-12-W1，0.15.150）——Exception Center 的数据载体。
--
-- 纪律：
--   - 【白名单之外不立案】：kind CHECK 是数据库兜底，访问层 Raise 白名单是第一道
--     且返回显式错误（白名单外拒绝立案、不静默——卡面安全要求）；AUTO-30
--     （0.17.33）起六类：五类系统异常自动恢复 + delete_action 人工类
--     （处置在 delete_approvals 专账，本表只留记录——不混淆异常与审批）；
--     G3-a（0.18.59）起七类：新增 goal_unreachable 人工类（目标在当前条件下
--     不可达——任务只暂停等人工裁定，异常侧永不自动处置、不自动结算）。
--   - task_id 引用 explorations(id)（与 graph_snapshots 同款：任务=探索，
--     级联删除；开始前核对确认外键可用）。
--   - llm-proposal 立案初始 status=pending_review，不直接 open（防模型滥用通道
--     打扰人——复核后才置 open，复核接线在 D-01-W2）。
--   - status 四值：pending_review（待复核）/ open（待处置）/ resolved（已处置，
--     有处置动作）/ dismissed（已驳回，复核拒绝或误报关单——无处置动作）。
--   - resolution 三件套（resolution/resolved_by/resolved_at）随 Resolve 落全，
--     并同步落审计链一条（AppendAuditEvent，HMAC 链——处置可回放）。

CREATE TABLE IF NOT EXISTS exceptions (
    id          BIGSERIAL   PRIMARY KEY,
    task_id     BIGINT      NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    kind        TEXT        NOT NULL CHECK (kind IN ('env_failure','evidence_conflict','budget_exhausted','goal_changed','cannot_judge_safely','delete_action','goal_unreachable')),
    status      TEXT        NOT NULL DEFAULT 'open' CHECK (status IN ('pending_review','open','resolved','dismissed')),
    payload     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    raised_by   TEXT        NOT NULL,
    resolution  TEXT        NOT NULL DEFAULT '',
    resolved_by TEXT        NOT NULL DEFAULT '',
    resolved_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now());

CREATE INDEX IF NOT EXISTS idx_exceptions_task_status ON exceptions (task_id, status);

-- AUTO-30（0.17.33）：存量库的 kind CHECK 从五值拓宽到六值；G3-a（0.18.59）：
-- 再拓宽到七值（新增 goal_unreachable 人工类）。内联 CHECK 在
-- 建表时被 PG 自动命名为 exceptions_kind_check；先 DROP 再 ADD 幂等，C-01
-- 同款纪律——ADD COLUMN IF NOT EXISTS 不会重演约束，约束必须显式换面。
-- 只动约束不 UPDATE 任何既有行。
ALTER TABLE exceptions DROP CONSTRAINT IF EXISTS exceptions_kind_check;
ALTER TABLE exceptions
    ADD CONSTRAINT exceptions_kind_check
    CHECK (kind IN ('env_failure','evidence_conflict','budget_exhausted','goal_changed','cannot_judge_safely','delete_action','goal_unreachable'));
