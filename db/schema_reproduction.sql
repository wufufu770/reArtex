-- REPRO-SCHEMA-1：结构化复现配方单一真值源。
-- agent 在 report_finding 就地写入，只读详情/报告导出消费；不参与任何门控判定。
-- 列级上限由 db/finding_reproduction.go 的 ValidateReproduction 确定性约束。

ALTER TABLE findings ADD COLUMN IF NOT EXISTS reproduction JSONB;

-- REPRO-BIND-1 / TF-3：绑定与复现步骤的有序映射（1 基步骤号；0 = 存量兼容/未映射）。
-- 不参与任何门控/SoD/验证态裁决，仅作 UI 跳转与引用完整性校验。
ALTER TABLE finding_traffic_bindings ADD COLUMN IF NOT EXISTS step_index INT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_finding_traffic_step_index ON finding_traffic_bindings(finding_id, step_index, id);
