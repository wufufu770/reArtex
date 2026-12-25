# RSI 修改标准（0.15.18，批次 C 观察模式）

> 来源：外部实现工具包 phase4 `MODIFICATION_STANDARDS.md`，按本仓文件树重写。
> 执行器：`scripts/rsi_guard.py`（**观察模式默认**——只记录不阻断；启用 RSI 时加
> `--enforce` 切强制）。本文件与脚本同为 Tier 0 自保护清单成员：改标准必须人工
> 且显式。

## 1. 职责分离与手动触发模型

与平台 SoD 同构：**没有任何单一 agent 可以同时执行任务、改写宿主、批准自己的变更**。
RSI 演化只由人从 web/ 显式触发（未来的 readiness 门通过后），绝不在后台自治。

| 角色 | 职责 | 写权限 |
| :--- | :--- | :--- |
| 运行 Worker（agent 三 lane） | 执行任务，轨迹/产出照既有链落库（传承图/经验权重/活动流） | 仓库只读 |
| 演化 Meta-Agent（未来，人工触发） | readiness 通过后在隔离分支起草 Tier-1/2 补丁 | 仅 Tier-1/Tier-2 路径；Tier 0 零访问 |
| 评估器（独立测试/评分面） | 回归套件 + 留存基准 + `go test` | 仓库只读，评分写 Evolution Records |
| 人类维护者 | 触发演化、审 diff、合并 Tier-2、审计 Tier-1 | 全量 |

**记忆库裁决（关键）**：**不引入工具包的外部 mcp-memory/pgvector 三表**——本仓已有
传承图（legacy 蒸馏→评审→注入）+ 经验权重卡 + strategies + memory 层，RSI 的经验
沉淀继续走平台内单一体系，避免双记忆库分裂。`experience_manual ≥3 证据`、
`3 桶分诊` 等约束思想在平台内经验评审面（三门评估/权重卡）中已有等价物。

## 2. 分层路径权限矩阵（0.15.18 按当前文件树核定）

### Tier 0 —— 不可变核心（硬锁）
`guard/`、`netguard/`、`pathguard/`、`internal/actionpolicy/`、`internal/evolution/`、
`internal/evolutionguard/`、`internal/scopepolicy/`、`internal/shellcmd/`、
`internal/sod/`、`internal/sodpolicy/`、`third_party/norma/`、`patches/`、`selfupdate/`
整目录；加上清单内单文件：
`agent/{approval_policy,scope_policy,sod_scope,sod_tools,sensitive_result,tier_judge,edge_gate,strategy_proposal_guard,constraints,toolpolicy}.go`、
`server/{sod_api,sod_categories_api,sod_chain,sod_feed,sod_review_store}.go`、`server/{egress_governance,governance_tools,role_policy,trust_rules,auditor_gate,merged_gate_wiring,task_scope_guard}.go`、
`db/{crypto,nkey,audit_chain}.go`、`db/role_grants.sql`、`config/masterkey.go`、
`docs/RSI修改标准.md`、`scripts/rsi_guard.py`。
**例外**：`intercept/prompt.go` 是 Tier 2（职责链边界提示词，人工合并可改）。

### Tier 1 —— 例行动微演化（评估门控）
`skills/**`（SKILL.md ≤300 行膨胀帽 + 脱敏门）；`agent/prompts/` 域提示词
（arbiter/creative/curator/redteam/verifier/miniprogram/edge/edge-exec；相对基线
增幅 ≤+15%）。结构化输出块/占位符必须保持（prompt.go/promptcatalog.go 依赖）。

### Tier 2 —— 宏观演化（人工合并）
`agent/`（编排核心）、`intercept/prompt.go`、`agent/prompts/{intent-normalizer,policy-gate}.md`、
`server/`、`db/`（非 Tier 0）、`mcphttp/`、`web/`、`enrich/`、`evidence/`、`report/`、
`traffic/`、`cmd/`、`llmpool/`、`llmrec/`、`config/config.go`。

### 未归类路径
`classify_path` 返回 None 的文件（如 docs/、scripts/ 多数、资源文件）不在 RSI
权限矩阵内——由既有门（敏感扫描/lint/测试）管辖。

## 3. 门禁运行面

| 场景 | 命令 | 模式 |
|---|---|---|
| 本地提交前（可选自查） | `python3 scripts/rsi_guard.py --staged` | 观察（恒 0，打印基线） |
| CI（secret-scan job 追加步） | `python3 scripts/rsi_guard.py --base <event.before>` | 观察 |
| 启用 RSI 后的 pre-commit | `python3 scripts/rsi_guard.py --staged --enforce --tier 1` | 强制（命中即拦） |
| 演化批次溯源 | `--require-evo-id`（commit 带 `[EVO-YYYYMMDD-NNN]`） | 强制随 --enforce |

观察模式的价值：先在不影响任何人的前提下跑出「人类主导变更的分层基线」——等
批次 D 之后的 RSI 实体真正落地时，把 `--enforce` 接进 pre-commit/CI 即完成切换，
不需要再改脚本语义。

## 4. 演化门（未来实体的前置条件，本版不实现）

- **数据充分性**：同族失败轨迹 ≥3 条、跨 ≥2 个不同目标（经验评审面已有一致口径）；
- **评估基线**：`go test ./... -timeout 30m` + e2e 冒烟 + 前端 tsc/build 全绿；
- **回滚**：Tier-1 走 git revert（分支隔离）；Tier-2 必须人工 PR；
- **可观测**：每次演化批次落 Evolution Record（未来实体；溯源 ID 规范已预留）。
