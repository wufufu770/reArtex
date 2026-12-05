-- K-02（0.15.228）资产测绘扩展：外部测绘源凭据层（FOFA/360 Quake/奇安信 Hunter/Tavily）。
-- 凭据只存密文（encryptSecret，AAD 绑 "recon:"+源名）；明文只在内存里出现，
-- 不落库、不记日志、API 回显一律掩码。未验证且未启用的源不产生 agent 工具。
CREATE TABLE IF NOT EXISTS recon_sources (
    id BIGSERIAL PRIMARY KEY, name TEXT NOT NULL UNIQUE,
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    credential_cipher TEXT NOT NULL DEFAULT '',
    verified_at TIMESTAMPTZ, verify_error TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now());
