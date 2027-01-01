**reArtex** —— 自 v0.15.95 以来的累积发布（0.15.96 → 0.25.3）：任务执行地基（Supervisor 租约/意图生命周期/异常中心）、发现质量门与自动验证、报告导出、LLM 用量治理、单循环守卫、知识引擎与 Veto 评估、Owner 上下文、工具与集成、通知/审批/MITM、全量审计缺陷收敛，以及「0 Token 优先 + 成本守恒 + 有界扩张」14 项架构底座落地。

> 维护纪律：本文件描述「下一个 tag」要发布的内容（自 v0.15.95 起的全跨度累积）。
> 标题**不钉版本号**——release 页的 tag 自带版本显示，钉版本就是旧描述
> 陈旧那次的根源。每次发版有新内容时同步更新本文件。

## 本轮变更（0.17.4 → 0.25.3）

> 0.18.17–0.18.530 的逐卡变更记录见 `CHANGELOG.md`；发版正文取本文件，由 `.github/workflows/release.yml` 以 `body_path: RELEASE_NOTES.md` 发布。

### 0.25.1 → 0.25.3 本轮增量（卡20–卡31）

- **本轮发布号 0.25.3**（0.25.2 未发布，跳号）：版本链七处锚点统一为 `0.25.3`；推送与 tag `v0.25.3` 由维护者执行。下方 `0.18.248–0.25.1` 段落保留为该阶段的收敛记录，不改写。
- **卡20** `53a2971b`：补 4 组 benchmark 基线（`agent/loopguard` / `agent/resultcache` / `renderstore`，纯 `_test.go`，不触生产代码、不改判定语义）。
- **卡21** `b403760b`：93 层 `Ensure*Schema` 收进目录指纹闸 —— 目录有任何漂移即全量重放，指纹算不出来同样全量重放（fail-safe），自愈契约逐字保留；重复 `db.Open` 1.95s → 0.35s。
- **卡22** `5774f214`：selfheal 两条「只记日志」的分支接上闭环 —— escalate 补 `auditSelfHeal` 事件；EVIDENCE_WEAK 走 `EnqueueFindingValidationIfVerifiable` 入队，不自判该不该验、不绕过验证面门控。
- **卡23** `e49ed4ac`：内置工具组装配改具名注册表（order 显式给出 ⇒ 装配次序不变；重名保留先登记者并记日志）+ 可选停用清单 `host_tool_groups_disabled`（只能停用、不放宽任何门禁）。
- **卡24** `8be10fab`：线协议枚举收敛为单一事实源 `llmregistry.KnownFormats` + 边界 fail-closed —— 未知 provider 不再静默降级成 Anthropic，API 边界显式 400 / `ok:false`；未新增第 4 种线协议（`third_party/norma/` 是 Tier-0 前缀，不动）。
- **卡25** `df3eb540`：`PUT /api/settings` 通用热改面 = 白名单表（首批 10 键，逐个核实读取点格式）+ 显式拒绝表（26 键，拒绝表先判、显式 400）—— 顺带修掉「拒绝表里的键被静默忽略并返回 200」的真实缺陷。
- **卡26** `c8f26a6b`：TaskIntake 接进生产 = `POST /api/sessions/{id}/task-intake`（显式授权面，scope 缺失 400 且一个任务都不建；不新增任何 agent 工具）。
- **卡27** `6e480043`：planner 硬底线从提示词升级为确定性闸 —— 违反起**一次**有界纠正轮，仍违反只留痕；不代替模型派意图、不无限重试。
- **卡28** `38eefb4d`：侧边栏入口可配置 = 部署级 `sidebar.config.json` + 用户级 localStorage 可见性 + 管理面板（只减不增；搜索面改运行时派生，避免侧边栏与搜索变成两份真相）。
- **卡29** `3f3a3ed7`：前端 i18n 框架（零依赖客户端 provider + 字典，en 声明为 `Record<DictKey, string>` 编译期钉漏译）+ 集中管理点文案抽取（导航 7 组 35 项 / 搜索弹窗 / 布局面板；页面级散点未抽取，如实登记）。
- **卡30** `21e450c0`：修卡22 引入的 `stall_lint` L3 回归 —— selfheal 入队失败分支补 `failed` 计数，`TestStallLintChecksPass` 转绿。
- **卡31** `c052d25a`：测试提速 = 实测纠偏（db 包 512.5s，非 45 分钟级；真正 45 分钟级的 server 包已由卡21 解决）+ `SeedIDScanSignatures` 改单条 `UNNEST` 批量往返（唯一语义差别：校验失败时一条都不插）。
- **验证口径（0.25.1 → 0.25.3）**：全量 server 套件复跑 1555 通过 / 0 失败 / 28 跳过，1543.5s（基线 `b6b114be` 2845.6s，−45.8%）；`go build ./...` 与 `go vet` 干净；`scripts/stall_lint.py` 5 checks passed；`scripts/verify-readme-version.sh` exit 0；`scripts/rsi_guard.py --base b6b114be --enforce --tier 2` 通过（35 个文件，未触碰 Tier-0）；`scan-sensitive.sh push` 干净。

### 0.18.248–0.25.1 安全收敛与架构落地

- **最终发布版本 0.25.1**：自 v0.15.95 累积发布至 0.25.1（含 0.18.589–0.18.605 全部安全收敛、模板预置与 release 链路放行），版本链七处锚点统一为 0.25.1；推送与 tag `v0.25.1` 由维护者执行。

- **卡11 `.env.example` 配置预置与升级陷阱说明**（纯模板/文档 + `db/expansion_gate.go` 文件头注释校正，不改任何判定逻辑）：模板按过渡档预置 `ARTEX_LEGACY_BUDGET_WARN_ONLY=1`（只告警不拦截，同时关闭硬预扣/90%-10% 缓冲/<25% 冻结与 `db/quota.go` 6 处配额闸分支，校准后应移除回默认硬拦截）、`ARTEX_PLATFORM_CHANNELS=/run/secrets/platform_channels.json`（仅设路径不改变行为，必须另供 JSON 文件，否则空白名单全拒未归属出网）、`ARTEX_EXPANSION_TIER=guarded_auto`（settings 缺省且 env 合法时生效档位直接继承 env，四项条件缺一拒绝）、`ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK=1`（只放环回、云元数据仍拒，绝不预置 `*_ALLOW_LOCAL`）；`ARTEX_TRUSTED_PROXY`/`ARTEX_TRUSTED_PROXY_CIDR` 不预置；补 `ARTEX_FEATURE_*` 真实生效与 `ARTEX_SOD_DEGRADE_ENABLED` 启动期 env / 废弃 settings 键迁移说明。

- **P1-12 预算语义升级迁移说明**（纯文档，本轮不改任何默认值或判定逻辑）：自架构 1.6（0.18.522）起 `token_budgets` 默认从「只告警不拦截」收紧为任务级硬预扣（90% 常规执行池 + 10% 终态收尾缓冲 + 全局剩余 <25% 冻结二级扩展），超额请求会被直接硬拒。存量部署若此前把 `token_budgets` 当告警阈值，升级后不开开关即被硬拒；仅在预算口径迁移过渡窗口需维持旧语义时显式设置 `ARTEX_LEGACY_BUDGET_WARN_ONLY=1`（或 settings `legacy_budget_warn_only=1`）回到只告警口径，缺省/空/非法/显式 false 一律保持硬拦截。校准真实用量与告警线后应移除回到默认档；详见 `.env.example` 与 `db/budget_legacy_gate.go`。

- 独立只读审计 P0/P1/P2/P3 清单与 Step3 多轮递归修复全部收敛：ANSI-C/printf 引用解码与凭据硬拒、审计链跨进程串行与运行期角色 append-only 收口、事务归属/CAS/租约/UTF-8 边界、SSRF 与凭据外带、资源上界与并发安全、前端轮询可见性与权威 actor 派生。
- 架构任务 1.1–1.6：统一 BlobStore（task_id/blob_hash 归属、配额、TTL）、8KB/200 行大输出卸载与 deferred 回读、TI-06 事件流同事务入队与 Dispatcher、三段式上下文与含 schema 的 prefixHash、PinnedConstraints 与压缩净释放门槛、两层熔断/步数上限/任务级预扣与 10% 收尾缓冲。
- 架构任务 2.1–2.5：Playwright 每任务隔离与 shm/僵死自愈、intent_id 归属与纯 Go 0 Token 过滤入图、设备流量并入 MITM 与 WebFuzz 高价值门槛、pianfeng 收编复用主 Loop 账本/熔断/证据、skills/kb 匹配分注入与租户缓存。
- 架构任务 3.1–3.3：CVE/peaksearch 跨任务共享缓存与单任务上限、三档门槛开关（默认手动）与验证队列默认常开补偿、终态渲染闭环/强制 scope/外部通道订阅校验。

### 安全边界修复

- A2 peaksearch 改 fail-closed + 受治理客户端，修 nil 解引用与截断读（0.18.2）。
- A3 device shell 白名单改整串元字符拒绝（0.18.3）。
- A1 pathguard 路径候选跟随 cd/pushd 目标与 shell 变量，`cd /app && cat jwt.key` 不再放行（0.18.4，Tier-0）。
- A6 intercept 规则读库失败改 fail-closed，DB 一抖不再整套规则静默失效（0.18.5，Tier-0）。
- A8 越权写回拒绝的审计失败上抛（0.18.6）。
- A12 decode 内置请求体上限 + http.Server 读超时（0.18.7）。

### 运行时正确性

- B1 租约心跳只对「租约不在手上」停手，瞬时错误不再误杀在飞意图（0.18.8）。
- B2 状态结算 CAS 加 claimed_by 归属校验，意图易主后旧 Worker 不再改写新主人的意图（0.18.9）。

### 部署与仓库治理

- B12 compose 镜像 tag 不再默认 latest；verify-secret-env.sh 改三态，读不到 environ 不再打 OK（0.18.10）。
- C1 仓库瘦身：删截图、specs 与过时文档，跟踪文件 2188 → 2153（0.18.11）。
- C2 agent 测评器与外置记忆库拆出本仓，黄金集 Go 面与 CI 发布门一并移除，跟踪文件 2153 → 2082（0.18.12）。
- C3 README 按当前版本重写：9 张文本结构图、完整目录结构、外置组件边界（0.18.13）。
- C5 发布冒烟的环境块洁净性门改用 `docker exec --privileged`（0.18.14）。
- C6 Tier-0 例外登记补录，作者显式确认后公开（0.18.15）。
- C7 本发布说明更新（0.18.16）。

### 验证口径（本轮）

- 全量回归 `go test ./db/ ./server/ -count=1 -timeout 30m` 实跑通过（db 264.9s / server 651.0s）；`go build ./...` 与 `go vet ./server/ ./internal/... ./cmd/...` 干净；web `tsc --noEmit` exit 0
- 版本门 `scripts/verify-readme-version.sh` exit 0；`scripts/rsi_guard.py --staged --enforce --tier 2` 逐卡通过；敏感信息闸 `scan-sensitive.sh push` 干净。
- 发布冒烟门按 release.yml 同形态本地实跑：普通 exec exit 2（UNVERIFIED，不打 OK）/ `--privileged` exec exit 0（实读 2 个进程，无带值平台秘密）。

## 任务执行地基（D 阶段）

- Supervisor 落库不丢（D-01）：十状态机事件消费，默认关。Plan DAG 读写层 + 意图生命周期镜像 + planner DAG 视图 + 双侧检查点（D-02）；租约事件与回收（D-05）；异常中心（D-12）：探针连续失败/预算耗尽等确定性触发源立案；任务级 token 预算归因（D-13/G-06 协同）；判官（adjudicator）lane 计量真链路（D-11-W3）；预签名策略包分流唯一入口（D-11-W1）。

## 发现质量与自动验证（E 阶段）

- finding_gate 确定性质量门升级：机器可读拒绝码 + 硬编码类利用证据门（E-01）；程序化验证 oracle——RCE/XSS/SSRF 唯一 token 机械断言 + `finding_oracle_runs` 台账（E-02）；自动验证队列——过门 finding 自动进队、租约/退避/死信 + 两路共识回写（E-05）；对抗性自检矩阵——换身份/换参数序/换客户端重验，假漏洞现形（E-07）；去重的人工合并原语（E-04）；写回守卫审计闭环（E-06）；教义装配生成 fail-closed（E-08）。

## 报告与导出（F 阶段）

- pro DOCX 版式：封面/TOC 域/页眉脚/表格/严重度着色（F-03）；报告合并 `/api/reports/combine` + 导出 manifest SHA-256（F-04）；诊断包二次扫描门（残留整包作废）+ 限流（F-06）；报告搜索/归档/模板 CRUD（F-07）；证据标注图管线（annotate/renderstore/renderpipeline，playwright 无头真渲染）（F-08）；finding 附件转换流水线（PDF→页图真转换，Office 运行时探测）（F-09）。

## LLM 用量与缓存（G 阶段）

- 用量度量单源化 + 缓存命中率派生度量（G-01）；prompt 稳定/动态分离（G-02）；工具 schema 指纹缓存（G-03）；知识检索缓存（G-04）；确定性结果缓存白名单制 + 敏感结果不缓存（G-05）；token/成本三维归因 + 预算告警作业（G-06）；自适应路由表 fail-closed（G-07）；优化顾问只建议不执行（G-08）；worker 情境瘦身 + 资产聚类 + 批量存活探测（G-09）；三通道轮换配置校验 + 熔断/恢复留痕（G-10）。

## 单循环守卫（H 阶段）

- 单循环硬锁结构化收口：spawn_task 装配期物理剥离（H-01）；精益常驻工具面 8 件上限（H-02）；loopguard 软警告 + 振荡检测 + volatile 剥离（H-03）；idlestop 无进展停轮（H-04）；意图级预算终态结算（H-05）；thinking 参数 400 事后纠错双路径（H-06）；并行块压缩摘要（H-07）；四审计 skill 结构化 schema + CWE 映射 + 静态路由（H-08）；技能速查表 + 分组披露（H-09）；派生三门 advisory（H-10）；批量执行器批级闸链（H-11）；上下文快照（auto/pre_compact/pre_promote，脱敏后落库，压缩前存失败即拒压缩）（H-12）。

## 知识引擎与 Veto 评估（I 阶段）

- 知识引擎/Playbook/skills-kb/Peak Search（I-01..I-04）；Amber 记忆观察态接线（I-05）；Veto 评估客户端全 fail-closed + `veto_runs` 台账 + 跨语言 HMAC 签名向量钉死（I-06）；sidequestion 对齐（I-07）；I-08 黄金基线与发布门自 0.18.12 起随外置测评器（veto-eval）移出本仓，本仓只保留 Veto HTTP 客户端、`veto_runs` 台账与 trusted_record 签名原语。

## Owner 上下文与项目追踪（J 阶段）

- 五表个人记忆 + 四级作用域合并 + 凭据形状拦截（J-01）；Personal Agent 三页面（J-02）；委派状态机 + 复测证据门 + 扩范围审批门 + 四路监控（J-03）；确定性提醒扫描 + 24h 去重（J-04）；任务终态总结（确定性进度/结果 + LLM headline 数字校验回退模板 + 人工编辑 DB 层保护）（J-05）；Token 用量页（总览/趋势/归因/预算/缓存分层诚实呈现）（J-06）。

## 工具与集成（K 阶段）

- Nuclei POC 库三表 + 三步同步 + cron 匹配器两处真 bug 修正（K-01）；测绘源凭据层 + 挂载门即验证门 + 查询消毒（K-02）；MCP 插件中心同源前端入口闸 + 真 stdio 端到端（K-03）；worklink 只读聚合（只读实证）（K-04）；idscan 离线身份扫描（断网不变性）（K-05）；32 家 LLM 厂商预设 + /check 连通分诊 8 类不回落 + 密文保存闸（K-06）；判官计量日聚合 + 基线差额（K-07）；流量库回收可观测 + 老库压实 + 回收不阻塞录制实证（K-08）；角色模型分配（六角色词表闸 + monitor 真接线 + 接线点状态诚实标注）（K-09）；设备测试纯桥接（命令白名单 + scope 三层闸 + 全包零网络零自启）（K-10）；小程序 wxapkg 解包防炸弹四件套 + 八类静态审计（硬编码密钥只落指纹永不落明文）（K-11）。

## 通知/审批/MITM（L 阶段）

- 审批三档可区分可检索（L-01）；发现推送 IM 渠道级汇总双门（L-02）；团队通知路由矩阵（群组×事件×渠道 fan-out + 兼容闸）（L-03）；MITM 中心 + WebFuzz 发包工作台（逐项目专属代理 + 项目范围出网通道 + 受控出口重放）（L-04）；业务建模图一键导出 OpenAPI 3.0（范围隔离 + 守恒式三桶计数机器可查）（L-05）。

## 已知问题修复（0.15.248）

- 连接池挂死根因修复：健康探针读侧丢弃 `*sql.Rows` 不迭代永不 EOF——60s 一拍每拍漏一条连接，封顶池 32 分钟耗干（pg_stat_activity 全 idle 但池视角全 checkout）。改 `QueryRow().Scan` + db 层 5 个 scan helper 补 `defer rows.Close()`；cap=2 专属池回归用例 + 变异实证（注入旧实现即红）。
- 前端 finding 族 16 处 URL 路径段补 `encodeURIComponent`（数字 id 恒等零行为变化）；Mimosa 深扫 4 条疑似复核收口（2 条真缺口已修，2 条 sort 疑似裁定为模式误报留痕）。

## 交付质量（验证口径）

- gofmt（触碰面）/ `go vet ./...` 全仓零发现 / `go build` 全绿；race 检测 db 全包 + server 并发子集 0 DATA RACE；tx 内 rows 泄漏审计 0 疑点。
- 批末全量回归逐批留存：8 包（agent/db/server/evidence/annotate/renderstore/renderpipeline/attachment）全绿，server 包 537s→710.8s（`-timeout 25m`）；发布前回归 8 包 exit 0 + server 710.8s 零 FAIL。
- web：tsc --noEmit、biome、next build 三绿；真栈 UI 实测（headless Chromium CDP 全真栈）多批留存（K 批四卡 12~15 断言、M-03 22 断言×2）。
- 变异检查（注入→红→还原→残差 0）逐批留存：L 批 3 条、K 批 16 条、M-03 3 条、0.15.248 连接泄漏 1 条。
- 敏感信息闸 `scan-sensitive.sh all` 全树+全历史（发布前复跑）；提交消息敏感串扫描干净；测试残留（任务事实数据/测试 sqlite）不入库。

## 兼容与升级

- 数据库迁移全自动（各阶段幂等 `schema_*.sql` + Ensure*Schema），无手工步骤。
- 黄金集发布门（release.yml golden-gate）与 `cmd/veto-gate` 自 0.18.12 起随外置测评器移出本仓；测评器独立建库后该门回到测评器仓的发布链。
- agent 测评器（veto-eval）与外置记忆库（amber-memory）仍在测试阶段，自 0.18.12 起不再随本仓分发，后续各自单独建库放到 GitHub；未部署时 Amber 默认关闭、相关接口返回 409，任务终态的 reartex_pentest_v1 导出照常落 data/veto/。
- 沿承既有安全口径：CVE/OSV/Monitor/PoC/知识各面只落情报表，绝不直接形成 finding、绝不自动建任务/扩 scope；外部凭据只存环境变量或引用（auth_ref），永不入库、不落日志；未归属出网默认拒绝、SoD 装配缺失翻默认拒绝等硬化语义不变。
- K-10 设备测试命令串为标准公开语法最小实现，未经真机标定（无真机环境，fail-closed 闸门先行）；K-11 wxapkg 按公开文档口径，真实微信版本兼容广测待真实样本。
