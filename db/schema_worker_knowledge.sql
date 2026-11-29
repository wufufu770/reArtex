-- worker 结构化共享知识（D-04-W3，0.15.135）。
--
-- 纪律（与 schema_plan_dag.sql 同款）：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等，启动期由
--     EnsureWorkerKnowledgeSchema 应用；scripts/db-role-bootstrap.sh 按
--     db/schema_*.sql glob 幂等应用，无需另登记。
--   - 知识是 worker 结算时【确定性提取】的产物（模板化截取，不调 LLM、不读
--     聊天记录、不跨任务）；planner 每轮注入 Top-N 是提示辅助，不是事实依据
--     ——图上的 fact 才是权威。
--   - 与 agent/memory.go 正交（N-9 裁决）：memory 是规则索引（append-only
--     RuleRef，规则本体在 agent_prompts），本表是任务内工作知识，互不替代。
--
-- 生命周期：status 三态 candidate/active/retired 落表；晋升机制留空（卡面
-- 明示「不实现，只留列」）——当前全部行停留在 candidate，Top-N 读侧排除
-- retired（未来晋升/退役只改 status，不改读取口径）。

CREATE TABLE IF NOT EXISTS worker_knowledge (
    id               BIGSERIAL PRIMARY KEY,
    exploration_id   BIGINT      NOT NULL REFERENCES explorations(id) ON DELETE CASCADE,
    source_intent_id BIGINT      REFERENCES exploration_nodes(id) ON DELETE SET NULL,
    capability       TEXT        NOT NULL DEFAULT 'general',   -- 能力词（intent_kind 规范四词基座）
    condition        TEXT        NOT NULL DEFAULT '',          -- 适用条件（意图摘要/文本，截断）
    content          TEXT        NOT NULL DEFAULT '',          -- 结论内容（handoff 摘要，截断）
    confidence       REAL        NOT NULL DEFAULT 0.5,         -- 初值 0.5；晋升/退役机制未来调整
    status           TEXT        NOT NULL DEFAULT 'candidate'
        CHECK (status IN ('candidate','active','retired')),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now());

-- Top-N 注入的主读路径：同任务、confidence DESC。
CREATE INDEX IF NOT EXISTS idx_worker_knowledge_exp_conf
    ON worker_knowledge (exploration_id, confidence DESC);
