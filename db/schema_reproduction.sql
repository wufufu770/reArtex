-- REPRO-SCHEMA-1：结构化复现配方单一真值源。
-- agent 在 report_finding 就地写入，只读详情/报告导出消费；不参与任何门控判定。
-- 列级上限由 db/finding_reproduction.go 的 ValidateReproduction 确定性约束。

ALTER TABLE findings ADD COLUMN IF NOT EXISTS reproduction JSONB;
