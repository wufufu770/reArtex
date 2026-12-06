-- K-09（0.15.235）六角色模型分配：role_models 一表。
-- role 是六值枚举（常量，不许自由文本——校验在 db 写入口闸门，CHECK 只做兜底）。
-- profile_name 引用 llm_profiles.name（显式绑定的唯一真相源；解析层按名字找
-- profile id 再走 providerForProfile 既有构建源）。
CREATE TABLE IF NOT EXISTS role_models (
    role TEXT PRIMARY KEY CHECK (role IN ('main','gate','review','supervise','command','monitor')),
    vendor TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
    profile_name TEXT NOT NULL, updated_by TEXT NOT NULL DEFAULT '', updated_at TIMESTAMPTZ NOT NULL DEFAULT now());
