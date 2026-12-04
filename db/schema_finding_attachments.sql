-- finding 附件（0.15.184 F-09）—— 与 db/schema.sql 并行应用的幂等 DDL。
--
-- 附件字节按 finding_id 分目录落盘（attachment.Store），行内只记元数据与转换
-- 状态。同 finding 内文件名唯一（重传同名 = 显式拒绝，要先删旧再传新——不
-- 静默覆盖证据）。converted/convert_error 是转换流水线的状态口：失败不删附
-- 件、错误可见（fail-visible）；附件删除时 render_images 的页图不级联删
-- （证据链不断，孤儿图归 renderstore GC 对账）。
CREATE TABLE IF NOT EXISTS finding_attachments (
	id            BIGSERIAL PRIMARY KEY,
	task_id       BIGINT REFERENCES tasks(id) ON DELETE SET NULL,
	finding_id    BIGINT NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
	name          TEXT NOT NULL,
	sha256        TEXT NOT NULL,
	size          BIGINT NOT NULL DEFAULT 0,
	kind          TEXT NOT NULL CHECK (kind IN ('image','word','excel','ppt','pdf')),
	converted     BOOLEAN NOT NULL DEFAULT false,
	convert_error TEXT NOT NULL DEFAULT '',
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (finding_id, name)
);
CREATE INDEX IF NOT EXISTS idx_finding_attachments ON finding_attachments (finding_id, created_at DESC);
