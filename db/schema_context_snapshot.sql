-- 上下文快照（H-12，0.15.209；骨架字段原样）。
CREATE TABLE IF NOT EXISTS context_snapshots (
    id             BIGSERIAL PRIMARY KEY,
    session_id     TEXT NOT NULL,              -- legacy 会话 id（conversations.id）
    name           TEXT NOT NULL,
    kind           TEXT NOT NULL CHECK (kind IN ('manual','auto','pre_compact','pre_promote')),
    messages       JSONB NOT NULL,             -- 全量消息历史（敏感段已在调用侧脱敏）
    unlocked_tools TEXT[] NOT NULL DEFAULT '{}', -- 已解锁的 deferred 工具名（UnlockSet）
    usage_tokens   BIGINT NOT NULL DEFAULT 0,  -- 快照时的用量水位（transcript Usage 聚合）
    created_by     TEXT NOT NULL,              -- 'human' | 'agent' | 'system'
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_context_snapshots_session ON context_snapshots(session_id, created_at DESC);

-- Checkpoint 死信（CKPT-1）：毒丸快照出队时的取证留档。
-- 刻意不建外键：父行（会话/任务）往往已被删除，证据必须比父行活得久；
-- 也不进任务归档（它只是排障证据，不是会话状态）。
CREATE TABLE IF NOT EXISTS checkpoint_dead_letters (
    id              BIGSERIAL PRIMARY KEY,
    session_key     TEXT NOT NULL,
    conversation_id BIGINT,
    task_id         BIGINT,
    exploration_id  BIGINT,
    intent_id       BIGINT,
    run_id          BIGINT NOT NULL,
    version         BIGINT NOT NULL,
    payload         BYTEA NOT NULL,
    cause           TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(session_key, run_id, version)
);
CREATE INDEX IF NOT EXISTS idx_checkpoint_dead_letters_created ON checkpoint_dead_letters(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_checkpoint_dead_letters_task ON checkpoint_dead_letters(task_id) WHERE task_id IS NOT NULL;
