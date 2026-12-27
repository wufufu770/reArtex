# reArtex

**一个以安全边界为核心的 AI 辅助渗透测试与攻击面验证平台。**

reArtex 是基于 ARTEX 演进的独立安全加固分支。项目采用 Go 单体后端、内嵌 Next.js 静态前端和 PostgreSQL，
Agent 能力由随仓库维护的 `norma` SDK 提供。它围绕任务规划、工具执行、资产与探索图、发现管理、
业务逻辑验证、流量留证和可审计的操作控制构建完整工作流，并在 Agent 与底层工具之间建立独立的执行控制面。

> **当前版本：`v0.18.375`**  
> 当前版本号以仓库根目录 `VERSION` 文件及 GitHub Release 为准。  
> **项目仍在快速演进中。** README 中的「当前能力」对应仓库已发布实现；「后续演进方向」是架构路线，不代表已经合并到当前版本。

<p align="center">
  <a href="https://github.com/wufufu770/reArtex/releases">Releases</a> ·
  <a href="https://github.com/wufufu770/reArtex/blob/main/CHANGELOG.md">Changelog</a> ·
  <a href="https://github.com/wufufu770/reArtex/blob/main/RELEASE_NOTES.md">Release Notes</a> ·
  <a href="https://github.com/wufufu770/reArtex/issues">Issues</a>
</p>

---

## 目录

- [项目定位](#项目定位)
- [当前能力](#当前能力)
- [系统架构](#系统架构)
  - [总体架构](#总体架构)
  - [任务与意图生命周期](#任务与意图生命周期)
  - [工具调用安全闸](#工具调用安全闸)
  - [数据模型：探索图、资产图与锚点](#数据模型探索图资产图与锚点)
  - [部署拓扑](#部署拓扑)
  - [数据面与备份](#数据面与备份)
  - [发布与验证流水线](#发布与验证流水线)
- [agent 测评器与外置记忆库（测试阶段）](#agent-测评器与外置记忆库测试阶段)
- [技术栈](#技术栈)
- [快速开始](#快速开始)
  - [Docker Compose 部署（推荐）](#docker-compose-部署推荐)
  - [预编译版本](#预编译版本)
  - [从源码构建](#从源码构建)
- [首次使用](#首次使用)
- [配置说明](#配置说明)
- [运行与维护](#运行与维护)
- [目录结构](#目录结构)
- [近期加固](#近期加固)
- [后续演进方向](#后续演进方向)
- [安全使用边界](#安全使用边界)
- [贡献与反馈](#贡献与反馈)
- [许可证](#许可证)

---

## 项目定位

reArtex 不只是一个调用命令行工具的 LLM 外壳。它把测试任务、执行意图、资产、事实、漏洞发现、HTTP 流量和审计记录组织成可以持续查询与复核的数据系统。

项目当前有三个主要目标：

1. **让 Agent 能够推进真实的测试任务。** 将用户目标拆解为可执行意图，由任务运行时协调 Main Agent、Planner 和 Worker 完成分析、工具调用、结果回写和后续规划。
2. **让测试过程可追踪、结果可复核。** 执行过程、资产关系、发现、请求响应和审批记录都进入持久化存储，避免结论只存在于一次 LLM 对话中。
3. **让自动化服从明确的安全边界。** 任务范围、工具审查、操作约束、审批、数据库权限和审计机制共同构成执行控制面。

reArtex 维护自己的版本与发布线，不自动跟随上游 ARTEX 的代码变更。

## 当前能力

以下能力来自当前仓库代码、`CHANGELOG.md` 和 `v0.18.375` 发布说明。

### 1. 任务编排与 Agent 执行

- **Main Agent**：面向用户的任务对话与编排入口，可读取任务态势、调用任务工具，并对运行中的 Worker 进行 `steer` 纠偏。
- **Planner**：结合目标、探索图和当前任务上下文拆解目标、生成或调整执行意图。
- **Worker**：领取意图并调用工具执行，将新资产、事实、发现和执行记录写回任务状态。意图由租约保护：认领写 `claimed_by` 并按心跳续租，结算走带归属校验的 CAS。
- **任务控制**：支持任务暂停、恢复、取消和并发准入；运行中的 Worker 支持单项控制，任务并发上限可配置，排队任务按 FIFO 准入。
- **任务继承**：新任务可以关联多个来源任务，并只读继承直接来源任务的目标、事实、漏洞、已完成意图、资产范围和上下文；新任务仍保持独立的执行队列、工作目录和对话历史。
- **LLM 用量记录**：按任务、会话、模型和配置统计输入、输出及缓存 Token，并记录运行轮次、耗时、终止原因等执行信息。

> 当前发布版本仍然包含 Main Agent、Planner 和 Worker 等既有运行角色。后续计划中的 Single-Agent 主执行架构尚不能视为 `v0.18.36` 已交付能力。

### 2. 双图数据模型：探索图与资产图

- **探索图（Exploration Graph）**：记录单个任务的目标、意图、执行推进、事实、发现及其关系，回答「这个任务做过什么、为什么继续这样做」。
- **资产图（Asset Graph）**：跨任务维护共享资产及其关系，支持企业、根域名、子域名、IP、服务和接口等资产的组织与查询。
- **锚点关联**：将任务探索过程与资产实体关联起来，可以从任务探索方向追踪涉及的资产，也可以从资产反查相关任务和执行记录。
- **企业与任务范围**：支持企业资产范围、任务测试资产和来源任务上下文；域名、URL、IP、CIDR、ICP 及企业关键词可按规则识别和使用。
- **覆盖度控制**：任务可选择是否启用资产覆盖度统计；顺带发现但不属于本任务覆盖范围的资产可单独标记，避免污染覆盖度数据。

### 3. 发现管理与漏洞复测

- 集中查看跨任务发现，支持按任务或资产组织与筛选。
- 发现记录可关联资产、执行轨迹、请求响应和证据。
- 支持编辑发现名称、类别、严重程度和处置状态，并支持从发现创建深入验证意图。
- 提供独立复测会话，复测结论区分**仍可复现、已修复、无法确认**，并保留历次结论与证据。
- 复测结果可以同步更新漏洞处置状态，避免只保留一次性的判断。

### 4. 偏锋探索与可编方法论

`/function/pianfeng` 提供独立的偏锋探索入口：

- 可直接布置偏锋探索任务，页面与 `POST /api/edge/run` 及 `edge_run` 工具使用同一宿主执行链。
- 展示真实运行记录、状态、判据进度和停止信息；运行中的任务可以停止。
- 内置方法论条目支持编辑名称、档位、证据级、判据、说明、标签和优先级。
- 内置条目覆盖采用 override 方式保存，并可恢复默认；自定义条目执行同类校验。
- 方法论启停和优先级、本体修改会进入运行时注册表，影响后续轮换与判定。

### 5. 业务建模与行为差异发现

业务建模能力维护两层模型：**Design**（系统或业务「声称应该如何工作」的设计层描述）与 **Behavior**（测试过程中观察到的实际行为）。

当设计声明与实际行为之间存在可验证差异时，系统可以将差异转化为发现，形成「业务建模 → 行为验证 → 差异 → 发现」的闭环。建模可由发现或任务创建等事件触发。

### 6. 安全控制、范围约束与审计

reArtex 将工具执行控制放在 Agent 与底层工具之间，而不是只依赖提示词要求 Agent 自律。

- **范围约束**：任务可维护 allow/deny 操作约束，并将约束注入 Planner 与 Worker 的执行上下文。
- **SoD 审查链**：对工具意图和复合命令进行规整与审查；复合命令会按子动作检查，不能因为整体字符串通过就跳过内部动作判定。
- **命令拦截**：支持字符串/正则规则，并可在规则未命中时使用模型进行 `ALLOW` / `ASK` / `DENY` 语义判定；规则读库失败按 fail-closed 阻断，模型判定失败和审批超时按配置处理。
- **审批与复核**：保留审批门、复核过期控制和结构化审计结果；拒绝原因包含被拒绝的目标或操作信息。
- **路径与本地操作边界**：对工作目录写入、路径访问和本地操作进行区分，兼顾任务工作区操作与范围外访问控制。
- **数据库最小权限**：Docker 部署通过 `scripts/db-role-bootstrap.sh` 创建受限运行角色。运行期角色没有创建表、删除表或修改数据库结构的权限；启动迁移使用单独的管理连接。
- **凭据保护**：Docker Compose 使用 secret 文件传递数据库连接信息与 LLM 凭据，避免把口令直接暴露在容器环境变量配置面；应用启动自检会检查进程环境块中是否残留平台秘密。
- **交付安全检查**：发布流程包含测试门、二进制版本校验、容器环境块检查、ptrace 能力检查和构建来源证明。

这些控制降低了误操作和权限越界风险，但不等同于对任意不可信工具、同 UID 子进程或宿主机的完整沙箱隔离。生产或高风险环境仍应采用独立主机/容器、网络策略和最小权限部署。

### 7. 流量记录与证据留存

- 提供独立 HTTP 流量录制代理，默认监听 `8788`。
- 将请求与响应作为完整 exchange 保存；大正文可进入按内容 hash 去重的 blob 存储。
- 支持流量全文检索，包括正文子串与中文检索；大正文支持流式下载，历史数据保持兼容读取。
- 工具执行、流量和发现之间保留关联，便于复核 Agent 的实际操作与结论。

### 8. LLM、模型兼容与故障切换

- 支持 Anthropic、OpenAI Chat Completions 和 OpenAI Responses 等请求格式。
- 模型请求形状由 profile 配置驱动，包括 thinking、reasoning effort、stream、输出 Token 字段和上下文窗口等。
- 支持为任务配置有序 LLM 配置链，并在识别到供应商额度耗尽等明确情形时切换到下一配置。
- 支持全局 LLM Pool、健康状态、失败兜底、冷却恢复和手动重置。
- 可按角色绑定模型；角色绑定、任务配置链和全局配置按既定优先级解析。
- 支持流式与非流式调用、用量账本和配置连通性测试。

### 9. MCP、Skills 与浏览器工具

- 支持本地 Skills 目录和技能管理。
- 支持远程 MCP 的 Streamable HTTP（`http`）和旧版 SSE（`sse`）连接模式。
- 镜像内置 `reartex-cve-mcp` sidecar 的只读客户端，提供 CVE 情报查询能力。
- Docker 镜像预装 Playwright MCP / CLI 与 Chromium，减少首次使用浏览器工具时的运行时下载步骤。
- 镜像当前对公开 Skills 做构建期白名单校验，避免本地私有技能被意外打包进公开镜像。

### 10. 报告、备份与交付设施

- 提供任务、发现、执行过程和流量等数据的管理界面。
- `scripts/backup.sh` 支持导出 PostgreSQL、工作目录和审计链头等备份内容。
- CI 包含 Go 编译、vet、测试与前端检查；端到端冒烟覆盖主要路由。
- Release 支持 Linux、macOS、Windows 多平台二进制打包，并提供 `SHA256SUMS`、SBOM 和构建来源证明。
- Docker 镜像发布到 GitHub Container Registry，并执行发布后启动冒烟检查。

---

## 系统架构

本节用文本结构图（Mermaid）描述系统分层、生命周期、控制面、数据模型、部署拓扑与交付链路，不使用图片文件。

### 总体架构

```mermaid
flowchart TB
    U["操作人员 / 浏览器"] --> UI["Next.js 静态前端（内嵌于 Go 二进制）"]
    UI -->|"HTTP + SSE"| API["server/：HTTP API · 鉴权 · 任务与会话生命周期"]

    subgraph RUNTIME["任务运行时"]
        MAIN["Main Agent：对话 · 编排 · steer 纠偏"]
        PLAN["Planner：拆解目标 → 生成意图"]
        QUEUE["意图队列与租约（open → running → 终态）"]
        WORKER["Worker：认领意图 → 调用工具 → 写回"]
        MAIN --> PLAN --> QUEUE --> WORKER
    end

    API --> RUNTIME

    subgraph GATE["执行控制面（位于 Agent 与工具之间）"]
        SCOPE["范围约束 allow / deny"]
        SOD["SoD 审查链（复合命令逐子动作）"]
        INTERCEPT["intercept：规则 + 模型判定"]
        PATH["pathguard / netguard：路径与出网边界"]
        APPROVAL["审批门 · 复核过期 · 删除确认"]
        SCOPE --> SOD --> INTERCEPT --> PATH --> APPROVAL
    end

    RUNTIME --> GATE
    GATE --> TOOLS["工具层：系统命令 · Skills · MCP · 浏览器（Playwright）"]

    RUNTIME --> GRAPH["探索图 / 资产图 / 锚点"]
    RUNTIME --> FIND["发现 · 复测 · 证据"]
    API --> LLM["LLM Profile · 配置链 · Pool · 用量账本"]
    API --> TRAFFIC["流量录制代理（8788）与检索"]
    API --> EDGE["偏锋探索与方法论注册表"]
    API --> BIZ["业务建模：Design / Behavior 差异"]

    GRAPH --> PG[("PostgreSQL")]
    FIND --> PG
    LLM --> PG
    TRAFFIC --> DATA[("data/：SQLite · Blob · 工作目录")]
    GATE --> AUDIT["审计链（HMAC 链头）"]
    AUDIT --> PG
```

#### 关键组件

| 组件 | 主要职责 |
| --- | --- |
| `web/` | Next.js 前端，静态导出后由 Go 服务内嵌 |
| `server/` | HTTP API、SSE、鉴权、任务与服务生命周期管理 |
| `agent/` | Agent 角色、提示词、执行逻辑与工具定义 |
| `db/` | PostgreSQL schema、数据访问与权限脚本 |
| `guard/`、`intercept/` | 工具执行控制、审查与审批 |
| `netguard/`、`pathguard/` | 网络范围与路径访问控制 |
| `traffic/`、`evidence/` | HTTP 流量、证据记录与查询 |
| `enrich/` | DNS、HTTP 等异步资产补全 |
| `llmpool/`、`llmrec/`、`llmregistry/` | LLM 配置池、调用记录与模型元数据 |
| `mcphttp/`、`skills/`、`cveintel/` | MCP 接入、可扩展技能与 CVE 情报客户端 |
| `internal/` | 内部共享模块（策略、演进合同、守卫等） |
| `report/`、`selfupdate/` | 报告整理、应用自更新与回滚 |

### 任务与意图生命周期

意图状态取值与数据库约束一致（`open` / `running` / `paused` / `done` / `blocked` / `exhausted` / `stopped` / `deleted`）。

```mermaid
stateDiagram-v2
    [*] --> open: Planner 生成意图
    open --> running: Worker 认领（写 claimed_by + 租约）
    running --> paused: 任务暂停 / 人工干预
    paused --> running: 恢复
    running --> blocked: 依赖未满足
    blocked --> open: 解除阻塞
    running --> done: 结算（带归属 CAS）
    running --> exhausted: 超时 / 预算耗尽
    running --> stopped: 取消 · kill · planner 终止
    open --> deleted: 人工删除
    done --> [*]
    exhausted --> [*]
    stopped --> [*]
    deleted --> [*]
```

两条与租约相关的约束（0.18.8 / 0.18.9 起）：

- **心跳只对「租约不在手上」停手**：续租遇到瞬时错误（连接抖动、锁等待）时继续重试，只有明确失去租约才取消在飞意图。
- **结算校验归属**：状态结算的 CAS 同时比对 `claimed_by`，意图被回收并被他人重新认领后，旧 Worker 的结算会被拒绝，不会改写新主人的意图。

### 工具调用安全闸

```mermaid
flowchart TD
    CALL["Agent 发起工具调用"] --> SCOPE{"任务范围约束<br/>allow / deny"}
    SCOPE -->|"命中 deny"| DENY["拒绝 + 审计留痕"]
    SCOPE -->|"放行"| SOD{"SoD 审查链<br/>复合命令拆子动作"}
    SOD -->|"子动作违规"| DENY
    SOD -->|"通过"| RULE{"intercept 规则<br/>字符串 / 正则"}
    RULE -->|"命中 DENY"| DENY
    RULE -->|"命中 ASK"| APPROVE{"人工审批"}
    RULE -->|"未命中"| MODEL{"模型判定<br/>ALLOW / ASK / DENY"}
    MODEL -->|"DENY"| DENY
    MODEL -->|"ASK"| APPROVE
    MODEL -->|"ALLOW"| PATH{"pathguard / netguard<br/>路径与出网边界"}
    MODEL -->|"判定失败"| CFG{"按配置处理"}
    APPROVE -->|"拒绝 / 超时"| DENY
    APPROVE -->|"批准"| PATH
    PATH -->|"越界"| DENY
    PATH -->|"在界内"| EXEC["执行工具"]
    EXEC --> WRITE["结果写回：事实 / 资产 / 发现 / 流量"]
    DENY --> AUDIT["审计事件入链"]
    WRITE --> AUDIT
```

规则面读库失败时按 fail-closed 处理：整套 DB 规则面不可用时阻断并留痕，而不是静默放行（0.18.5 起）。

### 数据模型：探索图、资产图与锚点

```mermaid
flowchart LR
    subgraph TASKDOM["任务域"]
        T["任务 task"]
        I["意图 intent"]
        S["会话 session"]
        F["事实 fact"]
        T --> I
        T --> S
        I --> F
    end

    subgraph ASSETDOM["资产域（跨任务共享）"]
        E["企业"]
        A["资产：根域 / 子域 / IP / 服务 / 接口"]
        R["资产关系"]
        E --> A --> R
    end

    subgraph FINDDOM["发现域"]
        FD["发现 finding"]
        RT["复测记录"]
        EV["证据 / 流量快照"]
        FD --> RT
        FD --> EV
    end

    ANCHOR["锚点 anchor：任务探索 ↔ 资产实体"]
    I --> ANCHOR
    ANCHOR --> A
    F --> FD
    FD --> A
```

### 部署拓扑

```mermaid
flowchart TB
    HOST["宿主机"]
    subgraph COMPOSE["docker compose"]
        PG[("postgres<br/>命名卷 pgdata")]
        ARTEX["artex 容器<br/>Go 单二进制 + 内嵌前端<br/>8787 Web/API · 8788 流量代理"]
        CVE["cve-mcp 容器<br/>reartex-cve-mcp sidecar<br/>命名卷 cvedata"]
    end
    HOST --> COMPOSE
    ARTEX -->|"运行期：受限角色 artex_app"| PG
    ARTEX -->|"启动迁移：管理连接"| PG
    ARTEX -->|"Streamable HTTP MCP"| CVE
    ARTEX --> SECRETS["secrets/（0600 · 只读挂载）<br/>pg_dsn · pg_dsn_admin · jwt.key · LLM key"]
    ARTEX --> DATA["data/：SQLite · 流量 blob · 工作目录"]
```

### 数据面与备份

```mermaid
flowchart TB
    BK["scripts/backup.sh"] --> DUMP["PostgreSQL 全量转储"]
    BK --> TAR["data/ 打包（排除 logs）"]
    BK --> HEAD["审计链头"]
    DUMP --> OUT["备份集（含平台主密钥文件）"]
    TAR --> OUT
    HEAD --> OUT
    NOTE["三者必须同批恢复：链头与库不一致会破坏审计连续性"] -.-> OUT
```

### 发布与验证流水线

```mermaid
flowchart LR
    TAG["推送 tag v*"] --> CI["ci.yml：go-test · frontend · secret-scan · readme-version · rsi-guard"]
    CI --> FE["前端静态导出"]
    FE --> BIN["五平台交叉编译 + zip + SHA256SUMS + SBOM"]
    BIN --> REL["GitHub Release + 构建来源证明"]
    BIN --> IMG["GHCR 镜像"]
    IMG --> SMOKE["发布后冒烟：启动 · 二进制版本 · 环境块洁净 · ptrace 能力"]
```

---

## agent 测评器与外置记忆库（测试阶段）

**agent 测评器（veto-eval）与外置记忆库（amber-memory）仍在测试阶段，后续会各自单独建库放到 GitHub 上。**

自 `v0.18.12` 起，这两个外置组件不再随本仓分发：冻结黄金定义集（`evals/`）、评测器源码（`veto-eval/`）、
基线采集脚本（`eval/`）、记忆库源码（`amber-memory/`）以及只服务于冻结黄金集的发布门工具（`cmd/veto-gate`）均已移出。

```mermaid
flowchart LR
    subgraph REARTEX["reArtex（本仓）"]
        EXPORT["任务终态自动导出<br/>reartex_pentest_v1 → data/veto/"]
        CLIENT["HTTP 客户端<br/>server/amber_client.go · server/veto_client.go"]
        VISIBLE["只读可见面<br/>/api/self-evolve/*"]
        LEDGER["veto_runs 台账<br/>trusted_record 跨语言签名原语"]
        CONTRACT["internal/evolution<br/>合同面（纯类型与门禁）"]
    end

    subgraph EXT["外置组件（测试阶段 · 后续单独建库）"]
        VETO["agent 测评器 veto-eval<br/>评分 · 基线对比 · pass^k"]
        AMBER["外置记忆库 amber-memory<br/>正式记忆 · 隔离区 · 语义检索"]
    end

    EXPORT --> VETO
    CLIENT --> VETO
    CLIENT --> AMBER
    VISIBLE --> CLIENT
    VETO --> LEDGER
    CONTRACT -.->|"合同"| VETO
```

**本仓保留**（对接外置服务的集成面，不是外置组件本身）：

- `server/amber_client.go`、`server/veto_client.go`：两个外置服务的 HTTP 客户端；
- `/api/self-evolve/*`：自进化面板的只读可见面（记忆浏览、隔离区、语义检索、导出清单）；
- `veto_runs` 台账与 `trusted_record` 跨语言签名原语（测试向量随本包 `server/testdata/` 自持）；
- `internal/evolution`：演进合同面（纯类型与门禁，零目录 IO）。

**未部署外置组件时的行为**：Amber 开关默认关闭，相关接口返回 `409` 并说明原因；任务终态的 `reartex_pentest_v1` 导出照常落到 `data/veto/`，不依赖外置服务。

---

## 技术栈

| 层 | 技术 |
| --- | --- |
| 后端 | Go 1.26+ |
| Agent SDK | `norma`（随仓库维护于 `third_party/norma/`） |
| 前端 | Next.js、React、TypeScript |
| 主数据库 | PostgreSQL |
| 流量与本地状态 | SQLite、Blob 文件 |
| 实时通信 | HTTP API、SSE |
| 工具扩展 | Skills、MCP、Playwright |
| 部署 | Docker Compose、单二进制 |
| 发布 | GitHub Actions、GHCR、SBOM、Build Provenance |

---

## 快速开始

### Docker Compose 部署（推荐）

适合希望快速获得完整运行环境的用户。Docker 镜像包含 Go 单二进制、内嵌前端和常用测试工具；PostgreSQL 作为独立服务运行。

#### 1. 获取代码并配置环境

```bash
git clone https://github.com/wufufu770/reArtex.git
cd reArtex

cp .env.example .env
```

编辑 `.env`，至少设置一个足够强的数据库密码：

```dotenv
# 版本建议跟仓库根目录 VERSION 文件一致（发版时由 CI 的 scripts/verify-readme-version.sh 校验）；
# 或见 Releases 页最新 tag。建议固定版本，不要用可变的 latest——出问题没法确定跑的是哪一版。
ARTEX_TAG=v0.18.375

POSTGRES_USER=artex
POSTGRES_PASSWORD=请替换为强随机密码
POSTGRES_DB=artex

# 可选：也可以在首次登录后从 Web UI 配置 LLM
ANTHROPIC_API_KEY=
OPENAI_API_KEY=
ARTEX_LLM_PROVIDER=
ARTEX_LLM_MODEL=
ARTEX_LLM_BASE_URL=
ARTEX_LLM_PROXY=
```

自 0.18.10 起 compose **不再给 `ARTEX_TAG` 默认值**：不设或留空会直接报错——registry 上的
`latest` 与仓库 `VERSION` 可能脱节，默认它等于静默部署旧二进制。
确需跟随最新镜像可显式设 `latest`；正式或长期环境建议固定到明确版本。

#### 1.1 生成容器启动所需的 secret 文件

```bash
./init-llm-key-secret.sh   # LLM API Key → secrets/anthropic_api_key、secrets/openai_api_key（可为空文件）
./init-jwt-key.sh          # JWT 签名密钥 → secrets/jwt.key（0600，幂等，只生成一次）
```

- **LLM 凭据走 secret 文件，不走环境变量**：进程环境块是内核保存的 exec 期副本，
  `os.Unsetenv` 抹不掉它，同 UID 的 agent 子进程一条 `cat /proc/*/environ` 就能读走。
  基础 compose 因此默认开启 `ARTEX_REQUIRE_ENV_SCRUB=1`——环境块里再出现非空平台
  秘密就拒绝启动。确需用环境变量传参的部署可在 override 里显式设 `0`。
  两个文件都留空是合法形态：之后在 Web UI 里配 LLM 即可。
- secret 文件必须**只读挂载**（compose `secrets:` 即如此）：应用读入后会尝试抹掉
  磁盘副本，挂成可写 bind mount 会被真的删掉，第二次启动就只剩「读取失败」日志。
- **jwt.key 必须挂在容器内的原路径 `/app/jwt.key`**：平台秘密清单按真实路径写死在这一条上，
  换目录会让 agent 的文件工具重新读得到它。把宿主机生成的文件挂上去，是为了容器重建
  （换版本、`--force-recreate`）后**登录态不失效**；不挂的话每次重建都会生成新密钥、
  所有端掉线。源文件必须先存在：不存在时 Docker 会建一个目录挂进来，容器会启动失败并
  明确提示先跑 `./init-jwt-key.sh`。

#### 2. 启动 PostgreSQL

```bash
docker compose up -d postgres
```

等待 PostgreSQL 健康检查通过：

```bash
docker compose ps
```

#### 3. 初始化数据库 schema 与最小权限账号

当前 Docker Compose 部署使用受限的运行期数据库角色。首次部署需要运行仓库提供的 bootstrap 脚本：

```bash
ARTEX_PG_CONTAINER="$(docker compose ps -q postgres)" \
  ./scripts/db-role-bootstrap.sh
```

该脚本会：

1. 应用 PostgreSQL schema；
2. 创建或刷新受限运行角色（默认 `artex_app`）；
3. 授予业务运行所需的最小权限；
4. 生成运行期数据库 secret `secrets/pg_dsn`；
5. 生成启动迁移使用的管理 secret `secrets/pg_dsn_admin`。

secret 文件权限为 `0600`，不要提交到 Git，也不要将文件内容粘贴到 Issue 或聊天中。

> 如果你修改了数据库超级用户密码、重建了 PostgreSQL 数据卷或切换数据库实例，需要重新运行 bootstrap 脚本，使 secret 与当前数据库凭据一致。

#### 4. 启动 reArtex

```bash
docker compose up -d artex
```

查看状态与日志：

```bash
docker compose ps
docker compose logs -f artex
```

浏览器打开：

```text
http://localhost:8787
```

默认端口：

| 端口 | 用途 | 默认绑定 |
| --- | --- | --- |
| `8787` | Web UI 与 API | `0.0.0.0` |
| `8788` | HTTP 流量录制代理 | `127.0.0.1` |

### 预编译版本

从 [GitHub Releases](https://github.com/wufufu770/reArtex/releases) 下载对应平台的 zip 包。

当前发布工作流提供：

- Linux amd64
- Linux arm64
- macOS amd64
- macOS arm64
- Windows amd64

解压后包含可执行文件、启动脚本、Skills 和配置示例。

1. 准备 PostgreSQL 数据库。
2. 将 `config.example.json` 复制为 `config.json`，填写数据库连接信息。
3. 根据需要设置 LLM 环境变量，或在 UI 中配置 LLM。
4. 使用启动脚本运行：

Linux / macOS：

```bash
chmod +x start.sh
./start.sh
```

Windows：

```bat
start.bat
```

建议通过 `start.sh` / `start.bat` 启动，而不是直接运行 `artex`。启动脚本负责信号转发、异常退出后的退避重启，以及应用更新/回滚所需的重新拉起流程。

### 从源码构建

#### 环境要求

- Go 1.26 或更高版本
- Node.js 20 或更高版本与 npm
- PostgreSQL（或兼容版本）
- `rsync`（使用仓库 `build.sh` 构建前端资源时需要）
- Linux / macOS 开发环境；Windows 可通过 WSL 等兼容环境构建

#### 构建当前平台

```bash
git clone https://github.com/wufufu770/reArtex.git
cd reArtex

./build.sh
```

`build.sh` 会构建前端静态产物、同步到 `server/webui/dist`，再编译内嵌前端的 Go 二进制。默认产物位于 `dist/` 下的对应平台目录。

#### 构建发布包

```bash
./build.sh --release
```

该模式会构建支持的 Linux、macOS 和 Windows 目标，并生成 zip 发布包。可通过 `ARTEX_TARGETS` 覆盖目标列表；UPX 压缩为可选项，正式发布默认优先考虑二进制兼容性。

#### 手动构建（可选）

```bash
cd web
npm ci
npm run build:static
cd ..

mkdir -p server/webui/dist
rsync -a --delete web/out/ server/webui/dist/

CGO_ENABLED=0 go build \
  -tags embedui \
  -trimpath \
  -o artex \
  ./cmd/artex

./start.sh
```

---

## 首次使用

1. 启动服务后访问 `http://localhost:8787`。
2. 首次进入 `/setup`，按页面提示设置管理员口令。
3. 登录后进入 **LLM 配置**，添加至少一个可用模型配置并执行连通性测试。
4. 创建企业或录入测试资产范围。
5. 创建任务，明确填写授权目标、允许的操作和禁止的操作。
6. 在任务页面跟踪执行过程、Agent 会话、资产、发现和流量记录。
7. 对重要发现使用复测流程确认当前状态，并保留证据。

### 典型工作流

```mermaid
flowchart TD
    A["明确授权范围"] --> B["创建任务 / 关联企业资产"]
    B --> C["Main Agent 理解需求与任务态势"]
    C --> D["Planner 生成执行意图"]
    D --> E["Worker 在范围与工具审查约束下执行"]
    E --> F["资产、事实、发现、流量与证据写回"]
    F --> G["继续规划 / 人工纠偏 / 深入验证"]
    G --> D
    G --> H["漏洞复测与结果整理"]
```

---

## 配置说明

### 配置来源

数据库连接配置优先级：

1. 环境变量 `ARTEX_PG_DSN`
2. `config.json` 中的 `database`

配置文件路径可通过 `ARTEX_CONFIG` 指定。

Skills 目录优先级：

1. 环境变量 `ARTEX_SKILL_DIR`
2. `config.json` 中的 `skill_dir`
3. 默认使用可执行文件同级的 `skills/`

LLM 配置既可以由环境变量提供初始值，也可以在 Web UI 的 **LLM 配置** 页面维护。

### 常用环境变量

| 变量 | 用途 |
| --- | --- |
| `ARTEX_CONFIG` | 指定配置文件路径 |
| `ARTEX_PG_DSN` | PostgreSQL 连接串，优先于 `config.json` |
| `ARTEX_SKILL_DIR` | Skills 根目录 |
| `ANTHROPIC_API_KEY` | Anthropic API Key（明文环境变量；容器部署请改用下一行） |
| `OPENAI_API_KEY` | OpenAI API Key（同上） |
| `ANTHROPIC_API_KEY_FILE` | Anthropic API Key 文件路径，优先于环境变量；读入即尝试抹除磁盘副本 |
| `OPENAI_API_KEY_FILE` | OpenAI API Key 文件路径，同上 |
| `ARTEX_REQUIRE_ENV_SCRUB` | 设为 `1` 时，进程环境块里仍有非空平台秘密则拒绝启动（基础 compose 默认开启） |
| `ARTEX_KEY_DIR` | JWT 签名密钥所在目录（默认与可执行文件同级；容器内即镜像层，不持久） |
| `ARTEX_MASTER_KEY_FILE` | 平台主密钥文件路径（库内敏感列加密 + 审计链 HMAC 派生）；必须在数据目录之外，且与备份成对 |
| `ARTEX_LLM_PROVIDER` | 默认 LLM Provider |
| `ARTEX_LLM_MODEL` | 默认模型名称 |
| `ARTEX_LLM_BASE_URL` | 自定义 LLM API Base URL |
| `ARTEX_LLM_PROXY` | LLM 出站代理 |

Docker Compose 还使用 `POSTGRES_USER`、`POSTGRES_PASSWORD`、`POSTGRES_DB` 和 `ARTEX_TAG` 等部署变量，完整默认值见 `.env.example`。

### LLM 配置建议

- 第一次使用时，先在 UI 中完成单个模型的连接测试，再配置任务级配置链或全局 Pool。
- 不同模型对 thinking、reasoning effort、流式输出和最大输出 Token 字段的支持不同，应使用与模型能力匹配的 profile。
- 建议为关键任务配置备用模型，并确认备用模型也通过真实回复测试。
- API Key 应使用环境变量或应用内的安全配置入口，不要写入公开仓库、日志或截图。

---

## 运行与维护

### 查看服务状态

```bash
docker compose ps
docker compose logs -f artex
docker compose logs -f postgres
```

### 更新 Docker 部署

```bash
git pull
docker compose pull artex
docker compose up -d artex
```

如果更新涉及数据库角色、凭据或数据库卷重建，应按变更说明重新运行：

```bash
ARTEX_PG_CONTAINER="$(docker compose ps -q postgres)" \
  ./scripts/db-role-bootstrap.sh
```

数据库 schema 迁移由应用启动流程处理；更新前仍建议先备份。

### 数据与备份

Docker Compose 默认持久化：

- PostgreSQL 命名卷：`pgdata`
- CVE 情报 sidecar 命名卷：`cvedata`
- 项目本地数据目录：`./data`
- Skills 目录：`./skills`
- 数据库 secret：`./secrets/`

不要只备份 PostgreSQL 而忽略 `data/`。本地 SQLite、流量 blob、JWT 密钥和工作目录等数据也可能影响实例恢复。仓库提供 `scripts/backup.sh`，建议结合实际部署配置定期备份，并将备份保存到独立介质。

### 反向代理与 SSE

如果通过 Nginx 等反向代理访问：

- 对外优先只暴露 HTTPS 入口；
- 不要将内部流量代理端口 `8788` 暴露到公网；
- SSE 路径需关闭代理缓冲，例如 `proxy_buffering off;`；
- 为长时间运行的请求设置足够的读取超时；
- 根据部署网络配置限制 `8787` 的直接访问。

SSE 被代理缓冲时，浏览器可能能够建立连接，却无法实时收到任务事件。

### 常见问题排查

**页面能打开，但没有 LLM 回复**

- 检查 LLM 配置是否通过真实回复测试；
- 检查模型 ID、Base URL、API Key 和代理配置；
- 查看任务活动流及后端日志中的错误分类；
- 检查当前配置链是否全部耗尽。

**Docker 容器无法启动或数据库认证失败**

- 检查 `.env` 与 PostgreSQL 初始化时使用的密码是否一致；
- 检查 `secrets/pg_dsn` 和 `secrets/pg_dsn_admin` 是否存在；
- 修改数据库口令或重建数据库卷后，重新执行 `scripts/db-role-bootstrap.sh`；
- 使用 `docker compose logs -f postgres artex` 查看启动日志。

**任务事件不实时刷新**

- 检查反向代理是否关闭 SSE 缓冲；
- 检查读取超时是否足够长；
- 绕过代理直接访问内网 `8787`，确认问题是否来自代理层。

**浏览器工具首次启动失败**

- 检查 Playwright MCP、CLI 和 Chromium 是否正确安装；
- Docker 环境优先使用项目发布的镜像，避免镜像外部的 Node / Playwright 版本不一致。

---

## 目录结构

仓库主要目录如下（以实际分支内容为准）：

```text
reArtex/
├── agent/                 # Agent 角色、提示词、工具与执行逻辑
├── annotate/              # 红框标注解析（行号区间 / 子串 / JSON 路径）
├── attachment/            # 附件自动转图流水线
├── cmd/artex/             # Go 程序入口
├── config/                # 配置相关代码
├── cveintel/              # reartex-cve-mcp sidecar 的只读客户端
├── db/                    # PostgreSQL schema 与权限 SQL
├── device/                # 设备桥接驱动（命令白名单与参数校验）
├── docs/                  # 项目文档
├── email-intake/          # 邮件接入组件（独立 Python 服务）
├── enrich/                # DNS / HTTP 等资产补全
├── events/                # outbox 事件派发控制面
├── evidence/              # 证据管理
├── feishu-bridge/         # 飞书接入组件（独立 Python 服务）
├── guard/                 # 工具安全控制
├── intercept/             # 命令拦截与审批
├── internal/              # 内部共享模块（策略、演进合同、守卫等）
├── llmpool/               # LLM 配置池
├── llmrec/                # LLM 调用记录
├── llmregistry/           # 模型元数据推断
├── mcphttp/               # MCP HTTP 接入
├── miniprogram/           # 微信小程序 wxapkg 解包面
├── netguard/              # 网络范围控制
├── notify/                # 通知渠道
├── patches/               # third_party/norma 的随仓补丁
├── pathguard/             # 文件路径控制
├── peaksearch/            # 尖峰探索检索链
├── reartex-cve-mcp/       # CVE 情报 sidecar（独立 Go module 与容器）
├── renderpipeline/        # 标注入库管线
├── renderstore/           # 渲染图内容寻址存取
├── report/                # 报告能力
├── scripts/               # 数据库角色、备份等运维脚本
├── selfupdate/            # 更新与回滚
├── server/                # HTTP API、SSE 与服务管理
├── sidequestion/          # 主 Agent 检查点捕获
├── skills/                # Skills
├── third_party/norma/     # 随仓库维护的 norma 依赖
├── traffic/               # 流量录制与检索
├── web/                   # Next.js 前端
├── wechat-ilink/          # 微信接入组件（独立 Python 服务）
├── Dockerfile
├── docker-compose.yml
├── CHANGELOG.md
├── RELEASE_NOTES.md
├── VERSION
└── README.md
```

---

## 近期加固

以下为 `v0.18.8` – `v0.18.37` 的主要变更，完整记录见 `CHANGELOG.md`。

| 版本 | 变更 |
| --- | --- |
| `0.18.8` | 租约心跳只对「租约不在手上」停手：瞬时错误不再误杀在飞意图 |
| `0.18.9` | 状态结算 CAS 增加 `claimed_by` 归属校验：意图易主后旧 Worker 不再改写新主人的意图 |
| `0.18.10` | compose 镜像 tag 不再默认 `latest`（不给默认值）；`verify-secret-env.sh` 改三态（读不到不再打 OK） |
| `0.18.11` | 仓库瘦身：删除截图、specs 与过时文档，跟踪文件 2188 → 2153 |
| `0.18.12` | agent 测评器与外置记忆库拆出本仓；黄金集 Go 面与 CI 发布门一并移除，跟踪文件 2153 → 2082 |
| `0.18.13` | README 按当前版本重写：补全结构图、目录结构与外置组件边界说明 |
| `0.18.14` | 发布冒烟的环境块洁净性门改用 `docker exec --privileged`（普通 exec 读不到应用进程自身的 environ，门恒 UNVERIFIED） |
| `0.18.15` | Tier-0 例外登记补录（0.18.4 pathguard、0.18.5 intercept/guard），作者显式确认后随本次推送公开 |
| `0.18.16` | RELEASE_NOTES 更新为本轮发布说明（变更点 + 验证口径），并订正已移出的黄金集发布门表述 |
| `0.18.17` | 修发布工作流：release job 去掉对已删除 golden-gate job 的 needs 引用（否则工作流整体校验失败） |
| `0.18.18` | 刷新实施基线与差异清单 + 三套卡号映射表（`docs/实施基线-v0.18.18.md`，只读盘点，无代码变更） |
| `0.18.19` | 按当前代码刷新安全不变量清单（`docs/安全不变量清单.md`，I1–I12 状态 + 实现入口 + 测试入口；纯文档，无代码变更） |
| `0.18.20` | 跨文档安全口径校正（`docs/SoD链覆盖边界.md` 按代码实核校正 16 处 + 补登链内旁路机制；`docs/安全不变量清单.md` §4 追加已确认新卡 AUTO-55；纯文档，无代码变更） |
| `0.18.21` | 任务授权范围版本（`db/schema_task_scope_version.sql`：行级触发器覆盖 `task_scope` 增/删/改与外键级联删除；新增 `db.ScopeVersionOf` 读取接口；既有 `ScopeVersionForTask` 水位语义不变） |
| `0.18.22` | 删除审批生产装配接线（`server/assembly.go` 装配 ActionGate 时传 `TaskOf`，任务身份取宿主既有运行上下文 `agent.RunInfo`；生产环境删除工具调用可建出 pending 审批单，缺任务身份仍 fail-closed） |
| `0.18.23` | 删除审批生命周期补全——过期真正生效（`db.ApproveDelete` 改为带 `expires_at > now()` 条件的原子更新，过期单批准不成立；`ExpireDeleteApprovals` 接成 `server.RunDeleteApprovalSweeper` 定时扫描，把无人操作的过期 pending 翻成 `expired`；过期与拒绝分开通知 Agent 与 UI） |
| `0.18.24` | 回放凭证请求级化 + 消费侧全绑定（`BeginActionGateReplay` 改为把一次性凭证注入本次请求的 ctx，取代进程级单槽——别的请求既消费不了也清不掉它；`ConsumeDeleteApproval` 改为单条原子条件更新，`task_id` / `tool_name` / `session_id` / `target_refs` / `action_digest` 全部精确匹配才核销，并发核销只有一方成功） |
| `0.18.25` | 回放凭证落库（`db/schema_delete_approval_credentials.sql`：原始入参以 AES-256-GCM 短期密文落独立子表，AAD 绑定 `approval_id`、TTL 不晚于审批；`consumed` / `denied` / `expired` 翻面时同语句销毁密文且不可恢复；主密钥不可用不降级明文，建单照常、读取 fail-closed） |
| `0.18.26` | 回放重新执行完整安全校验（回放不再短路：先重跑闸核 scope 校验与动作识别、再单条语句原子核销，前置检查失败不消耗凭证；审批单绑定 `scope_version`，核销语句内比对当前任务范围版本——范围变更即旧审批失效、要求重新审批；目标引用投影由接线层收口进闸核） |
| `0.18.27` | 删除审批状态机扩到八值（补 `queued` / `executing` / `failed`，独立幂等 DDL 扩状态 CHECK，换约束前先校验存量数据）+ 批准与执行分离：批准 API 只做「登记批准 + 入队 + 落审计 + 通知已批准待执行」，不在 HTTP handler 里执行任何工具；HTTP 重试幂等（重复批准不重复入队、不产生第二次执行机会）；非法状态转移一律被拒且不改台账 |
| `0.18.28` | 宿主回放执行器骨架 + 合同：新增 `db.ClaimDeleteApprovalForExecution`（`queued` 且未过期 → `executing` 的专用原子认领，通用转移入口不提供该边）；核销前置状态由 `approved` 改为 `executing`（未经执行器认领的单无法核销，全绑定 + `scope_version` + 未过期条件不放宽）；新增 `server/delete_approval_executor.go`（认领 → 读回放凭证 → 注入请求级凭证 → 调用 invoker 接缝 → 按台账落账：只有被闸门翻成 `consumed` 才算成功，否则 `failed` + 审计 `execution_unverified`）；滞留处置（`queued` 到期 → `expired`、`executing` 到期 → `failed`，到期前不自动处置）；**未造 invoker、未造旁路、未接生产启动接线**（宿主调用入口登记为 `AUTO-58`） |
| `0.18.29` | 删除审批展示口径与值级脱敏对齐：台账 `action_payload` 补**值级脱敏**（私钥块 / URL 内嵌口令 / JWT / Bearer / 命令行内联 `--password=` / 环境变量形 `TOKEN=` / 已知凭据前缀 / 高熵串；整段替换为统一标记 `[REDACTED]` 且不可逆，不再落库、不再进 API 响应；既有键名脱敏不回归，`action_digest` 仍按原始入参计算、不受脱敏影响）；前端按八值状态显示**真实执行状态**（`approved` / `queued` / `executing` 都不显示为已执行，只有 `consumed` 代表闸门核销放行过这一次），参数区常驻标注「脱敏视图，授权以 digest 为准」并展示完整 digest，未兑现的「一次执行将被放行」文案改写为「批准 ≠ 执行」 |
| `0.18.30` | 宿主工具调用入口（`AUTO-58`）**调查 + 合同 + 登记，未接线**：实核路 A（走 `harness` 真链）不可行——`execOne` 是未导出类型 `loop` 的方法、唯一调用点消费**模型产出的 tool_use 块**，`Query` 每轮先发模型请求，**不存在「不产生模型轮次的单次工具执行」形态**，而 `third_party/norma/` 是 Tier-0 硬锁目录不能导出；路 B（用已导出构件复现）缺三样**链本身要读**的运行面身份——角色边界副闸读 `AgentKey`、PathGuard 读 `WorkingDir`、SoD 执行器读 `RunInfo.IntentID`（`IntentID<=0` ⇒ 不受管 ⇒ 直连内层工具、不索要凭证），而台账与回放凭证都没有这三列；且闸核目标引用取**原始 argv 字符串**，换工作目录会让同一条审批删掉另一个文件而全绑定仍然匹配 ⇒ **不造 invoker、不造任何旁路、不接生产启动接线**，生产行为不变（仍拒绝认领、不触库、不消耗审批、不刷通知）；invoker 合同（运行面必须项 + fail-closed 清单 + 等价性证明方式）、候选方案与风险、后续卡清单写进 `docs/安全不变量清单.md` §4 |
| `0.18.31` | 合并闸人工 ask 超时去硬编码（`SD-1`）：`server/merged_gate_wiring.go` 的 `elevateAsk` 不再写死 300s/deny，改为走统一 ask 超时解析器（`server/intercept.go` 新增纯函数 `resolveAskTimeout` + 读 settings 的壳），默认 **60s/deny**；优先级 显式意图 > 分来源设置（`intercept_ask_timeout_*.<source>`）> 全局设置 > 代码默认；钳制 `clamp(secs,10,900)`、不可解析或 ≤0 ⇒ 60、动作白名单 `deny\|allow` 非法值 ⇒ deny；`allow` 需一次性确认标记 `intercept_ask_timeout_allow_confirmed=1`，未确认按 deny 执行并 WARN 一次（形态同 `confirm_fail_open`）。判官默认、数据迁移、auditor 重试、低风险放行、`decision_source` 推导均未改（属 `SD-2`/`SD-5`/`SD-6`/`SD-7`） |
| `0.18.32` | 判官 ask 超时默认 300→60 + 存量迁移（`SD-2`）：`intercept/intercept.go` 的 `defaultJudgeAskTimeoutSecs` 300→**60**（动作仍 deny）；`server/intercept.go` 的 `askRuleDefaultTimeoutSeconds` 不再自称一个 300 的漂移值，改为引用统一常量 `askDefaultTimeoutSeconds`（60）——DDL 默认、运行时兜底、判官默认、写入面默认终于同值；启动期一次性迁移把存量 `intercept_rules`（`action='ask' AND timeout_seconds=300 AND timeout_action='deny'`）与 `settings.llm_judge_ask_timeout_seconds=300` 改写为 60，两个守卫键 `done:<rows>` 保证重复启动不再改写（`db/ask_timeout_migration.go`，含只读预检 SQL 与回滚 SQL）。已知歧义：300 与旧默认同形、无法区分平台写入与管理员特意设置，本卡按旧默认处理 |
| `0.18.33` | 审批载荷规整（`SD-3`，消除「秒拒」）：合并闸交给审批层的**截断脱敏预览**此前被当成原始 JSON 直接写进 `intercept_pending.tool_input`（JSONB）——`RedactPreview` 按**字节**截断后不保证 JSON 合法，非法 JSON 的 INSERT 硬失败（`22P02`），`HandleAsk` 静默 `return false` ⇒ 长载荷的每次 ask 都表现为**瞬时拒绝**且待审行与审计行同时缺失。两层落地：①**源头**（`server/merged_gate_wiring.go`，Tier-0，A-16）新增 `mergedGateAskPayload`——预览为空落 `{}`、本身合法 JSON **原样透传**、否则包成 `{"_preview","_preview_len","_preview_limit","_truncated","_redacted","_source":"merged_gate"}` 信封（`json.Marshal` 保证合法，只含脱敏后文本，不含原始载荷）；②**入库兜底**（`db/intercept.go`）`CreateInterceptPending` / `CreateDecidedIntercept` 共用 `jsonSafeInput`——空 ⇒ `{}`、合法 JSON ⇒ 原样、非法 JSON / 非法 UTF-8 ⇒ 只落 `{"_invalid_json","_sha256","_len"}` 摘要（**绝不落原文片段**）。未改脱敏规则、`PayloadPreviewMaxBytes`、`internal/sod` 与 `intercept/` 下任何文件，写库失败的可观测性属 `SD-4` |
| `0.18.34` | 审批写库失败不再静默（`SD-4`）：`HandleAsk` 在 `CreateInterceptPending` 失败时不再只 `return false`——①进程级计数 `AskPersistFailures()`（atomic 计数；`DecidedPersistFailures()` 计 `Log` 的同类失败）②`[intercept][error]` 日志含工具名 / `rule_id` / 规则名 / 来源 / `input_digest` / 单行限长错误（**不含原始入参、不含秘密**）③审计事件 `ask_persist_failed` 经既有 `appendAuditEvent` 链路进 `audit_events` 哈希链（成功路径的 `ask` 事件在 INSERT **之后**才写，失败时不在失败分支单补就完全无痕）。**判决语义零变化**：写不进库仍 `return false`（未批准 ⇒ deny），不重试、不放行；`Log` 仍是 best-effort（不改工具调用结果）。未改 SD-1/SD-2/SD-3 任何逻辑、`decision_source` 与审计 marker（SD-7）、任何 UI、现役库 |
| `0.18.35` | auditor 失败有界重试（`SD-5`）：审计裁决此前「一次抖动 = 一次拒绝」——一次模型调用失败即 `recordAuditorFailure` 并返回 error，链侧 `auditorFallback` 默认转人工 ask；且 `tool_uses` 缺失、JSON 解析失败、verdict 非法三类**完全不 log、不记账**。改动（`server/auditor_gate.go`，Tier-0，A-16）：①**有界重试**——最大 2 次（首发 + 1），单次上限仍 90s，外层总预算 **120s**（第二次只能用剩余额度，不再「90s × 2 = 180s」累加），退避 **600ms + 0~300ms 抖动**（6 路并发槽同时重试时错开撞网关），**只有快速失败（首败耗时 < 20s）才重试**（慢失败重试等于把 90s 变 180s）；②**失败分类**——流式失败/网关错误/超时、`tool_uses != 1`、JSON 解析失败 ⇒ 可重试；provider 不可用、verdict 非法、等槽时调用方取消、调用方已取消/超时 ⇒ 立即返回不浪费预算；③**观测补齐**——每次尝试（含失败）都落 `llm_records`，`raw_response` 补 `kind`/`attempt`/`attempts`，此前三类静默分支统一走 `log` + 记账。**判决语义零变化**：失败仍返回 error（默认转人工 ask）、缓存仍只在成功时写入、verdict 与链侧 `auditorFallback` 均未改；不把失败改成放行（低风险放行属 `SD-6`） |
| `0.18.36` | auditor 失败后的确定性低风险放行（`SD-6`，**默认关**）：合并闸对「未命中任何种类」的调用在 auditor 失败时只有一条兜底（ask，等人；未批即拒）⇒ 模型故障窗口里每个良性动作先白等一个 ask 超时。改动（`internal/sod/mergedgate.go`，Tier-0，A-16）：①**唯一生效出口** `auditorFallback` 且**只对 `cat == nil`**（未命中种类）——命中种类的调用继续听管理员写的 `sod_categories.fallback`，本档不替管理员改主意；越界出网 `outOfScopeRoute` / 授权面收紧 `engagementElevate` / 种类配额超限 `categoryCapOK` 三个出口**一律不放行**，且本卡未动它们。②**七条确定性低风险判据**（全部既有字段、零新增模型判断）：未命中种类 / 非对目标写（`TargetWrite`）/ 非爆破（`BruteForce`）/ 无任务目录外路径（`OutsidePaths`）/ 种类 ∈ {benign, local_safe}（**明确排除 `intel_source`**：情报源白名单证明的是「读的对象合规」，不是「载荷里没有外传」——查询串可携带数据）/ 不触宿主敏感面（`sodpolicy.SensitiveHit`）/ 闸门在（`deps.Gate != nil`）。③**放行 ≠ 跳过检查**：`kind="gate"` + `ScopePassReason="fallback_pass_lowrisk"`，随后 `enforceGate` **照跑闸门五道检查**（scope 按构造通过；熔断 / 额度 / tier2 / anomaly 仍执行）——它跳过的是 LLM 裁决。④**默认关 + 一次性确认**：settings `sod.auditor_fail_action=retry_pass_lowrisk` **且** `sod.auditor_lowrisk_pass_confirmed=1` 才生效（形态照 I7 的 `confirm_fail_open`），未确认时按 `retry_ask` 执行并 WARN 一次；DB 未装配 ⇒ 关。⑤**有界**：每任务最多 **20 次**低风险放行（进程内存计数，`sync.Map` + atomic CAS，超预算回落 `ask`；**已知局限、不进安全承诺**：重启清零、不跨实例）。审计 marker `auditor_fallback=pass_lowrisk`（含 `auditor_fallback_cause`）与 `lowrisk_blocked_by=<判据|budget_exhausted>`；**默认关时不写任何新标记**，审计与 0.18.35 逐字一致。已按用户要求登记进 `docs/安全不变量清单.md` §4（第二条受控 fail-open 路径） |

| `0.18.37` | 配置面与可观测性收口（`SD-7`，**判定语义零变化**）：SD-1/SD-6 把 settings 键接进了判定面，但管理员在 UI 上既看不到也改不了——不知道默认是多少、不知道 `allow` 到底有没有生效、不知道 auditor 第二档是否已确认。落地（`server/intercept.go`，Tier-2）：①**端点不新开路由**（路由表在 `server/server.go`，超出本卡文件预算）：`GET /api/intercept/judge` 的响应追加 `ask_timeout_config` 段（内嵌 `JudgeConfig` 保持既有扁平形状，老 UI 零影响），`PUT` 带该段时只写超时/兜底、**judge 字段一律不碰**（否则「只改超时」的请求会把 `JudgeConfig` 零值写库、静默关掉判官）；鉴权与既有 judge 端点逐字相同（同一条 `requireAuth` 后的路由）。②**读的是生效值**——走与运行时同一套口径（`resolveAskTimeout` + `auditorFailActionView`），返回全局/各来源的生效秒数与动作、`allow` 是否已确认、判官 ask 超时、auditor 生效动作与确认标记，以及代码默认 `60s/deny` 与钳制边界 `[10,900]`；并**如实标注**只有 `merged_gate` 档的设置被运行时读取（规则 ask 吃规则行的 `timeout_seconds`、短路吃短路表、判官吃 `llm_judge_ask_timeout_*`），`settings_applied`/`runtime_source` 两个字段把这件事说清楚——本卡只呈现、不接线（接线会改各通路判定输入）。③**写校验**——`action=allow` 而本次请求无 `allow_confirmed=true` ⇒ 400；`sod.auditor_fail_action=retry_pass_lowrisk` 而无 `lowrisk_pass_confirmed=true` ⇒ 400；未知来源 / 动作不在白名单 / 秒数超出 `[10,900]` ⇒ 400，一律不静默写入；先整份请求验完再落库，写入只走既有 `SetSetting`（无新存储路径、无新凭据面）。④**UI**——`系统 → 命令拦截 → 模型配置` 内新增「审批超时与故障兜底」卡片（同一面板内，不新开页面）：全局档与合并闸档可写，其余三档只读并标「未接线」，`allow` 与低风险放行各有显式确认勾选；文案写明超时默认按「拒绝」处理、低风险放行是新增的自动放行面且默认关；顺带把前端表单初值与 mock 桩里过时的 `ask_timeout_seconds: 300` 改回 60。**三类结案区分**：`intercept_pending.status` 的 `timeout`/`denied`（审批记录页已分别标注「已超时」「已拒绝」）与审计事件 `ask_persist_failed` 已能区分「超时按动作结案」「人工拒绝」「审批入库失败」，本卡只做只读核对、**不新增字段**。**未改**：默认仍 60s/deny，`resolveAskTimeout` 的优先级/钳制/非法值落默认/未确认 allow 降级 deny 一字未动，`elevateAsk` 签名与 `ChainDeps.ElevateAsk` 未动，`/api/metrics` 计数未接（另一张卡）、白名单写端点与配置总览页未做（C-01..C-11）、审批历史分页未做。未碰任何 Tier-0 文件（`rsi_guard --staged --enforce --tier 2` 不带 `--allow-tier0` 通过） |

---

## 后续演进方向

以下是项目架构路线，不应与 `v0.18.37` 已实现功能混为一谈。具体进度以代码、版本号和后续 Release 为准。

### AUTO + Single-Agent

- 由 AUTO 根据任务目标、范围、风险、复杂度和实时执行反馈，自动判定任务难度与执行深度。
- 逐步将单一主 Agent 作为默认执行主体，统一理解、规划、工具执行、验证和汇报。
- 只有复杂任务才按需调用少量 Specialist，避免简单任务也承担多 Agent 协调成本。
- 在授权范围内减少无必要的人为干预，同时保留关键安全闸门。

### 删除动作人工确认

- 对真实资源删除、不可逆数据清理和破坏性操作保留明确的人工确认。
- 将「编辑代码或文本时移除一段内容」与「删除业务资源或系统数据」区分处理。
- 优先使用停用、归档和弃用，避免不必要的不可逆删除。

### CRSI：持续递归自我改进

- 从固定规则驱动的旧 RSI 方向转向 CRSI（Continual Recursive Self-Improvement）。
- 引入 SIM（Self-Improvement Memory），持续记录 Harness 问题、根因、修改理由、预测结果、实测结果和适用环境。
- 让 Proposer、Evaluator 和 Selector 基于历史证据提出、验证和选择改进，而不是只保留一次成功的修改。
- 通过候选隔离、动态回归、模型迁移评测、隐藏测试、Canary 和自动回滚控制演进风险。
- CRSI 的优化对象是 Agent Harness 与执行系统，不等同于自动训练或修改底层模型权重。

### 外置组件独立建库

- agent 测评器与外置记忆库在测试阶段稳定后各自单独建库，并回到各自的发布与验证链路。

**在相关代码和测试真正合并前，不要把 AUTO、Single-Agent 或 CRSI 描述成当前版本已经具备的功能。**

---

## 安全使用边界

reArtex 面向安全研究、授权测试和隔离环境中的验证工作。使用者必须：

- 只对自己拥有或已获得明确书面授权的资产开展测试；
- 在创建任务前明确配置授权范围、允许操作和禁止操作；
- 对生产系统、真实用户数据和可能造成服务影响的操作进行额外风险评估；
- 不绕过目标方的授权边界，不将工具用于未授权扫描、入侵、数据窃取、破坏或拒绝服务；
- 妥善保护 API Key、数据库凭据、JWT 密钥、流量记录和测试证据；
- 在共享或团队环境中设置最小权限、网络隔离、审计和备份。

**工具具有自动化执行能力，不代表使用者获得了对目标系统的授权。** 所有测试行为都必须遵守适用法律法规、合同和目标方的测试规则。

## 贡献与反馈

欢迎通过 GitHub 提交：

- Bug 与安全边界问题；
- 架构讨论与改进建议；
- 模型兼容性、工具契约和真实测试环境中的复现信息；
- 文档补充与代码改进。

提交问题时，建议附上：

- reArtex 版本或 commit；
- 部署方式与运行环境；
- 使用的 Provider / 模型；
- 相关日志、请求 ID 或最小复现步骤；
- 已脱敏的配置与证据。

请勿在 Issue 或 PR 中提交 API Key、数据库口令、JWT 密钥、真实客户数据或未经授权获取的敏感信息。

## 许可证

本项目采用 [AGPL-3.0](LICENSE)。使用、修改、再分发或提供网络服务时，请阅读并遵守许可证全文。
