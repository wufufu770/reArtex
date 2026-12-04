-- E-07（0.15.177）：对抗性自检台账。自检结果与 oracle 运行分开存——变体是
-- 「同一探针、不同条件」的复验，不是新的验证会话；升 confirmed 前的最后一道
-- 机械门，任一变体失败 finding 不升级、失败变体留此供人工裁决。
CREATE TABLE IF NOT EXISTS finding_adversarial_checks (
    id          BIGSERIAL PRIMARY KEY,
    finding_id  BIGINT NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
    variant     TEXT NOT NULL CHECK (variant IN ('identity','param_order','client')),
    passed      BOOLEAN NOT NULL,
    detail      TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_adv_finding ON finding_adversarial_checks (finding_id, created_at DESC);
