-- 模型无关能力契约表（D 组 4A，0.18.258）。
--
-- 纪律：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等，scripts/db-role-bootstrap.sh
--     按 db/schema_*.sql glob 应用；运行期由 db/model_capabilities.go 的
--     EnsureModelCapabilities 幂等兜底（不修改 db/thinking_flag.go 的
--     llm_capability_flags CHECK——旧标志表与契约表并存，互不干扰）。
--   - capability / provenance 白名单以 db/model_capabilities.go 的源码常量为
--     唯一真相源，本表两处 CHECK 是其 SQL 镜像（单测对账，防漂移）。
--   - 证明式写入：provenance 只允许 probe_400 / probe_response——只能来自真实
--     400 参数拒绝或真实响应证据；禁止按模型名硬编码策略，禁止推测写入。
--   - 契约事实极性由 (capability, provenance) 共同确定，详见 db/model_capabilities.go：
--       reasoning_unsupported + probe_400      = 已证伪 reasoning 参数
--       <feature>            + probe_400       = 已证伪该特性
--       <feature>            + probe_response  = 已证实该特性
--   - 只读观测面：不参与 Tier-0 判定、不改变现有请求行为。

CREATE TABLE IF NOT EXISTS model_capabilities (
    profile       TEXT        NOT NULL DEFAULT '',
    endpoint      TEXT        NOT NULL DEFAULT '',
    model         TEXT        NOT NULL DEFAULT '',
    capability    TEXT        NOT NULL CHECK (capability IN (
        'reasoning_unsupported',
        'cache_control',
        'preserve_thinking',
        'structured_output',
        'parallel_tool_use'
    )),
    provenance    TEXT        NOT NULL CHECK (provenance IN ('probe_400', 'probe_response')),
    last_verified TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires       TIMESTAMPTZ,
    PRIMARY KEY (profile, endpoint, model, capability)
);

CREATE INDEX IF NOT EXISTS idx_model_capabilities_lookup
    ON model_capabilities (profile, endpoint, model);
CREATE INDEX IF NOT EXISTS idx_model_capabilities_capability
    ON model_capabilities (capability);
