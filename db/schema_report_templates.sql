-- 报告模板（0.15.182 F-07）—— 与 db/schema.sql 并行应用的幂等 DDL。
--
-- 模板是 Markdown，含 {{变量}} 占位（{{title}} {{goal}} {{generated_at}}
-- {{task_status}} {{severity_counts}} {{findings}} {{findings_count}}
-- {{diffs_count}} {{gaps_count}}）；report_gen 指定 template_id 时按模板渲染
-- 正文，渲染失败回退默认确定性拼装并记错误——不出半份报告。
CREATE TABLE IF NOT EXISTS report_templates (
	id          BIGSERIAL PRIMARY KEY,
	name        TEXT NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	body        TEXT NOT NULL, -- Markdown 模板，含 {{变量}} 占位
	created_by  TEXT NOT NULL DEFAULT 'operator',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (name)
);

-- RC-2：命名模板的出具方元数据（可空；非空时覆盖单例出具方设置）。
-- 可空列保证旧模板 body 渲染不回归——旧行未填元数据时全部回退 report_settings 单例。
ALTER TABLE report_templates ADD COLUMN IF NOT EXISTS company_name    TEXT;
ALTER TABLE report_templates ADD COLUMN IF NOT EXISTS company_name_en TEXT;
ALTER TABLE report_templates ADD COLUMN IF NOT EXISTS logo_path       TEXT;
ALTER TABLE report_templates ADD COLUMN IF NOT EXISTS personnel_json  TEXT;
ALTER TABLE report_templates ADD COLUMN IF NOT EXISTS cvss_version    TEXT;
ALTER TABLE report_templates ADD COLUMN IF NOT EXISTS locale          TEXT;
