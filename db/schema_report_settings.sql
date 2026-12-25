-- RC-2 出具方设置（单例）+ RC-3 报告产物落盘元数据 —— 与 db/schema.sql 并行应用的幂等 DDL。
--
-- 出具方设置是全局单例：CHECK (id=1) 强制只有一行，company_name / company_name_en
-- / logo_path / personnel_json / cvss_version 均由报告中心设置卡维护；命名模板的
-- 对应元数据可覆盖单例（优先级：模板 > 单例设置）。
--
-- RC-3：reports 表幂等补格式/语言/产物路径/大小/SHA-256 列，旧行默认 md/zh-CN/
-- 空产物路径——旧 .md 下载逐字节不变，新产物按记录格式返回正确 MIME。
-- 本文件由 db/db.go 的 EnsureReportSettingsSchema 在启动期应用（幂等）。

CREATE TABLE IF NOT EXISTS report_settings (
    id              INTEGER PRIMARY KEY CHECK (id = 1),
    company_name    TEXT NOT NULL DEFAULT '',
    company_name_en TEXT NOT NULL DEFAULT '',
    logo_path       TEXT NOT NULL DEFAULT '',
    personnel_json  TEXT NOT NULL DEFAULT '[]',
    cvss_version    TEXT NOT NULL DEFAULT '3.1',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO report_settings (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

ALTER TABLE reports ADD COLUMN IF NOT EXISTS format           TEXT NOT NULL DEFAULT 'md';
ALTER TABLE reports ADD COLUMN IF NOT EXISTS locale           TEXT NOT NULL DEFAULT 'zh-CN';
ALTER TABLE reports ADD COLUMN IF NOT EXISTS artifact_path    TEXT NOT NULL DEFAULT '';
ALTER TABLE reports ADD COLUMN IF NOT EXISTS artifact_size    BIGINT NOT NULL DEFAULT 0;
ALTER TABLE reports ADD COLUMN IF NOT EXISTS artifact_sha256  TEXT NOT NULL DEFAULT '';
