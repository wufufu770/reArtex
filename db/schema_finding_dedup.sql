-- E-04（0.15.174）：人工合并原语的台账列。
--
-- 0.15.35 的裁决是「自动标记，不自动合并」——root_cause_key 是合并提议，合并是
-- 人权。这三列给人权以落点：父 finding 的 affected_locations / merge_count 记账，
-- 子 finding 置 duplicate + parent_finding_id 指回父。仍无任何自动合并路径。
--
-- 卡面的 root_cause_key 全局唯一索引不建：唯一索引禁止同 key 多行共存，直接否定
-- 「标记待人工裁决」模型（同 key 行先共存，人工裁决后才折叠）。检索走 0.15.35
-- 已落的部分索引 idx_findings_root_cause。
ALTER TABLE findings ADD COLUMN IF NOT EXISTS parent_finding_id BIGINT REFERENCES findings(id) ON DELETE SET NULL;
ALTER TABLE findings ADD COLUMN IF NOT EXISTS affected_locations JSONB NOT NULL DEFAULT '[]';
ALTER TABLE findings ADD COLUMN IF NOT EXISTS merge_count INT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_findings_parent ON findings(parent_finding_id) WHERE parent_finding_id IS NOT NULL;
