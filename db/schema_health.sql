-- 健康探针结果表（D-09-W2，0.15.140）。
--
-- 纪律（与 schema_worker_knowledge.sql 同款）：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等，启动期由 EnsureHealthSchema
--     应用；scripts/db-role-bootstrap.sh 按 db/schema_*.sql glob 幂等应用。
--   - probe 为主键 = 每探针一行最新结果（UPSERT 覆盖，at 随写更新）——最近一条
--     查询接口（供 D-10 控制中心）就是全表读。
--   - 探针只记录不裁决：ok=false 是观测信号，不杀任务、不改路由、不改出网
--     策略（D-09 卡面安全要求）。

CREATE TABLE IF NOT EXISTS health_status (
    probe  TEXT PRIMARY KEY,
    ok     BOOLEAN     NOT NULL,
    detail TEXT        NOT NULL DEFAULT '',
    at     TIMESTAMPTZ NOT NULL DEFAULT now());
