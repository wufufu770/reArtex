-- RSI 合并登记表（D-15-W1，0.15.164）——EVO 提案→门禁→人工合并→回滚的唯一台账。
--
-- 纪律：
--   - 触发器只写 status='proposed' 提案行（绝不自动改文件，卡面安全要求）；
--     提案是否成立由人工 + D-15-W2 门禁决定，本表只是台账不是授权。
--   - evo_id UNIQUE：EVO-YYYYMMDD-NNN 溯源号与 commit message 中的 [EVO-…]
--     引用一一对应（rsi_guard --require-evo-id 的校验面）。
--   - gate_summary 存 D-15-W2 四条件门控报告（JSONB，逐条件证据可回放）。
--   - 状态机 proposed → merged → rolled_back 单向推进（CAS），无删除路径
--     （审计台账语义；回滚原因必留痕）。

CREATE TABLE IF NOT EXISTS rsi_merges (
    id              BIGSERIAL PRIMARY KEY,
    evo_id          TEXT NOT NULL UNIQUE,
    sha             TEXT NOT NULL DEFAULT '',      -- 合并 commit sha（merged 后回填）
    gate_summary    JSONB NOT NULL DEFAULT '{}',   -- 门控逐条件证据（W2 报告）
    status          TEXT NOT NULL DEFAULT 'proposed'
        CHECK (status IN ('proposed','merged','rolled_back')),
    merged_by       TEXT NOT NULL DEFAULT '',
    proposed_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    merged_at       TIMESTAMPTZ,
    rollback_reason TEXT NOT NULL DEFAULT '');

-- 全局至多一条 open 提案（提案是合并队列入口不是告警管道；一次一个待决，
-- 防失败量持续超标时的提案洪水；同一失败簇的重复触发被它天然幂等挡下）。
CREATE UNIQUE INDEX IF NOT EXISTS uq_rsi_single_open_proposed
    ON rsi_merges (status) WHERE status = 'proposed';
