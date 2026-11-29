-- 异常登记表（D-12-W1，0.15.150）——Exception Center 的数据载体。
--
-- 纪律：
--   - 【五类之外不立案】：kind CHECK 是数据库兜底，访问层 Raise 白名单是第一道
--     且返回显式错误（第六类拒绝立案、不静默——卡面安全要求）；「值得打扰人的
--     事」才进这张表，五类语义见 db/exceptions.go 常量注释。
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
    kind        TEXT        NOT NULL CHECK (kind IN ('env_failure','evidence_conflict','budget_exhausted','goal_changed','cannot_judge_safely')),
    status      TEXT        NOT NULL DEFAULT 'open' CHECK (status IN ('pending_review','open','resolved','dismissed')),
    payload     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    raised_by   TEXT        NOT NULL,
    resolution  TEXT        NOT NULL DEFAULT '',
    resolved_by TEXT        NOT NULL DEFAULT '',
    resolved_at TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now());

CREATE INDEX IF NOT EXISTS idx_exceptions_task_status ON exceptions (task_id, status);
