-- J-05（0.15.223）任务进度与结果总结存储。
--
-- 一行一任务：headline（一句话摘要）、result（结构化确定性数字 JSONB）、
-- llm_rejected（LLM 文案被数字校验拒绝→模板兜底）、edited_by（人工编辑标记）。
-- 人工编辑保护在数据库层兜底：自动重算的 upsert 带 WHERE edited_by=''——
-- 人工编辑过的行自动路径永不覆盖（不靠调用方自觉）。
CREATE TABLE IF NOT EXISTS task_summaries (
    task_id      BIGINT PRIMARY KEY,
    headline     TEXT NOT NULL DEFAULT '',
    result       JSONB NOT NULL DEFAULT '{}'::jsonb,
    llm_rejected BOOLEAN NOT NULL DEFAULT FALSE,
    edited_by    TEXT NOT NULL DEFAULT ''
);
