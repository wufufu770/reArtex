-- worker 能力注册表（D-04-W2，0.15.134）。
--
-- 纪律（与 schema_plan_dag.sql 同款）：
--   - db/schema.sql 是 RESERVED 不动；本文件幂等，启动期由
--     EnsureWorkerCapabilitiesSchema 应用；scripts/db-role-bootstrap.sh 按
--     db/schema_*.sql glob 幂等应用，无需另登记。
--   - 能力是 worker 的静态声明（宿主装配注入），不是模型可写面；本表只存
--     「哪个 worker 声明了什么能力」，权威语义见 db/worker_capabilities.go。
--
-- 键设计（卡面口径偏差，如实登记）：卡面写作 (worker_name, capability)，本表
-- 实作 PRIMARY KEY (task_id, worker_name, capability)。原因：worker 名在认领
-- 路径上按任务重编（engine.Run 每个任务都从 work#1 重新编号），且群组路径
-- 还在拿名字与分发者键 auto 比较——名字全局不可靠正是卡面停止条件点名的
-- 「群组重名」面。按任务作用域后 (task_id, worker_name) 复合键内名字唯一，
-- 退出清理只删本任务自己的行，不会误删并行任务的注册。这是让卡面停止条件
-- 不触发的作用域收紧，不是语义变更：匹配、防饿死、清理三个口径全部收在
-- 同一任务的行集合之内。

CREATE TABLE IF NOT EXISTS worker_capabilities (
    task_id       BIGINT      NOT NULL,
    worker_name   TEXT        NOT NULL,
    capability    TEXT        NOT NULL,
    registered_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (task_id, worker_name, capability)
);

-- 防饿死反查（claimNext：本任务是否还有任何注册 worker 具备某能力）按
-- (task_id, capability) 点查，走这里。
CREATE INDEX IF NOT EXISTS idx_worker_capabilities_task_cap
    ON worker_capabilities (task_id, capability);
