-- E-05（0.15.175）：finding 自动验证队列。
--
-- 过门 finding 自动进队，由独立验证方（E-02 oracle + retester 会话，二者都不是
-- 提出者）验证；队列自带租约/退避/死信，D-06 事件驱动落地前用带租约的轮询。
--
-- 形态修正（留档，卡面 UNIQUE(finding_id,status) vs 本仓）：全列唯一会阻塞「同一
-- finding 的再次验证」——历史 done 行会撞 UNIQUE，重新入队被静默吞掉。改用部分
-- 唯一索引只锁「在途」状态：同一 finding 同时最多一条 queued/leased（重复入队
-- no-op），done/dead/failed 行保留台账史。retest_id 是卡面骨架没有的增列：执行器
-- spawn retester 会话后记下句柄，租约续期间轮询会话结论（会话是异步的，队列行
-- 停在 leased 等它），崩溃重租后靠它重新挂上会话。
CREATE TABLE IF NOT EXISTS finding_validation_queue (
    id           BIGSERIAL PRIMARY KEY,
    finding_id   BIGINT NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
    status       TEXT NOT NULL DEFAULT 'queued'
                 CHECK (status IN ('queued','leased','done','failed','dead')),
    priority     INT NOT NULL DEFAULT 0, -- critical/high 优先；同优先级 created_at 先进先出
    attempts     INT NOT NULL DEFAULT 0, -- 取租约时 +1（含崩溃重试——无进展的重试也计费）
    max_attempts INT NOT NULL DEFAULT 3,
    lease_owner  TEXT NOT NULL DEFAULT '',
    lease_until  TIMESTAMPTZ,
    last_error   TEXT NOT NULL DEFAULT '',
    reason_code  TEXT NOT NULL DEFAULT '', -- 失败/跳过分类码（机器可读，0.18.84）
    next_run_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    retest_id    BIGINT NOT NULL DEFAULT 0, -- spawn 的 retester 会话句柄（0=尚未/无需）
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_valq_active
    ON finding_validation_queue (finding_id) WHERE status IN ('queued','leased');
CREATE INDEX IF NOT EXISTS idx_valq_due ON finding_validation_queue (status, next_run_at);

-- 0.18.84：存量库补 reason_code 列（CREATE TABLE IF NOT EXISTS 不会给已有表加列）。
ALTER TABLE finding_validation_queue ADD COLUMN IF NOT EXISTS reason_code TEXT NOT NULL DEFAULT '';
