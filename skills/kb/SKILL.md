# skills/kb — 实战打法库调用契约（I-03，0.15.213）

本目录**不存任何数据**。打法本体就是 `strategies` 表中 `state='active'` 且带打法
模板（`steps` JSONB）的行；本文件只写「打法怎么被自动用起来」的调用契约。

## 注入（自动，进程内，不走 HTTP）

- worker 领到意图前，规划者每轮态势自动获得【历史打法】块：按任务资产签名
  `db.SearchActiveStrategies` 取 Top-3（≤3 条），每条带 `strategy_id=<id>` 引用。
- 同一 `strategy_id` 在一次注入中只出现一次（与既有【可复用策略】摘要块按 id 去重）。
- 块内只有摘要（无 steps 正文，反模式 8）；正文经 `strategy_get` 按需加载
  （只有 active 态可读，该工具默认不绑定、人工 opt-in）。
- worker **全程不发起任何 KB HTTP 调用**；进程环境里没有 KB 令牌变量。

## 记账（自动，确定性代码，不调模型）

- **hit（成功）**：finding 确认（validator reproduced → confirmed）时，沿 yields 边
  回溯产出意图；意图挂了 `strategy_id`（`exploration_nodes.strategy_id`，
  propose_intent 的 W12 字段落列）即记成功：`hit_count+1`、`usage_count+1`、
  `run_utility+1`，`kb_ledger` 一行 `hit`。
- **miss（失败）**：挂引用的意图终态未兑现（无 finding 产出）记失败：
  `miss_count+1`、`run_utility-1`，`kb_ledger` 一行 `miss`。同一（strategy, intent,
  outcome）幂等去重，重跑不重复计数。
- **连败退役**：连续 miss ≥5 次，确定性代码自动置 `state='retired'` +
  `retired_reason='kb: 5 consecutive misses'`（pinned 策略受唯一证人保护不自动退）。
  退役 ≠ 删除，证据链保留。

## worker 的唯一义务

意图总结/收尾总结注明实际采纳的 `strategy_id`（形如「采纳 strategy_id=12」）；
未采纳写明「未采纳（原因）」。这条写在 worker 系统提示（`agent/worker.go` 的
KB 回写义务段）。记账本身不解析文本——引擎按意图列与 finding 产出确定性结算，
总结里的标注是审计与可读性义务。

## 新打法 = 草稿人工审批（不存在免审批直插）

- `GET /api/kb/search?q=`：查重检索（`X-KB-Token` 或人工 JWT）。
- `POST /api/kb/drafts`：草稿提交（`X-KB-Token` 或人工 JWT）；payload
  `{category, template(≥20字), source, applies_to}`。
- `GET /api/kb/drafts?state=`：草稿列表（仅人工 JWT）。
- `POST /api/kb/drafts/{id}/approve|reject`：人工审批（仅人工 JWT）。
  硬门槛：**通用性声明**——`applies_to` 不写清适用条件不予通过。
- 通过后以 **quarantined** 态写入 `strategies`（`CreateStrategy` 结构性只写
  quarantined），再走知识引擎/Curator 晋级；agent 侧没有任何工具能把策略标成
  active/retired。
- 服务令牌 `X-KB-Token` 存数据目录文件 `kb_token`（0600），**不进进程环境变量**
  （XIB 票据 #41 教训：env 注入链与 record 端点已删）；worker/task 调用者 token
  一律 401。

## 复活

人工在策略库页操作：`POST /api/strategies/{id}/revive`（人工 JWT，写明操作人）。
复活后 `state='active'`，失败计数清零重计（miss 明细清理）；hit 明细与证据链保留。
