-- I-06（0.15.216）Veto 确定性评估器 —— veto_runs 台账（卡面骨架 DDL，逐字对齐）。
-- 每次经 server/veto_client.go 的 Veto 评估（compare / pass_k）落一行：结论、
-- 各 evaluator 明细（JSONB）、全量重算是否执行且通过。fail-closed 语义由调用方
-- 保证（不可用/超时/不可解析 ⇒ passed=false 照常落行 + 审计），表本身只如实记账。

CREATE TABLE IF NOT EXISTS veto_runs (
    id BIGSERIAL PRIMARY KEY,
    suite_id TEXT NOT NULL,
    task_ids BIGINT[] NOT NULL DEFAULT '{}',
    passed BOOLEAN NOT NULL,
    evaluators JSONB NOT NULL DEFAULT '{}',
    recomputed BOOLEAN NOT NULL DEFAULT false,
    recompute_verified BOOLEAN NOT NULL DEFAULT false,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_veto_runs_suite ON veto_runs(suite_id, created_at DESC);
