**reArtex** —— 自 v0.15.95 起的累积发布（0.15.96 → 0.25.3）。逐卡变更记录见 `CHANGELOG.md`。

> 维护纪律：本文件是 release 正文（由 `.github/workflows/release.yml` 以 `body_path` 发布），
> 只写「这一版要让人知道的」；历史阶段清单与逐卡细节留在 `CHANGELOG.md`。

## 本轮变更（0.25.1 → 0.25.3）

**性能**

- 93 层 `Ensure*Schema` 收进目录指纹闸：目录有任何漂移即全量重放，自愈契约不变；重复 `db.Open` 1.95s → 0.35s，server 套件 2845.6s → 1543.5s（−45.8%）。
- `SeedIDScanSignatures` 改单条 `UNNEST` 批量往返（7 次 → 1 次）；补 4 组 benchmark 基线（纯 `_test.go`）。

**安全与正确性**

- 线协议枚举收敛为单一事实源 `llmregistry.KnownFormats`：未知 provider 不再静默降级成 Anthropic，API 边界显式 400。
- selfheal 两条「只记日志」分支接上闭环：escalate 补审计事件；EVIDENCE_WEAK 走 `IfVerifiable` 入队，不绕过验证面门控。
- planner 硬底线从提示词升级为确定性闸：违反起一次有界纠正轮，仍违反只留痕。
- `PUT /api/settings` 热改面改白名单表（10 键）+ 显式拒绝表（26 键，拒绝表先判、400）；修掉「拒绝表里的键被静默忽略并返回 200」。
- 修 selfheal 入队失败分支的 `stall_lint` L3 回归。

**灵活性**

- 内置工具组装配改具名注册表 + 可选停用清单 `host_tool_groups_disabled`（只能停用，不放宽任何门禁）。
- TaskIntake 接进生产：`POST /api/sessions/{id}/task-intake`（显式授权面，scope 缺失 400 且一个任务都不建）。
- 侧边栏入口可配置：部署级 JSON + 用户级可见性 + 管理面板（只减不增）。
- 前端 i18n 框架（零依赖客户端 provider）+ 导航/搜索/布局面板文案抽取；默认语言与改造前逐字一致，页面级散点未抽取。

## 升级注意

- 0.25.2 未发布，本次为跳号。
- `token_budgets` 默认硬拦截（90% 执行池 + 10% 收尾缓冲 + 全局剩余 <25% 冻结二级扩展），超额直接硬拒；过渡期可设 `ARTEX_LEGACY_BUDGET_WARN_ONLY=1` 回到只告警，校准后应移除。
- `.env.example` 预置过渡档/平台通道/扩张档位/agent 环回逃生，含义见模板注释；`ARTEX_PLATFORM_CHANNELS` 必须另供 JSON，否则空白名单全拒未归属出网。
- 数据库迁移全自动（幂等 `schema_*.sql` + `Ensure*Schema`），无手工步骤。
- agent 测评器（veto-eval）与外置记忆库（amber-memory）不随本仓分发；未部署时 Amber 默认关闭、相关接口返回 409。

## 验证

- server 套件全量复跑 1555 通过 / 0 失败 / 28 跳过（1543.5s）。
- `go build ./...`、`go vet`、`stall_lint.py`（5 checks）、`verify-readme-version.sh`（exit 0）、`rsi_guard.py --enforce --tier 2`（未触碰 Tier-0）、`scan-sensitive.sh push` 均通过。
- release 链路（frontend / go-test / rsi-guard / readme-version / e2e-smoke / 五平台 binaries / docker / release）全绿。
