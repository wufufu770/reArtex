-- L-01（0.15.239）审批三档口径：intercept_pending.decision_kind。
--
-- 档位（decision_kind）与细分来源（decision_source，schema.sql 持有）的关系：
--   human 人工审批 —— 审批卡上点允许/拒绝（ResolveIntercept 的人工分支）
--   auto  自动执行 —— 规则命中自动放行/拦截（含代码常量短路表）与审批超时策略
--   ai    模型裁决 —— 判官兜底裁决（decision_source 恒为 'model'）
-- 未知/未决策行留空串：pending 行还没有决策，不写档位；无法归属的历史行不猜。
--
-- 写路径三分流在 db 层（见 db/intercept_kind.go）：intercept/ 包在 Tier-0 锁内，
-- 调用方不改签名，由 ResolveIntercept / CreateDecidedIntercept 落库时写档。
--
-- 回填判别式的结构依据（不猜）：audit JSONB 的 decision_reason 键只由
-- ResolveIntercept 的 patch 写入（捕获时 auditFor 不写该键），因此
-- audit->>'decision_reason' 存在 ⇔ 该行走过 settle 点：
--   '人工允许执行' / '人工拒绝执行' → human（interceptor.Decide 的常量）
--   '工作已取消'                   → auto（任务终止的系统兜底拒绝）
--   status='timeout'               → auto（超时策略是配置驱动的自动动作）
-- 其余已决行按 decision_source 归并：model→ai；rule/shortcircuit→auto。
ALTER TABLE intercept_pending ADD COLUMN IF NOT EXISTS decision_kind TEXT NOT NULL DEFAULT '';
UPDATE intercept_pending SET decision_kind = CASE
 WHEN audit->>'decision_reason' IN ('人工允许执行', '人工拒绝执行') THEN 'human'
 WHEN status = 'timeout' THEN 'auto'
 WHEN audit->>'decision_reason' = '工作已取消' THEN 'auto'
 WHEN decision_source = 'model' THEN 'ai'
 WHEN decision_source IN ('rule', 'shortcircuit') THEN 'auto'
 ELSE '' END
WHERE decision_kind = '' AND status <> 'pending';
CREATE INDEX IF NOT EXISTS idx_intercept_pending_kind ON intercept_pending(decision_kind);
