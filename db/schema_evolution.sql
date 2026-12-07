-- schema_evolution（卡 CRSI-05：4.2 推荐 PostgreSQL 表）。
--
-- SIM 主账本的关系表承载：evolution_runs（演化 run）/ evolution_problems
-- （根因条目）/ evolution_attempts（改进尝试）/ evolution_eval_trials（评测
-- 单元结果）/ evolution_lineage（制品世系）。卡面原话：「不要把完整 SIM 只
-- 塞在一列 JSONB；推荐关系表作为主记录，另提供规范 JSON 导出/导入用于版本
-- 迁移」（规范 JSON 导出/导入是 CRSI-06 的职责）。
--
-- 实装注意（卡面原文）：原任务表/探索图/发现表的 ID 类型存在 BIGINT 与 TEXT
-- 混用，以上 SIM 表尽量以自己的 BIGSERIAL 为主键，引用原任务对象时通过
-- evidence_refs JSONB 保存明确来源；正式外键要在核实 schema 后逐项添加，
-- 不能猜类型——本 DDL 只保留卡面给出的 runs/problems/attempts 内部外键，
-- 不向原业务表猜外键。
--
-- 幂等：全 IF NOT EXISTS，启动期应用（db/evolution.go go:embed）。

CREATE TABLE IF NOT EXISTS evolution_runs (
    id                  BIGSERIAL PRIMARY KEY,
    run_key             TEXT NOT NULL UNIQUE,
    parent_run_id       BIGINT REFERENCES evolution_runs(id),
    mode                TEXT NOT NULL CHECK (mode IN ('source','continual','model_transfer','task_transfer','recovery')),
    domain              TEXT NOT NULL,
    status              TEXT NOT NULL DEFAULT 'queued'
                        CHECK (status IN ('queued','running','selecting','canary','promoted','stopped','failed')),
    base_harness_sha    TEXT NOT NULL,
    incumbent_harness_sha TEXT NOT NULL,
    policy_model        TEXT NOT NULL,
    policy_model_version TEXT NOT NULL DEFAULT '',
    proposer_model      TEXT NOT NULL DEFAULT '',
    selector_model      TEXT NOT NULL DEFAULT '',
    task_distribution   JSONB NOT NULL DEFAULT '{}',
    contract_version    TEXT NOT NULL,
    suite_manifest      JSONB NOT NULL DEFAULT '{}',
    budget_manifest     JSONB NOT NULL DEFAULT '{}',
    started_at          TIMESTAMPTZ,
    finished_at         TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS evolution_problems (
    id                  BIGSERIAL PRIMARY KEY,
    problem_key         TEXT NOT NULL UNIQUE,
    title               TEXT NOT NULL,
    root_cause           TEXT NOT NULL,
    category            TEXT NOT NULL,
    component_tags      TEXT[] NOT NULL DEFAULT '{}',
    symptom_signature   JSONB NOT NULL DEFAULT '{}',
    evidence_refs       JSONB NOT NULL DEFAULT '[]',
    first_run_id        BIGINT REFERENCES evolution_runs(id),
    status              TEXT NOT NULL DEFAULT 'open'
                        CHECK (status IN ('open','understood','mitigated','recurring','retired')),
    aliases             TEXT[] NOT NULL DEFAULT '{}',
    related_problem_ids BIGINT[] NOT NULL DEFAULT '{}',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS evolution_attempts (
    id                  BIGSERIAL PRIMARY KEY,
    run_id              BIGINT NOT NULL REFERENCES evolution_runs(id),
    problem_id          BIGINT REFERENCES evolution_problems(id),
    round_no            INT NOT NULL,
    candidate_no        INT NOT NULL,
    base_sha            TEXT NOT NULL,
    candidate_sha       TEXT NOT NULL DEFAULT '',
    accepted            BOOLEAN NOT NULL DEFAULT false,
    status              TEXT NOT NULL DEFAULT 'proposed'
                        CHECK (status IN ('proposed','screened','evaluated','selected','rejected','deployed','rolled_back')),
    rationale           TEXT NOT NULL,
    changed_components  TEXT[] NOT NULL DEFAULT '{}',
    changed_files       JSONB NOT NULL DEFAULT '[]',
    predicted           JSONB NOT NULL DEFAULT '[]',
    fixed               JSONB NOT NULL DEFAULT '[]',
    missed              JSONB NOT NULL DEFAULT '[]',
    regressed           JSONB NOT NULL DEFAULT '[]',
    measured_metrics    JSONB NOT NULL DEFAULT '{}',
    selector_reason     TEXT NOT NULL DEFAULT '',
    deployed_artifact   TEXT NOT NULL DEFAULT '',
    rollback_reason     TEXT NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(run_id, round_no, candidate_no)
);

CREATE TABLE IF NOT EXISTS evolution_eval_trials (
    id                  BIGSERIAL PRIMARY KEY,
    run_id              BIGINT NOT NULL REFERENCES evolution_runs(id),
    attempt_id          BIGINT REFERENCES evolution_attempts(id),
    suite_id            TEXT NOT NULL,
    partition           TEXT NOT NULL CHECK (partition IN ('evolve','regression','holdout','canary','production_observation')),
    task_key            TEXT NOT NULL,
    task_class          TEXT NOT NULL DEFAULT '',
    policy_model        TEXT NOT NULL,
    harness_sha         TEXT NOT NULL,
    trial_no            INT NOT NULL DEFAULT 1,
    outcome             JSONB NOT NULL DEFAULT '{}',
    metric_vector       JSONB NOT NULL DEFAULT '{}',
    trace_ref           TEXT NOT NULL DEFAULT '',
    evaluator_version   TEXT NOT NULL,
    passed              BOOLEAN NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(run_id, suite_id, partition, task_key, policy_model, harness_sha, trial_no)
);

CREATE TABLE IF NOT EXISTS evolution_lineage (
    id                  BIGSERIAL PRIMARY KEY,
    parent_sha          TEXT NOT NULL,
    child_sha           TEXT NOT NULL,
    attempt_id          BIGINT REFERENCES evolution_attempts(id),
    relation            TEXT NOT NULL CHECK (relation IN ('candidate','promoted','superseded','rolled_back','transferred')),
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE(parent_sha, child_sha, relation)
);

CREATE INDEX IF NOT EXISTS idx_evolution_runs_status ON evolution_runs(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_evolution_problems_status ON evolution_problems(status, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_evolution_attempts_problem ON evolution_attempts(problem_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_evolution_trials_suite ON evolution_eval_trials(suite_id, partition, created_at DESC);
