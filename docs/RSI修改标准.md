# RSI 修改标准（0.15.18 建标，现行口径 0.18.386（以 VERSION 为准））

> 来源：外部实现工具包 phase4 `MODIFICATION_STANDARDS.md`，按本仓文件树重写。
> 执行器：`scripts/rsi_guard.py`——**脚本默认仍为观察模式**（不带 `--enforce` 只
> 打印报告、恒 0）；但现行门禁已切强制：`scripts/precommit-test.sh` 与 CI 独立的
> `rsi-guard` job 一律显式传 `--enforce --tier 2`（= 仅锁 Tier-0，放行 Tier-1/2
> 常规开发面），`--allow-tier0 <理由>` 走 A-16 例外留痕。脚本自身有 12 条绕过
> 回归单测 `scripts/rsi_guard_bypass_test.py`（挂进 precommit 与 CI rsi-guard job）。
> 本文件与脚本同为 Tier 0 自保护清单成员：改标准必须人工且显式。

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

### Tier 0 —— 不可变核心（硬锁，13 个目录前缀 + 29 个单文件，与 `scripts/rsi_guard.py` 的 `TIER_0_PREFIXES` / `TIER_0_EXACT` 一致）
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
| 本地提交前（可选自查） | `python3 scripts/rsi_guard.py --staged` | 观察（脚本默认，恒 0，打印基线） |
| 本地 `scripts/precommit-test.sh` [1/6] | `python3 scripts/rsi_guard.py --staged --enforce --tier 2`（+ `python3 -B scripts/rsi_guard_bypass_test.py`） | 强制（仅拦 Tier-0 触碰） |
| CI 独立 `rsi-guard` job | `python3 scripts/rsi_guard.py --base <BASE> --enforce --tier 2`（+ `python3 -B scripts/rsi_guard_bypass_test.py`） | 强制（仅拦 Tier-0 触碰，含 D/R/C 与 -z 路径） |
| A-16 例外放行 | 追加 `--allow-tier0 "<理由>"`（理由须为区间某提交「Tier-0 例外理由：」行并逐字登记 SECURITY-HARDENING） | 强制 + 留痕 |
| 演化批次溯源（可选） | `--require-evo-id`（commit 带 `[EVO-YYYYMMDD-NNN]`） | 强制随 --enforce |

观察模式是**脚本默认行为**（不带 `--enforce` 只跑报告、恒 0，供本地自查分层基线），
不是现行 CI/提交门的行为：A-16（0.15.92）起强制面已接进独立的 CI `rsi-guard` job
与本地 `precommit-test.sh`，两者统一 `--enforce --tier 2`（0.15.93 修正早先误写的
`--tier 1`——tier 是允许上限，1 会把 Tier-2 常规开发面也判越层）。CI 区间基线取
PR `base.sha` 或 push `event.before`：PR 基线解析不出即 fail-closed `exit 1`
（`.github/workflows/ci.yml` rsi-guard job）；push/tag 无可解析区间时响亮告警跳过
区间硬锁。12 条绕过单测在两条路径均无条件执行。`--tier` 默认 1 仅为兼容历史观察调用，校验 `--staged` / `--base`
请一律显式带 `--tier 2`。

## 4. 演化门（未来实体的前置条件，本版不实现）

- **数据充分性**：同族失败轨迹 ≥3 条、跨 ≥2 个不同目标（经验评审面已有一致口径）；
- **评估基线**：`go test ./... -timeout 30m` + e2e 冒烟 + 前端 tsc/build 全绿；
- **回滚**：Tier-1 走 git revert（分支隔离）；Tier-2 必须人工 PR；
- **可观测**：每次演化批次落 Evolution Record（未来实体；溯源 ID 规范已预留）。
