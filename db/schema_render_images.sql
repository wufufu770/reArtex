-- 渲染图索引（0.15.183 F-08 / F-09 复用）—— 与 db/schema.sql 并行应用的幂等 DDL。
--
-- 图片字节走 renderstore 内容寻址落盘（SHA-256 前缀目录），这张表只存索引与
-- 关联：kind='annotation' 是 F-08 的红框标注图（side+snapshot_id+summary 记录
-- 标注来源），kind='attachment_page' 是 F-09 的附件转换页。finding 删除连带
-- 清理（ON DELETE CASCADE）；字节文件由 GC 按 hash 对账，不在此处删。
CREATE TABLE IF NOT EXISTS render_images (
	id          BIGSERIAL PRIMARY KEY,
	finding_id  BIGINT NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
	kind        TEXT NOT NULL CHECK (kind IN ('annotation','attachment_page')),
	side        TEXT NOT NULL DEFAULT '',  -- annotation：request|response；附件页为空
	snapshot_id TEXT NOT NULL DEFAULT '',  -- annotation：来源流量快照（可追溯）
	summary     TEXT NOT NULL DEFAULT '',  -- 标注摘要（DOCX 图题用）
	hash        TEXT NOT NULL,             -- PNG 内容 SHA-256（renderstore 键）
	width       INTEGER NOT NULL,
	height      INTEGER NOT NULL,
	size        BIGINT NOT NULL,
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_render_images_finding ON render_images(finding_id, kind, id);
-- F-09（0.15.184）附件页归档：page 是源附件内的 1 基页码（标注图为 0），
-- source_name 是源附件文件名（attachment_page 按附件名回查页序）。
ALTER TABLE render_images ADD COLUMN IF NOT EXISTS page INTEGER NOT NULL DEFAULT 0;
ALTER TABLE render_images ADD COLUMN IF NOT EXISTS source_name TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_render_images_source ON render_images(finding_id, kind, source_name, page);
