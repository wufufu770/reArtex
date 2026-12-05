-- I-03（0.15.213）skills/kb 实战打法库 —— 记账与草稿审批的存储层。
--
-- kb_ledger：打法（=strategies 行）命中/未命中的确定性记账明细，一行一次事实。
--   记账不经过模型判断（卡面）：hit 由「发现落库按引用」写，miss 由「意图终结
--   未兑现」写。UNIQUE(strategy_id, intent_id, outcome) 是幂等护栏：F2 finalize
--   并发写回放弃 + 租约回收重跑（running→open→再认领）会让同一意图结算两次，
--   同键冲突直接丢弃，账面不重复计数。
-- kb_drafts：新打法一律走草稿人工审批，不存在免审批直插（卡面第 5 点）；
--   状态机 draft -> approved | rejected（单向，approved 后不再改）。

CREATE TABLE IF NOT EXISTS kb_ledger (
    id          BIGSERIAL PRIMARY KEY,
    strategy_id BIGINT NOT NULL REFERENCES strategies(id) ON DELETE CASCADE,
    task_id     BIGINT NOT NULL,
    intent_id   BIGINT NOT NULL,
    outcome     TEXT   NOT NULL CHECK (outcome IN ('hit','miss')),
    finding_id  BIGINT NOT NULL DEFAULT 0,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_kb_ledger_strategy ON kb_ledger(strategy_id, created_at DESC);
-- 幂等去重：同一策略的同一意图同一结果只记一行（结算重跑不重复计数）。
CREATE UNIQUE INDEX IF NOT EXISTS uq_kb_ledger_entry ON kb_ledger(strategy_id, intent_id, outcome);

CREATE TABLE IF NOT EXISTS kb_drafts (
    id          BIGSERIAL PRIMARY KEY,
    kind        TEXT NOT NULL DEFAULT 'strategy' CHECK (kind IN ('strategy','variant')),
    payload     JSONB NOT NULL DEFAULT '{}', -- {category, template(>=20字), source, applies_to}
    state       TEXT NOT NULL DEFAULT 'draft' CHECK (state IN ('draft','approved','rejected')),
    reviewed_by TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    reviewed_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_kb_drafts_state ON kb_drafts(state, created_at DESC);
