# reArtex 安全加固说明（历史与设计决策）

> 本文从原 README 拆出，面向开发者与审阅者。面向用户的安装/使用/更新请看仓库根目录的 [README.md](../README.md)。

---

## 重点改了什么

### 第一批 · 安全边界与失效开放

以下 9 项均已直读源码逐条验证属实（非推测），编号沿用《ARTEX限制强化方案-终版V2》。

| 编号 | 缺陷 | 原行为 | 现行为 |
|---|---|---|---|
| G-01① | 平台工具绕过白名单 | 改平台配置的工具若不在 `intercept_enabled_tools` 名单内，在 `IsToolEnabled` 处直接放行，规则根本轮不到求值 | 短路表插在 `applyIntercept` **最前面**，先于 `IsToolEnabled` |
| G-01③ | stdio MCP 无任何白名单 | 命令任意指定，等价于任意第三方代码执行；包名可抢注、无版本 pin 可供应链翻转 | 拒 17 个包执行器（`npx`/`uvx`/`bunx`/`pnpx`/`pipx`/`dlx`/`docker`/`podman`/`sh`/`bash`/`zsh`/`dash`/`python*`/`perl`/`ruby`/`node`），且命令须 PATH 解析成功 |
| G-02①-a | agent 可读平台自身凭据 | worker 的 Bash 与 server 同 UID，可读 `/app/jwt.key` 与 server 原始环境块（含 `ANTHROPIC_API_KEY`、`ARTEX_PG_DSN`） | 硬拦平台签名密钥、MITM CA 私钥与 `/proc/*/{environ,cmdline,mem}`；控制面凭据读入即从进程环境抹除；DSN 另可走 `ARTEX_PG_DSN_FILE`，读入即清零并删除文件，使进程环境块内不再有秘密 |
| G-03 | 拦截规则可被 JSON 转义绕过 | `Match` 只对原始入参字节做正则，`"r\u0065ad /app/jwt.key"` 匹配不上 `read` | 匹配前 JSON 深解码，raw 与 decoded 双形态都试 |
| G-04④ | 工具表故障时全量放行 | `ListTools` 失败 → 打条日志 → `return tools`，DB 一抖动所有 agent 立刻拿到完整工具面 | 沿用上一份已验证快照；冷启动无快照时降级为 SDK 基础件 8 件，**且直接拒绝创建新 run**（白名单未知时开工等于无边界放行） |
| G-07 | 工作区符号链接可越界 | `wsResolve` 只做词法 `Clean`，注释称"爬不出根"——但那对软链不成立；`saveUpload` 跟随符号链接 | `EvalSymlinks` 复核真实路径 + `O_NOFOLLOW` |
| G-09 | steer 消息无上限 | 纠偏消息直入 worker 上下文且不过闸，队列无界 | 限 2000 字符、队列 cap 10 |
| G-04①② | 模型兜底审批 fail-open | 判官超时、报错或输出不可解析时回落 `allow` —— 让判官失效即可绕过全部规则；ask 类规则默认无超时，审批可无限等待 | 失败/超时一律回落 `deny`；ask 规则强制带超时（默认 60s，到点 `deny`）；前端表单初值与后端默认对齐，避免保存一次就把 `allow` 写回 |
| G-17 | 拦截动作无留痕 | 短路表的 deny 只落内存切片（上限 2000、进程退出即失），且与 DB 规则/模型判定混作一谈 | 短路表 deny 写入 `intercept_pending` 已决行，「审批记录」页与任务拦截列表可查；来源标识区分 `rule` / `model` / `shortcircuit` |

### 第二批 · 凭据治理、审计链、门禁与交付链

| 编号 | 缺陷 | 原行为 | 现行为 |
|---|---|---|---|
| G-02①-a | 平台凭据残留在进程环境块 | `ARTEX_PG_DSN` 与平台 API key 留在 exec 期环境块，同 UID 的 agent 子进程可从 `/proc/<pid>/environ` 读走 | 控制面凭据读入即从进程环境抹除；DSN 另可走 `ARTEX_PG_DSN_FILE`（一次性文件，读入即清零删除）；启动自检读 `/proc/self/environ` 给出明确结论，`ARTEX_REQUIRE_ENV_SCRUB=1` 时残留即拒绝启动 |
| G-17′ | 已决判定无法防篡改 | 短路表 deny 只落内存切片（上限 2000、进程退出即失），与 DB 规则/模型判定混作一谈 | 判定写入 `intercept_pending` 已决行（页面可查），来源标识区分 `rule` / `model` / `shortcircuit`；另加 **digest 链**：每条把上一条的 digest 算进自己的 digest，`VerifyAuditChain` 能报出被改动的位置 |
| 类别五 | 无测试 CI | 发布 workflow 只编译五个平台，测试只能本地跑；仓库现有 lint 基线本身是红的，全量设为门等于永久失败 | `ci.yml`：编译 + vet + **全量测试（真实 Postgres，排除项为零）** + 前端构建 + **lint 棘轮门**（只查相对基线改动的文件）；tag 发布前也须过门 |
| — | 测试套件不可重复 | 各测试包共用一个库，前一个包留下的数据让后一个包的用例随机挂（基线上一次挂 10 个、一次挂 16 个，**测试名都不同**），门只能开成红的 | 每个测试包用**自己派生的库**（`internal/testdb`），互不可见；顺带测试不再往开发库灌数据。`llm_usage` 这类不在 `schema.sql` 里、由应用启动时单独建表的，也一并补上 |
| 类别六 | 交付源 404 / 产物无校验 | 镜像与产物指向原作者命名空间（fork 无权推）；「装进镜像的是不是刚编出来的那个」无人把关 | 交付源全部指向本仓库；镜像构建**必填** `--build-arg ARTEX_BINARY_VERSION`，构建时跑一次装进去的二进制核对版本（旧产物 → **构建失败**）；release 的 docker job **发布后冒烟**，把刚推上去的镜像拉回来真跑一次 |
| 类别四 | norma SDK 上游缺陷 | `go.mod` 锁 v0.4.3，原样传导三个缺陷（流解析丢 input usage、丢 Gemini thought_signature、长任务/大输出边角） | 升至 **v0.4.4**，上游已修并自带回归测试 |
| — | `graph_overview` 不展开公司范围 | 返回的 `coverage.scope` 只有任务自身范围 | 展开 `company_scope` 的 domain/ip/cidr/icp/keyword 规则与 `company_keywords`（取值用 `raw` 原文而非规范化列） |

### 第三批 · W-A 波次（分级审核、路径解析、凭据供给面、密钥加密）

这一批做的是把**已登记的活路径**逐条闭合或如实降级。功能面（执行模型、任务编排、探索引擎、对外 API）仍保持上游原样。

| 编号 | 缺陷 | 原行为 | 现行为 |
|---|---|---|---|
| G-01①′ | 平台工具一律要人工确认 | 7 件平台工具全部 ask —— 连「新建技能文件」这种日常操作也要打断 | **三档**：2 件 `deny`（MCP 注册）、4 件 `ask`（改可执行面 / 改既有行为 / 删证据库）、**1 件显式 allow**（新建技能）。显式 allow 是代码常量**主动判定放行**、仍插在判定最前 → 不重开「平台工具绕白名单」的原洞；allow 档判定也进审计链 |
| G-04①②′ | DB 规则的 ask 类可无限等待 | 种子规则照抄 `timeout_enabled=false` → 审批挂着不回来，人不在时该面永远卡住 | 命中 ask 的规则自动补 **60s 超时且超时即拒**（判官侧「不可用即拒」本就是默认值，第一批表里已成立） |
| G-09④⑥ | 审批无防疲劳机制 | 同一 agent 反复请求审批时，人只能一次次点 —— 疲劳点 allow 等于无限循环 | 计数维度 (agent, 工具, 时间窗)，**仅超阈值才**自动拒绝（默认 5 次 / 600 秒，可热改）；单次或少量请求**完全不受影响**；计数失败不升级（宁可多问一次人，不误拒正常任务）。**0.15.75（A-08）扩大到三档 ask 来源**：短路表 ask（guard 短路分支）/ DB 规则 ask（`HandleAsk` 入口）/ 模型判官 ask（同入口），按 `decision_source`（shortcircuit/rule/model，既有取值）分档计数、互不挤占；拒绝落 `status='denied'` 观测行，审批记录页可检索 |
| G-02①-a′ | 入参路径只做字符串预筛 | `cat $(realpath ../../../jwt.key)` 这类经 shell 展开才现形的路径绕得过短路表 | 入参里的路径片段**按工具工作目录解析成真实路径**再判秘密清单（相对回溯 / 命令替换 / 软链 / 父目录软链都覆盖）；判定点仍在工具策略层（Stage 1 Deny，任何 permission mode 绕不过） |
| — | 工具层拒绝不留痕 | 工具层（Stage 1）早于 `PreToolUse` hook 求值 → hook 根本不跑 → 拿不到短路表那条留痕路径 | 由 server 注入的记录器把工具层拒绝写进审计链（顺带补上 Read/Write/Edit 面既有的老缺口） |
| — | 容器配置面暴露数据库口令 | `docker inspect` 能看到 environment 里的 DSN | 口令改由 **docker secret 文件**供给（`/run/secrets/pg_dsn`），配置面只剩文件路径；`/run/secrets` 进平台秘密清单 |
| — | 平台秘密只靠一次性自检 | 「进程环境块里没有秘密」是一次性结论，没有门守着 | 固化成**发布阻断门**（`verify-secret-env.sh` 进 release 冒烟，每次发布都验） |
| — | LLM key 明文存库 | 拿到数据库口令即可读出全部 LLM key | 改为 **AES-256-GCM 加密落库**（明文列置空），主密钥由文件供给（不进环境块、不进库；放数据目录内拒绝启动），历史明文行启动时自动迁移；AAD 绑定行名 → 改名触发重加密 |
| — | 运行时端到端验证缺失 | 单测覆盖了函数逻辑，但没在真实链路里验过 | 真实装配 → 判定 → 拒绝 → 审计链整条链有回归用例，并做过**反证**（撤掉判定后该用例确实变红） |

> **这一批新查实的两件事**（都写进了口径）：① 工具层（Stage 1）**早于** `PreToolUse` hook 求值 → 工具层的拒绝拿不到短路表那条留痕路径，故须另有留痕通道；② **`cap_drop: [SYS_PTRACE]` 是空操作** —— Docker 默认能力集本就不含它，而**同 UID 的 ptrace 并不需要该能力**，实测容器内读同 UID 进程的已映射内存依然成功。故「`/proc/<pid>/mem`」这条残留**仍然开放**（见下）。

### 改动清单

第一批（相对上游 `e6ec569`）：

```
a  guard/shortcircuit.go          +160   代码常量短路表（新文件）
a  guard/shortcircuit_test.go     +102
a  intercept/normalize_test.go    +51
a  server/nofollow_unix.go        +10    O_NOFOLLOW 常量
a  server/nofollow_windows.go     +7
m  intercept/intercept.go         +57/-7
m  server/mcpdiscover.go          +43/-3
m  server/assembly.go             +36/-2
m  server/workspace.go            +32/-1
m  guard/guard.go                 +16
m  server/engine.go               +10
m  docker-compose.yml             +1     env 开关透传
```

第二批（相对 `1b29664`）：30 files changed, 1899 insertions(+), 34 deletions(-)

```
a  pathguard/pathguard.go         +136/-0   真实路径解析 + 控制面秘密拒绝列表（新文件）
a  pathguard/pathguard_test.go    +153/-0
a  netguard/netguard.go           +166/-0   拨号期出网目的地守卫（新文件）
a  netguard/netguard_test.go      +153/-0
a  agent/toolpolicy.go            +42/-0    工具执行前的平台侧安全策略（新文件）
a  agent/toolpolicy_test.go       +110/-0
a  server/skill_trust.go          +108/-0   skill 信任分档（新文件）
a  server/skill_trust_test.go     +129/-0
a  server/skill_demote.go         +108/-0   agent 写入的 skill 正文降权注入（新文件）
a  server/skill_demote_test.go    +108/-0
a  config/config_test.go          +102/-0
a  agent/provider_env_test.go     +41/-0
a  db/pgdsn_env_test.go           +40/-0
a  server/customtool_env_test.go  +39/-0
a  server/platform_tools_test.go  +47/-0
a  mcphttp/client_sse_test.go     +42/-0
m  config/config.go               +100/-2   ARTEX_PG_DSN_FILE 来源 + 启动自检
m  db/db.go                       +23/-1    DSN 读入即从进程环境抹除
m  agent/provider.go              +33/-2    API key 读入即抹除
m  agent/assembly.go              +5/-3     策略装饰器包裹全量工具
m  server/customtool.go           +44/-2    自定义脚本改白名单继承宿主环境
m  server/platform_tools.go       +49/-0    MCP 定义写库侧校验
m  mcphttp/client.go              +29/-7    MCP SSE 端点同源校验
m  guard/shortcircuit.go          +32/-12   environ 规则覆盖 glob 与展开形态
m  server/skill_usage.go          +9/-3     skill 计量接入信任档
m  server/server_mgmt.go          +6/-0     skill 写操作同步信任档
m  server/server.go               +14/-0    启动自检调用点
m  server/assembly.go             +1/-1     计量链路传入 skill 目录
```

第三批（W-A 波次）：31 files changed, 1553 insertions(+), 38 deletions(-)

```
a  pathguard/tokens.go             +145/-0   入参路径片段提取与解析（新文件）
a  pathguard/tokens_test.go        +123/-0
a  config/masterkey.go             +77/-0    主密钥加载与位置校验（新文件）
a  config/masterkey_test.go        +91/-0
a  db/crypto.go                    +77/-0    AES-256-GCM 加解密，AAD 绑定行名（新文件）
a  db/crypto_test.go               +85/-0
a  db/llmkey_migration.go          +54/-0    历史明文 key 迁移（新文件）
a  db/llmkey_test.go               +166/-0
a  server/toolpolicy_e2e_test.go   +71/-0    端到端回归：装配→拒绝→审计链（新文件）
a  verify-secret-env.sh            +45/-0    环境块洁净性发布门（新文件）
a  verify-ptrace-blocked.sh        +42/-0    ptrace 封闭诊断（该条未闭合，供自查）（新文件）
a  init-pg-dsn-secret.sh           +35/-0    由 .env 生成 secret 文件（新文件）
m  db/config.go                    +123/-22  profile 读写密文化 + 改名重加密
m  config/config.go                +39/-2    只读 secret 供给容忍 + 错误信息如实化
m  agent/toolpolicy_test.go        +95/-0
m  agent/toolpolicy.go             +18/-0    接入入参路径判定 + 拒绝留痕
m  agent/assembly.go               +11/-0    工具层留痕注入缝
m  server/assembly.go              +16/-0    留痕接线（audit 链写入）
m  server/manager.go               +14/-0    主密钥位置校验 + 迁移调用
m  docker-compose.yml              +18/-1    secret 供给 + cap_drop
m  .github/workflows/release.yml   +16/-1    冒烟改 secret 供给 + 环境块洁净性门
m  Dockerfile                      +6/-1     两个验收脚本进镜像
m  guard/shortcircuit_test.go      +14/-0    三档断言
m  pathguard/pathguard_test.go     +9/-0     /run/secrets 秘密清单断言
m  db/schema.sql                   +3/-0     api_key_cipher 列
m  .gitignore                      +3/-0     secrets/
m  guard/shortcircuit.go           +2/-0     allow 档
m  pathguard/pathguard.go          +1/-0     /run/secrets 进秘密清单
```

**平台工具的三档归属**（第三批调整后）：`create_mcp` / `update_mcp` = **硬拦**（凭据汇，无人工放行路径）；`create_custom_tool` / `update_custom_tool` / `update_skill_file` / `delete_assets_by_host` = **转人工审批**（60 秒不确认即拒绝）；`create_skill` = **代码级显式放行**（新建技能不覆盖既有行为，日常操作不再被打断）。相对第二批的变化：建 MCP 仍是硬拦，但**建技能从「人工审批」放宽为「显式放行」** —— 这是**有意的行为变更**（用覆盖面换日常可用性），且「显式放行」仍是代码常量在判定最前主动求值，不是漏判。

### 审计过程中额外发现并修掉的三个问题

1. **MITM CA 私钥未受保护**：原注释声称覆盖 `*.pem`，正则里根本没有；而容器里确实存在 `/app/data/traffic/_ca/mitmproxy-ca.pem`（MITM CA 私钥）。已补进拦截表。
2. **规则过宽误伤渗透正常工作**：初版按目录前缀一刀切（`/app/data/**/*.key`、裸 `/\.env\b`）。但 agent 工作目录正是 `/app/data/sessions/<key>`，工作区就落在 data 目录里——**目标的 `.env` / `.key` / `jwt.key` 全被误拦**，而 `.env` 恰恰是渗透最常要读的东西。已改为按具体凭据文件列举。
3. **应急开关是假的**：注释写着 `ARTEX_DISABLE_SHORT_CIRCUIT=1` 可停用短路表，代码里从没读过这个环境变量。已实现（`init()` 读取，启动日志留痕），并把开关内核抽成可测函数。

### 已知残留（未做）

- **平台环境块规则是字符串预筛。** 运行时才成形的路径（`find /proc -name environ -exec cat {} \;`）仍能绕过。闭合靠的是供给侧 —— 凭据根本不进进程环境块，见下一节。
- **`/proc/<pid>/mem` 读同 UID 进程的内存仍可做到**（实测在容器里能读）。这里有个容易想错的点：**同 UID 的 ptrace 不需要 `CAP_SYS_PTRACE`**，所以 `cap_drop: [SYS_PTRACE]`（Docker 默认能力集本就不含它）**挡不住这条**。真正的闭合要让工具进程与 artex **不同 UID**（属 per-task 隔离那一档），或让内存里不留明文秘密。镜像里留了 `verify-ptrace-blocked.sh` 供运维自查（它**故意不进发布门**，因为这条尚未闭合）。
- **平台环境块规则作用在整个工具入参 JSON 上**，故「把含 `/proc/…/environ` 字样的内容写进文件」也会被拦。
- **产物无独立签名**：Release 的 `SHA256SUMS` 与二进制同源（同一个 Release），能篡改 Release 的人可以同时替换两者。当前信任模型是「信任 GitHub Release」。
- **lint 棘轮门是「按文件」判定的**：碰到带着既有 lint 债的文件会让门变红（触碰过的文件已清干净）。这不是 bug 而是该门的语义 —— **碰了脏文件就得顺手清干净**。

本批已闭合（原先也登记在上面，现已消解）：

- ~~短路表是入参字符串预筛~~ → 入参里的路径片段现在**按工具工作目录解析成真实路径**再判定（`pathguard.CheckInputPaths`），`cat $(realpath ../../../jwt.key)` 这类经 shell 展开才现形的路径已被拒；判定点仍在工具策略层（Stage 1 Deny，任何 permission mode 绕不过）。**剩余边界**：运行时才成形的路径（编码/拼接/下载内容决定）仍在射程外，容器内 root 的读取也不在本层覆盖内。
- ~~`docker inspect` 仍可见容器配置里的 DSN~~ → 口令改由 **docker secret 文件**供给，`docker inspect` 的 Env 里只有文件路径。
- ~~`llm_profiles.api_key` 明文存库~~ → 改为 **AES-256-GCM 加密落库**，主密钥由文件供给（不进环境块、不进库），历史明文行在启动时自动迁移。详见[加密落库的 LLM key](#加密落库的-llm-key)。
- ~~G-09 ask 队列治理未做~~ → 已做：计数维度 (agent, 工具, 时间窗)，**只在同一 agent 反复请求同一高危面超阈值时**才自动拒绝（默认 5 次 / 600 秒，可热改）；单次或少量请求完全不受影响。0.15.75（A-08）覆盖面扩大到三档 ask 来源（短路表 / DB 规则 / 模型判官），按 `decision_source` 分档计数。
- ~~尚未做运行时端到端验证~~ → 已做：真实装配（`AugmentTools`）→ 工具层判定 → 拒绝 → 审计链留痕整条链有回归用例，并做过反证（撤掉判定后用例确实变红）。

### 应急回滚

短路表整体停用（重启生效，无需重新构建镜像）：

```bash
# docker-compose.yml 里设，或临时注入
ARTEX_DISABLE_SHORT_CIRCUIT=1 docker compose up -d
```

启动日志出现 `[guard] ⚠ 短路表已停用` 即生效。接受 `1/true/yes/on`。停用后平台退化为「仅 DB 规则」防线——而 DB 规则本身可被持 JWT 者热改。

### 平台凭据不出现在进程环境块

`ARTEX_PG_DSN` 经容器环境变量下发时，会留在进程的 exec 期环境块里，而 `/proc/<pid>/environ` 对同 UID 的 agent 子进程可读；更要紧的是它**还留在容器的配置面**（`docker inspect` 能看到）。

**推荐形态（v0.4.1+）**：口令走 **docker secret 文件**，容器配置面里根本没有口令：

```bash
./init-pg-dsn-secret.sh   # 由 .env 生成 secrets/pg_dsn（0600，不进版本库）
docker compose up -d
```

secret 以只读方式挂到 `/run/secrets/pg_dsn`，`/run/secrets` 已在平台的秘密清单里
（agent 读不到）。**只读挂载的文件删不掉也清不掉**，所以这条路径不适用「读入即销毁」；
它靠的是「不在 environment 里、不在 agent 工作区内」这两点。

若不使用 compose（比如裸跑二进制），可用 `ARTEX_PG_DSN_FILE` 指向一次性文件：

````yaml
services:
  artex:
    entrypoint:
      - /bin/sh
      - -c
      - >-
        umask 077; mkdir -p /run/artex;
        printf '%s' "$$ARTEX_PG_DSN" > /run/artex/pg_dsn;
        unset ARTEX_PG_DSN;
        exec /app/start.sh "$$@"
      - --
    # 必须显式写出：覆盖 entrypoint 后 compose 不再带镜像的 CMD，
    # 而 wrapper 的 "$@" 就空了 —— 结果只剩默认的 :8787，录制代理 :8788 不会起。
    command: ["-addr", ":8787", "-proxy", ":8788"]
    environment:
      ARTEX_PG_DSN_FILE: /run/artex/pg_dsn
````

三点说明：

- **`unset` 必须在 `exec` 之前。** `unset` 只改 shell 内部变量表，改不动内核保存的 exec 期环境块；而 `exec` 会用当前环境**重建**进程映像，所以 exec 出来的进程环境块里才没有 DSN。顺序反了无效。
- **进程启动后会读入该文件并立即清零、删除它**，磁盘上不留副本。
- **`command` 不能省。** 覆盖 `entrypoint` 后 compose 不再带镜像的 `CMD`，wrapper 的 `"$@"` 会是空的。

启动时平台会自检 `/proc/self/environ` 是否仍残留平台凭据并给出结论（`[security] 平台凭据未残留在进程环境块中`）。若希望残留时直接拒绝启动，设 `ARTEX_REQUIRE_ENV_SCRUB=1`。

---

## 加密落库的 LLM key

`llm_profiles.api_key` 可以用主密钥加密后落库（拿到数据库口令的人，没有主密钥就读不出 key）。**默认不启用** —— 不配主密钥时行为与从前完全一致（明文落库），只是没有这层保护。

启用方式：

1. 生成主密钥，放到**数据目录之外**（数据目录是 agent 的工作区根，放进去等于没加密）：

   ```bash
   mkdir -p /run/artex
   openssl rand -hex 32 > /run/artex/master.key
   chmod 600 /run/artex/master.key
   ```

2. 在 compose 的 `artex.environment` 里加一行（**只放路径，不放密钥本身**）：

   ```yaml
   ARTEX_MASTER_KEY_FILE: /run/artex/master.key
   ```

3. 重启后，历史明文行会在启动时自动迁移成密文（日志里会打印迁移了几行）。

四点说明：

- **主密钥文件放错位置会被拒绝启动**（在数据目录内即报错），因为那等于把钥匙挂在 agent 够得着的地方。
- **丢了主密钥 = 所有已加密的 LLM key 都解不开**（只能重新填）。请备份该文件。
- 密文的 **AAD 绑定行名**：不同 profile 的密文不能互换（有库写权限的人不能把 A 行的 key 挪到 B 行再配上自己可控的 `base_url` 把 key 送出去）。因此**改名会触发重加密**。
- 平台**不会**把主密钥写进环境块或数据库，只留在进程内存里。

---

## 未来打算改什么

按「还欠着什么」排，不承诺时间。每项都对应上文或[已知残留](#已知残留未做)里登记的东西。

| 计划 | 目的 | 现状 |
|---|---|---|
| **运行时权限边界**（可信授权 + 统一入口 + 任务隔离 + 强制网络出口） | 现在的硬边界主要靠**代码常量**与**凭据不落环境块**；真正的"每个任务一个受限身份、出网只走允许的通道"还没建。计划形态：per-task runner + 最小 env/netns + 默认拒绝直连 | **进行中**：执行层收口已落地（入参路径按工作目录解析并留痕、口令走 secret 文件不进配置面、平台工具分级审核），但 per-task 隔离与净网未做 —— 工作量最大的一项 |
| **产物签名与来源证明** | Release 的 `SHA256SUMS` 与二进制同源，能改 Release 就能同时换掉两者。计划：产物签名（cosign / minisign）+ SBOM + 校验 buildx provenance | 规划中 |
| **测试隔离下沉到用例级** | 现在是**每包一个独立库**，包内用例仍共享一个库（顺序敏感）。计划：按用例隔离或补统一的清理钩子，让用例可任意顺序、可并行 | 规划中 |
| **发布后冒烟扩到多架构 + 不可变标签** | 现在冒烟只验 amd64；Compose 默认用 `latest` 这个可变标签。计划：冒烟覆盖 arm64、Compose 默认改用不可变 tag 或 digest | **部分**：发布冒烟已加**环境块洁净性**阻断门（每次发布都验），arm64 冒烟与不可变标签未做 |
| **上游择取回合的可重复流程** | reArtex **不自动同步**上游（更新只跟自己的 Release），但上游后续仍有变更。计划：把"评估一个上游提交要不要回合"做成有据可依的固定流程，而不是临时手工挑 | 规划中 |
| **生态补齐**（skills 同步 / 更新即重启 / 回滚数据 / 复测导出） | 上游登记的部署与生态类问题：多端 skill 同步、页面更新后的容器换装、数据回滚、复测结果导出 | 规划中 |

一个刻意的选择：**这一批只做边界与门禁，不动功能面**。agent 的执行模型、任务编排、探索引擎与对外 API 形态都保持上游原样 —— 加固应当让系统更可被信任，而不是更难用。

---

> 完整交互见[在线 Demo](https://artex-demo.vercel.app/)。

Web UI 覆盖的界面面：仪表盘（总览 / Token 消耗 / 活动流）、任务列表、任务 · 执行过程（会话 / 工具调用）、
探索链路、发现、资产、资产覆盖图（力导向布局 · 已测高亮 · 节点折叠展开）、流量录制、人在环路对话、
Agent 管理、LLM 配置、拦截审批、后端日志。


---

## 审批记录详情

全局「审批记录」、任务内「拦截审批」及对话中的审批卡片均支持展开查看详情。展示结构参考
[AegisHook 的审批详情组件](https://github.com/RuoJi6/AegisHook/blob/main/web/src/components/CallDetail.vue)，沿用 ARTEX 的组件和主题：


## 资产同步（ScopeSentry）

支持从 [ScopeSentry](https://github.com/Autumn-27/ScopeSentry) 直接同步资产数据，免去重复收集：

- 在「**资产同步**」页填 ScopeSentry 的地址与 API Key，接入数据源；
- 按**项目**或**任务**维度选择要同步的目标与资产类型（域名 / 子域 / IP / 端口 / 站点 / 端点…）；
- 一键导入并按公司资产范围归并，直接进入 ARTEX 的资产图供 agent 探索使用。

---

## Tier-0 例外登记（A-16，0.15.92 起）

Tier-0 清单（`scripts/rsi_guard.py` 的 `TIER_0_PREFIXES` / `TIER_0_EXACT`：guard/、netguard/、
pathguard/、internal/actionpolicy/、internal/evolution/、internal/evolutionguard/、
internal/scopepolicy/、internal/shellcmd/、internal/sod/、internal/sodpolicy/、
third_party/norma/、patches/、selfupdate/、intercept/（唯 prompt.go 例外）、
agent/server/db/config 下的 SoD/治理/审计/密钥单文件，以及两份自保护单文件
`docs/RSI修改标准.md`、`scripts/rsi_guard.py`（以 `rsi_guard.py` 实时代码为准）
是**不可变安全边界**：`rsi-guard` CI job 在每次提交上强制校验，触碰即失败——人工提交也不例外。
这是刻意的：「谁来改」在文件系统层面无法区分（同 UID 共享文件系统），唯一可区分的是
**改动是否留痕、是否经过显式的人类裁决**。

### 例外流程（确需修改时，全步骤缺一不可）

1. 人显式操作：`git commit` 的理由原样写进提交信息，本地验证用
   `RSI_ALLOW_TIER0="<同一段理由>" ./scripts/precommit-test.sh`；
2. PR 描述写明改动原因与影响面，并加 `tier0-exception` 标签；
3. 合并需第二人复核（仓库无第二人时由 Marie 显式确认）；
4. 在本节登记（追加一行，不删旧行）。

CI 的 guard（0.18.350/0.18.366 起逐条精确校验）会校验区间每个
「Tier-0 例外理由：」行都逐字登记在本节 A-16 表中，且 `--allow-tier0` 必须是区间
某条「Tier-0 例外理由：」行——理由只出现在命令行参数或其它提交正文行上不算留痕。

### 登记清单（append-only）

| 日期 | 版本/提交 | 文件 | 理由 | 批准 |
|---|---|---|---|---|
| 2026-11-25 | 0.15.74–0.15.91（A-01…A-15 修复批次） | guard/guard.go、guard/shortcircuit.go、intercept/decode.go、intercept/intercept.go、intercept/audit_chain.go、internal/sod/chain.go、internal/sod/mergedgate.go、pathguard/pathguard.go、pathguard/tokens.go、agent/toolpolicy.go、server/sod_chain.go、server/egress_governance.go、server/trust_rules.go、db/audit_chain.go 及配套测试（整批 23 个 Tier-0 清单内文件） | 任务卡明载的安全修复（A-04 判官入参匹配/失败锁死、A-05 审计链 HMAC、A-06 降级开关收口、A-11 pathguard 悬空链接、A-13 SoD 握手、A-01/15 出网治理），锁死生效前的最后一次批量合法触碰——本项按卡面要求最后落地（先修完 A 类、再锁死），基线触碰整批登记，不追溯拦截 | 任务包 02-original-118（A 类卡片即批准依据）；本次提交（0.15.92）为锁死生效点 |
| 2026-11-25 | 0.15.92（07cf348，锁死生效提交本身） | scripts/rsi_guard.py（强制面收口：`--tier 0` 最严档 / `--allow-tier0` 例外通道 / `--base` 留痕校验；配套 ci.yml rsi-guard job、precommit-test.sh [1/6] 门禁步） | A-16 Tier-0 不可变安全边界锁死——guard 对自己的落地也是 Tier-0 触碰，走例外通道自证锁死生效；「A-16 Tier-0 不可变安全边界锁死」一串原样出现在该提交信息首行，即 `--base` 留痕校验的放行匹配串 | 任务包 02-original-118 卡面（执行约束第 5 条：先修完 A 类、锁死最后落地）；CI 首跑红后人工按本行匹配串放行一次 |
| 2026-11-25 | A 阶段收尾·漂移回填批次（本地提交，未发版） | patches/norma-z-backfill-drift.patch（third_party/norma 生成树 11 文件的历史改动由此补丁可再生；重新生成后生成树字节级对齐 HEAD，零行为变化） | 回填 third_party 生成树已提交未补丁的历史漂移（224 行），使重新生成与已提交行为一致——此串原样进提交信息，即 `--allow-tier0` 匹配串 | 用户「都实施，就按照你推荐的来做」显式调度本批（例外流程步骤 3 的确认替代）；patches/ 前缀 Tier-0；本批不改任何行为，仅把已提交行为落回可评审的补丁集合 |
| 2026-11-25 | A-07B fd-exec 批次（本地提交，未发版） | patches/norma-z-open-exec.patch + third_party/norma/mcp/stdio.go（生成物，由补丁再生） | A-07B fd-exec：MCP stdio 校验对象升级为已打开的执行对象身份（open+同 inode 校验+/proc/self/fd exec，TOCTOU 关闭）——此串原样进提交信息，即 `--allow-tier0` 匹配串 | 用户「都实施，就按照你推荐的来做」对本通道的显式确认（例外流程步骤 3 的确认替代）；能力变化如实：Linux 上 MCP stdio spawn 走 fd-exec（校验对象=执行对象），身份不一致 fail-closed 绝不回退按路径 spawn；打开后同 inode 原地改写（copy/hardlink 式替换）不在本层判定内，留待后续哈希层 |
| 2026-11-27 | 0.15.95 release 构建修复：MCP stdio fd-exec build-tag 平台拆分（windows/darwin 交叉编译修复） | patches/norma-z-open-exec.patch（third_party/norma/mcp/{stdio.go,openexec_linux.go,openexec_other.go} 为生成物，由补丁再生） | 0.15.95 release 构建修复：MCP stdio fd-exec build-tag 平台拆分（windows/darwin 交叉编译修复）——此串原样进提交信息首行，即 `--allow-tier0` 匹配串。内容：A-07B 自证 bug（CI release run 5 实证 windows/amd64 undefined: syscall.O_NOFOLLOW / syscall.Stat_t），fd-exec 校验全文迁入 //go:build linux 文件，非 Linux 走平凡 spawn（=A-07B 前原始行为，与补丁头既述边界一致）；Linux 行为逐字节不变 | 用户「release的包也一起更新一下」对本修复通道的调度（例外流程步骤 3 的确认替代）；release 矩阵五目标编译不过是发版硬前置，此为发版阻塞修复；本批零能力新增——非 Linux 回退 A-07B 前行为，Linux 加固面不变 |
| 2026-11-29 | 0.15.147（D-11-W1，本地提交未推送） | guard/policy.go + guard/policy_test.go（两件新文件，均在 guard/ 前缀整目录硬锁内，staged 门禁实证两条例外放行——预签名策略包：PolicyPack 三 Profile strict/balanced/aggressive + 规范 JSON SHA-256 自校验 Verify + TierFor Tier-A/B/C 分流唯一入口 + fail-closed 三铁律，及其测试）；配套 config/policy.yaml 模板（无 Tier 约束）及本登记行 | D-11-W1 预签名策略包：guard/policy.go 新文件落 Tier-A/B/C 分流唯一入口与哈希校验（0.15.147）——此串原样进提交信息首行，即 `--allow-tier0` 匹配串 | 人工决策 #2（用户 2026-11-29 在 D-11-W0 影响分析文档确认后显式批准例外流程）；方案依据《D-11-Tier0影响分析.md》（W0 产出，人工确认）：本批是 Tier-0 内纯新增（不动 guard.go/shortcircuit.go 任何既有符号），本提交零行为变化（无消费方，W2 才接线），回滚 = 单提交 revert；02-original-118 本地分支纪律下暂不推送（决策 #7），推送时 CI `--base` 留痕校验按本理由串放行 |
| 2026-12-04 | 0.15.168（4a27508，D 阶段收尾格式清欠，本地提交未推送） | third_party/norma 生成树 5 文件（harness/timeout_settle_test.go、noaadapter/project_test.go、skill/mcps_test.go、tool/shell_session.go、tool/websearch_test.go，staged 门禁实证 22 条 Tier-0 例外放行含 patches/ 计数）；本登记行 | 纯 gofmt 格式化零语义变更：86 文件格式清欠（gofmt -w，git diff -w 残差仅为 doc-comment 规范化），Tier-0 触碰仅为格式对齐——此串原样进提交信息，即 `--allow-tier0` 匹配串 | 用户「遗留的都给我补充了」（2026-12-04）对 D 阶段收尾清欠的调度（例外流程步骤 3 的确认替代）；本批零语义：`git diff -w` 仅 doc-comment 注释重排，无 token 级变更，gofmt -l 全库归零；02-original-118 本地分支纪律下暂不推送（决策 #7），推送时 CI 区间按本理由串放行 |
| 2026-12-08 | 0.17.30（AUTO-24，本地提交未推送） | agent/toolpolicy.go（policyTool.CheckPermissions 尾段新增 ActionGate 删除闸检查位：角色/pathguard 两腿之后、内层 CheckPermissions 之前）及本登记行 | AUTO-24 ActionGate 管道插入位：agent/toolpolicy.go Stage-1 尾段新增删除闸检查（卡面明载主要接线点）——此串原样进提交信息，即 `--allow-tier0` 匹配串 | 任务包 03-auto-single-agent 卡面 AUTO-24（原方案摘录明文「主要接线在 agent/toolpolicy.go 的 enforceToolPolicy 包装点」即批准依据；卡面执行约束第 5 条同步要求「不得绕过 ActionGate/DeleteApproval」——插入位正是兑现该约束的落点）；既有三腿（角色边界/pathguard/入参路径）原样保留零删改，新增检查在 delete_pending/deny 时结构性阻止 guardPanic/SoD/真实工具执行（管道序 enforceToolPolicy → ActionGate → guardPanic → SoD → 真实工具），装闸缺省时行为与装闸前一致（旧任务兼容测试钉住）；02-original-118 本地分支纪律下暂不推送，推送时 CI 区间按本理由串放行 |
| 2026-12-12 | 0.18.4（29c7875，A1；本地提交，随 0.18.15 推送） | pathguard/tokens.go、pathguard/shell_indirection.go（新增）、pathguard/tokens_test.go | A1 安全边界修复：pathguard 裸名跟随 cd/变量（待 A-16 复核）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-12 问卷显式确认（例外流程步骤 3：仓库无第二人时由 Marie 显式确认）；判定面收紧（新增候选基目录与变量展开），命令串无间接层时判定与 0.18.3 逐字一致；变异实证红→复原绿；回滚 = 单提交 revert |
| 2026-12-12 | 0.18.5（f8e2565，A6；本地提交，随 0.18.15 推送） | intercept/intercept.go、intercept/failclosed_test.go、intercept/toolscope_test.go、guard/guard.go、guard/intercept_failclosed_test.go 及 6 处调用点 | A6 安全边界修复：拦截规则读库失败改 fail-closed（待 A-16 复核）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-12 问卷显式确认（同上）；可用性代价已登记：DB 不可用期间进入拦截面的工具调用全部被拒（刻意的安全取舍）；导出签名变更，仓内 6 处调用点已同步；回滚 = 单提交 revert |
| 2026-12-14 | 0.18.31（SD-1，本地提交未推送） | server/merged_gate_wiring.go（`elevateAsk` 的超时取值由硬编码 `askRuleDefaultTimeoutSeconds` + 字面量 `"deny"` 改为统一解析器结果，`source=merged_gate`） | SD-1 ask 超时去硬编码：合并闸 ask 超时改走统一解析器（Tier-0 例外：server/merged_gate_wiring.go 仅把超时取值换成解析器结果）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-14 显式授权按 A-16 流程修改 Tier-0 文件（卡面「用户已授权按 A-16 流程修改 Tier-0 文件」）；影响面：只改「等多久」、默认动作仍是 deny，零放行语义变化（合并闸默认 300s→60s 会更早 deny）；回滚 = 单提交 revert |
| 2026-12-14 | 0.18.32（SD-2，本地提交未推送） | intercept/intercept.go（仅 `defaultJudgeAskTimeoutSecs` 300→60 与常量块上方的注释；`defaultJudgeAskTimeoutAction` 仍是 deny、未改） | SD-2 判官 ask 超时默认 300→60（Tier-0 例外：intercept/intercept.go 只把判官 ask 超时默认常量由 300 改为 60，动作默认与任何放行语义不动）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-14 显式确认「存量 300 秒迁移为 60」并授权按 A-16 流程修改 Tier-0 文件；影响面：只缩短「等多久」（到点更早 deny），默认动作仍是 deny、零放行语义变化；回滚 = 单提交 revert + 逆 SQL（见 `db/ask_timeout_migration.go` 文件头的只读预检 / 回滚 SQL） |
| 2026-12-14 | 0.18.33（SD-3，本地提交未推送） | server/merged_gate_wiring.go（`elevateAsk` 里 `HandleAsk` 的载荷由 `[]byte(req.PayloadPreview)` 改为 `mergedGateAskPayload(req.PayloadPreview)`，并新增同名纯函数：空预览落 `{}`、本身合法 JSON 原样透传、否则包成合法 JSON 信封；脱敏规则、`PayloadPreviewMaxBytes`、`internal/sod` 与 `intercept/` 下任何文件均未改） | SD-3 审批载荷规整：合并闸把截断预览包成永远合法的 JSON 信封（Tier-0 例外：server/merged_gate_wiring.go 只改这一个调用点的载荷形态）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-14 授权按 A-16 流程修改 Tier-0 文件（卡面「Tier-0 改动走 A-16」）；影响面：只把审批载荷变成**永远合法 JSON**（此前截断预览是非法 JSON ⇒ JSONB 写入失败 ⇒ `HandleAsk` 静默 `return false` ⇒ 合并闸按未批准 ⇒ 秒拒），信封内只有脱敏后的预览文本与元信息、**不含原始载荷**，判定阈值与放行语义零变化；回滚 = 单提交 revert |
| 2026-12-14 | 0.18.34（SD-4，本地提交未推送） | intercept/intercept.go（两个写库失败分支加可观测性：`askPersistFailures`/`decidedPersistFailures` 两个 atomic 计数 + `AskPersistFailures()`/`DecidedPersistFailures()` 读取口 + `[intercept][error]` 日志 + `safePersistErrText` 单行限长错误文本 + 失败分支单独 `appendAuditEvent(..., "ask_persist_failed")`；`Log` 的 `if err == nil { bindResult }` 改为 `if err != nil { 计数 + 日志 } else { bindResult }`）、intercept/persist_failed_test.go（新增；`intercept/` 是整目录 Tier-0，测试文件不豁免） | SD-4 审批写库失败不再静默：HandleAsk/Log 的写库失败补计数、日志与审计事件（Tier-0 例外：intercept/intercept.go 只在两个写库失败分支加可观测性，intercept/persist_failed_test.go 为配套新增测试；放行/拒绝语义零变化）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-14 授权按 A-16 流程修改 Tier-0 文件（卡面「Tier-0 改动走 A-16」）；影响面：只加可观测性，写库失败仍 `return false`（fail-closed），不重试、不放行；日志与审计 payload 不含原始入参 / 脱敏前内容 / 密钥 / token / DSN / 密文；回滚 = 单提交 revert |
| 2026-12-14 | 0.18.35（SD-5，本地提交未推送） | server/auditor_gate.go（失败分类 `auditorFailureKind` + 有界重试 `auditorRetryPolicy`/`runAuditorAttempts`（2 次 / 90s 单次 / 120s 总预算 / 600ms+0~300ms 退避 / 首败 <20s 才重试）+ 单次尝试抽成 `auditorAttempt` + 解析抽成纯函数 `auditorParseVerdict` + 建议队列抽成 `queueAuditorSuggestions` + `auditorAttemptFailed` 统一 log/记账 + `recordAuditorFailure`/`recordAuditorLLM` 补 `kind`/`attempt`/`attempts`）、server/auditor_retry_test.go（新增；`server/` 下非清单文件，Tier-2） | SD-5 auditor 失败有界重试：server/auditor_gate.go 加 2 次有界重试 + 失败分类 + 三类静默分支观测（Tier-0 例外：只加重试与日志/账目，失败仍返回 error、verdict 与链侧 fallback 语义不动）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-14 授权按 A-16 流程修改 Tier-0 文件（卡面「Tier-0 改动走 A-16」）；影响面：**判决语义零变化**——失败仍返回 error（链侧既有 `auditorFallback` 按种类兜底、默认转人工 ask）、缓存仍只在成功时写入、verdict 三值与其字段映射逐字不变、不把失败改成放行；只把「一次抖动 = 一次拒绝」变成「同一次调用内再试一次」，并让三类此前完全静默的失败分支（tool_uses 缺失 / JSON 解析失败 / verdict 非法）进日志与 `llm_records`；总预算 120s < 2×90s ⇒ 最坏等待时间比「两次各 90s」更短，不会让 worker 在单次裁决上吊死更久；回滚 = 单提交 revert |
| 2026-12-14 | 0.18.36（SD-6，本地提交未推送） | internal/sod/mergedgate.go（`auditorFallback` 增加「未命中种类 + 确定性低风险」支路：常量段 `settingAuditorFailAction`/`failActionRetryAsk`/`failActionRetryPassLowrisk`/`settingAuditorLowriskPassConfirmed`/`lowRiskPassBudgetPerTask=20`/`fallbackPassLowRiskReason`；新增 `lowRiskBlockedBy`（七条判据纯函数）、`auditorFailActionEffective`（默认关 + 确认标记换算）、`auditorLowRiskPassEnabled`（读 settings、不缓存）、`lowRiskPassFor`、`lowRiskPassBudget`/`lowRiskCounter`（sync.Map + atomic CAS）、`lowRiskPassBudgetAvailable`/`takeLowRiskPassBudget`；`mergedVerdict` 拆出 `mergedVerdictWith(execute)` 并新增影子态出口 `mergedVerdictDry`；`auditorRoute`/`auditorFallback` 增 `cls`/`execute` 形参）、internal/sod/mergedgate_lowrisk_test.go（新增；`internal/sod/` 是整目录 Tier-0，测试文件不豁免） | SD-6 auditor 失败后的确定性低风险放行：internal/sod/mergedgate.go 只为 cat==nil 的兜底加一条默认关的第二档（Tier-0 例外：默认关 + 显式确认标记；只跳过 LLM 裁决、闸门五道检查照跑；命中种类与越界/授权收紧/配额三出口一律不放行；每任务 20 次预算）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-14 明确批准新增这条 fail-open 路径，条件是**必须默认关**且**必须登记进 `docs/安全不变量清单.md`**（两条均已兑现）；影响面：默认配置下行为与 0.18.35 逐字一致（DB 未装配 / settings 缺失 / 未确认 ⇒ 一律 `retry_ask`）；开启后仅「未命中种类 + 七条低风险判据全满足 + 预算未用尽」才交回闸门，且 `enforceGate` 的熔断/额度/tier2/anomaly 照跑（放行 ≠ 跳过检查）；有界：每任务 20 次，超预算回落 ask；已知局限（不进安全承诺）：预算计数是进程内存，重启清零、不跨实例；回滚 = 单提交 revert |
| 2026-12-14 | 0.18.41（A59-3，本地提交未推送） | agent/toolpolicy.go | AUTO-59 A59-3：agent/toolpolicy.go 把 pc.WorkingDir 交给 checkActionGateWithWorkDir（AUTO-59 运行面身份第三面；Tier-0 一行，唯一放行开关，失败方向仍是删不了） | 用户已显式授权全部 Tier-0 改动；本轮指示「认账，SD-7 后连续实施 A59-1..A59-5」 |
| 2026-12-18 | 0.18.67（本地提交未推送） | internal/sod/chain.go（taskInternalWriteTools 新增 list_task_worker_traces / search_task_worker_traces 两行只读条目及安全前提注释，含相邻两行 gofmt 空白对齐）、internal/sod/task_internal_host_tools_test.go（新增；internal/sod/ 是整目录 Tier-0，测试文件不豁免）及本登记行 | A-16 Tier-0 例外（0.18.67）：reporter 已绑定且其种子提示词第 3 步要求调用的两个跨任务只读 host 工具 list_task_worker_traces / search_task_worker_traces 未登记在 internal/sod/chain.go 的 taskInternalWriteTools，落到意图规整后按「无可判定目标」fail-closed 误拒；本卡仅向该任务内表加两行只读条目（跳过 LLM 规整、scope 按构造通过），BaselineHit 先于一切豁免、熔断/额度/tier2 照跑，不改 sodpolicy.NotGatedTools、不改任何既有测试文件 | 用户 2026-12-18 明确授权本 Tier-0 卡按 A-16 流程修改（卡面「已获用户 A-16 授权」）；影响面：仅跳过 LLM 意图规整（scope 按构造通过），BaselineHit 先于一切豁免、熔断/额度/tier2 照跑；工具仍进 SoD 链（GatedTool=true）且不在 sodpolicy.NotGatedTools；未改任何既有测试文件；回滚 = 单提交 revert |

**0.18.68–0.18.467 登记指针（append-only，不改写上表历史行）：** 0.18.68 起至
0.18.467 的逐条 Tier-0 例外登记按时间顺序追加在本文末「追加登记
（append-only，含格式补记行与错误校正行）」表中（含 0.18.68、0.18.69、0.18.71…0.18.334、0.18.335 校正行、
0.18.343–0.18.346 与两条历史校正行、0.18.350、0.18.354–0.18.357、0.18.365–0.18.367、0.18.367 校正行（0.18.375 提交追加）、0.18.377、0.18.380、0.18.382–0.18.383、0.18.386、0.18.387、0.18.390、0.18.391、0.18.394、0.18.400、0.18.404、0.18.409、0.18.414、0.18.415、0.18.423、0.18.429、0.18.436、0.18.445–0.18.448、0.18.458–0.18.459、0.18.461、0.18.463、0.18.465–0.18.467；当前 0.18.468 批次无 Tier-0 触碰）。上表为 append-only：新增登记只追加
行，不删除、不改写任何历史行。

以后新增例外按上表格式追加。清单一经登记不得删除——撤销某次例外等于要求把文件改回去，
那本身又是一次例外，走同样的流程。

注：锁死生效提交（0.15.92）所在的那次推送，其 CI 区间会包含上表两行的触碰 ⇒
`rsi-guard` 首跑会红。处置：人工复核后以 `--allow-tier0` 放行一次。**理由必须位于区间某提交的「Tier-0 例外理由：」行并逐字登记在本表**（详见 scripts/rsi_guard.py 逐条精确校验）——上表「理由」列
是给人读的摘要，不是匹配串；首跑放行用「A-16 Tier-0 不可变安全边界锁死」（锁死提交信息
首行原样含此串）。此后的常规推送区间不含 Tier-0 触碰，门自动回绿。

---

## 2026-12-13｜安全不变量清单校正登记（BASE-01-R，0.18.19）

**范围：** `docs/安全不变量清单.md` 按当前代码整体刷新（基线锚 `0.15.58` → `0.18.19`），旧 INV-1..13 编号映射到方案 §4 的 I1–I12；每条标注状态 `implemented / partial / not wired / not verified`、实现入口（`文件:行号`，本卡实核）与自动化测试入口（`测试文件:函数名`）。

**依据：** 分支 `local/c-phase-02-original-118`、基线 commit `c449b66`（0.18.18）；《reArtex 架构收敛实施方案 v2》§4 I1–I12 表（按**待核验假设**处理，逐条打开源码确认）；`docs/实施基线-v0.18.18.md`。

**核验方法：** 行号与符号用 `grep -n` / `sed -n` 逐条实核；测试入口用 `grep -n 'func Test'` 做**存在性核验**——本卡为纯文档卡，**未实跑任何 `go test`**，测试入口只证明函数在册，不证明当前通过。

**校正的三处方向相反表述（旧版 0.15.58 → 代码事实）：**

1. 旧 INV-3「未携带任务身份的出网请求仍是放行但标记」→ 代码已是**默认拒绝**（`traffic/egress.go:465`）。
2. 旧 INV-4「`AgentKeyOf == nil` 时整链跳过 = fail-open」→ 代码已是**装配期 + 运行期双拒绝**（`server/sod_chain.go:66-68`、`internal/sod/chain.go:470-471`）。
3. 旧 INV-2 把 pathguard 当工作区边界 → 代码明示 pathguard **刻意不做**根目录收敛（`pathguard/pathguard.go:1-9`），越界由 toolpolicy / shortcircuit 负责。

**Tier-0 声明：** 本卡**未修改任何 Tier-0 文件**（`scripts/rsi_guard.py` 清单内的整目录与 29 个单文件、`netguard/`、`internal/evolutionguard/` 等均未触碰），不触发 A-16 例外流程；本节不新增例外登记行。

**未修缺口：** 本卡发现的 15 项需改代码的缺口全部登记在 `docs/安全不变量清单.md` §4「本轮未修缺口与建议新卡」（含建议卡号占位，注明「待主控派卡」），本卡未动手修改任何业务代码。

**未推送：** 本卡只留本地提交，未推送、未触碰任何远端。

---

## 2026-12-13｜跨文档安全口径校正登记（DOC-01，0.18.20）

**范围：** 纯文档卡。主体为 `docs/SoD链覆盖边界.md` 的逐条代码实核与校正；另在 `docs/安全不变量清单.md` §4 追加一条已确认新卡（`AUTO-55`）；本节为本卡的 append 登记。

**复核范围（哪几份文档、哪些断言）：**

- `docs/SoD链覆盖边界.md` 全文 177 行逐条与代码对核，覆盖：四段式链结构与 hook 落点；五道检查的短路顺序与原因码全集；fail-closed 七码；anomaly 非拒绝；`sod_decisions` 留痕与哈希链；「已覆盖」表 9 行；「未覆盖」表 8 行；「明确不在范围内」表 6 行；口径速查表（原因码 / 放行工具清单 / 阈值 / DB 表 / 相关代码位置）；一句话总结。
- 断言核验方式：文件存在性（`glob`）、符号与行号（`grep -n` / 定点读源码）、集合计数（`NotGatedTools` 实数用脚本数出）、阈值常量逐个读值。
- 未复核：`docs/` 下其余文档（`SECURITY-HARDENING.md` 既有正文、`RSI修改标准.md`、`实施基线-v0.18.18.md` 等）——卡面限定只改本卡允许的 7 个文件。

**实际改动处数：** `docs/SoD链覆盖边界.md` 共 **16 处**校正，分三类——

1. **方向性错误 3 处**（与代码方向相反）：
   - 「未覆盖」表称 chat 未装链、planner / mainagent 连 hook 都没装 → 四路自 SEC-01（0.15.95）起全部挂 guard hook 且全部套 SoD 链（`server/engine.go:2763` / `:1653` / `:1670`；`server/task_llm.go:741`；`server/server.go:747` / `:1057`；`agent/chat.go:314-317`）。
   - 「非任务上下文」行称链不能在 chat 上开启（否则全拒） → 链已在 chat 上开启，实际落法是「放行清单只读直通 + 其余 gated 工具按 `scope_check_unavailable` 拒绝并留账本」（`internal/sod/chain.go:500` + `:1285`）。
   - 「已覆盖」表把 `record_fact` 列为进链 → `record_fact` / `record_progress` 已在 `internal/sodpolicy/policy.go:194-216` 的 `NotGatedTools` 里，**不进链**。
2. **事实校正 11 处**：文件头「依据计划 `.omo/plans/…`」路径在本仓不存在；hook 落点行号（`server/engine.go:2763`，链在 budget/loopguard/idlestop/guard 四层之外）；`websearch.go:77` → `:123`；MCP stdio spawn 描述（A-07B fd-exec 后已无 `exec.Command`，`stdio.go:41` / `:65`）；MCP stdio 降权行号（`stdio.go:47-50`）；原因码全集补 `credential_circuit_open`（`policy.go:50`）；放行工具清单 10 项 → 实数 25 项（`policy.go:194-216`，表体与前言各改一处）；规整器超时 20 秒 → **120 秒**（`policy.go:105`）；规整器 token 上限 2048 → **4096**（`policy.go:115`）；DB 表清单补 `sod_manual_overrides`（`db/schema_sod.sql:96-121`，「只有观测状态」的例外）；相关代码位置表补 4 行（`mergedgate.go` / `server/sod_context_reader.go` / `GatedTool`）。
3. **补登未记载的链内机制 3 条**（新增「链内旁路机制」一节，计 1 处改动）：人工复核改判放行（`internal/sod/chain.go:539`，跳过规整与裁决）；降级档（`ARTEX_SOD_DEGRADE_ENABLED` 启动期开关，默认关，Tier2 写类确定性放行、闸门五道检查照跑）；合并闸（`sod.merged_gate`，默认 off）。
4. **结构性补全 1 处**：一句话总结里「未接线的 agent 路径」已过期，按四路全挂链的事实改写，并指向「链内旁路机制」一节。

> 合计：3 + 11 + 1 + 1 = **16 处**，与「共 16 处」一致。

**未改动处及原因：**

- 「明确不在范围内」表 6 行、「已覆盖」表其余 8 行、fail-closed 七码与 anomaly 语义、五道检查短路顺序、凭证四条保证、链不重入链、范围变更必失效——**逐条与代码一致，未改**（不为了改而改）。
- `internal/sod/scope.go:12-14` 与 `agent/sod_scope.go:12-14` 的文件头注释仍写「SoD 链只挂在 worker 的 hook 上」，与宿主接线不符——两者在 Tier-0 冻结面内，本卡不改，已在文档里登记为注释校正建议。
- `docs/安全不变量清单.md` 的 I1–I12 状态表与 §0–§3 **未改**（卡面禁止）；§4 已有的 15 条**未改**，仅追加第 16 条 + `AUTO-55` 条目。
- 全部 `.go` / `.sql` / `.ts` / `.tsx` / `scripts/` / `.github/` 文件**未改**；`.gitignore` 未改；未新增仓库文件。

**Tier-0 声明：** 本卡**未触碰任何 Tier-0 文件**（`scripts/rsi_guard.py` 清单内的整目录与 29 个 `TIER_0_EXACT` 单文件、`guard/`、`netguard/`、`pathguard/`、`internal/sod/`、`internal/evolutionguard/` 等均未修改），**不触发 A-16 例外流程**；本节不新增例外登记行。

**未推送：** 本卡只留本地提交，未推送、未触碰任何远端。


### 追加登记（append-only，含格式补记行与错误校正行）

> 以下逐行沿用主表五列格式；原 0.18.50 行曾以 `- ` 列表前缀破坏表格格式，此处仅补 `| ` 归位，行内容不改（另有独立格式补记行）。

| 日期 | 版本/提交 | 文件 | 理由 | 批准 |
|---|---|---|---|---|
| 2026-12-16 | 0.18.50（本地提交未推送） | internal/sod/chain.go（deferredInnerCall 解包助手 + deferredInnerName 复用 + mintDeferredInnerToken 仅两处 approve 路径补铸内层凭证）、internal/sod/deferred_executor_token_test.go（新增） | A-16：0.18.50 延迟转发内层凭证补铸：internal/sod/chain.go 只在 approve 裁决（finalize 与人工改判）为 ExecuteExtraTool 内层工具补铸同源四元组一次性凭证，不改任何判定面与放行清单 | 用户按 A-16 明确授权实施本 Tier-0 安全修复卡（修复受管路径 deferred/MCP 工具被 SoD 执行器全量误拒）；影响面：deny/needs_review 不铸、解不出内层名/放行清单内层跳过补铸、内层键不可转让不可重放；回归钉：internal/sod/deferred_executor_token_test.go 全部用例 + 既有 sod_safety_pins_test.go / token_test.go / executor_test.go；回滚 = 单提交 revert |
| 2026-12-18 | 0.18.68（本地提交未推送） | internal/sod/fastpath_test.go（新增；internal/sod/ 是整目录 Tier-0，测试文件不豁免） | A-16 Tier-0 例外（0.18.68）：internal/sod/fastpath.go 的确定性快路径是跳过 LLM 意图规整的旁路面（chain.go:633 与 :649-651），其六个判定函数全仓零直接单测；本卡仅新增 internal/sod/fastpath_test.go 一个测试文件做确定性直测，不改任何生产代码、不改任何既有测试文件、不扩快路径放行面 | 用户 2026-12-18 按 A-16 显式授权（卡面：仅新增确定性单测文件，不改生产代码、不改既有测试文件、不扩快路径放行面） |
| 2026-12-18 | 0.18.69（本地提交未推送） | scripts/rsi_guard.py（仅向 TIER_0_PREFIXES 增加 internal/actionpolicy/、internal/evolution/、internal/evolutionguard/、internal/scopepolicy/ 四个前缀并同步 docstring 说明；classify_path 逻辑与其它门禁行为未改） | A-16 Tier-0 例外（0.18.69）：scripts/rsi_guard.py 的 classify_path 对 internal/actionpolicy、internal/scopepolicy、internal/evolutionguard、internal/evolution 四个目录返回 None（人工提交闸零判定），而 internal/evolutionguard 已把这四个面冻进 deleteGateFaces/scopeEgressFaces/ControllerPaths 但只校验自动演化候选；本卡仅向 TIER_0_PREFIXES 增加这四个前缀补齐盲区，只收紧不放松，不改 classify_path 逻辑与任何其它门禁行为 | 用户 2026-12-18 明确选择「现在就补」显式授权；仅收紧不放松；已知副作用：本地未推送区间 origin/main...HEAD 中 internal/actionpolicy/gate.go、gate_test.go、gate_run_identity_test.go 3 个文件（提交 82db6b7、d35f769、5c2e0a0、f94de08）将变为 Tier-0 触碰 |
| 2026-12-16 | 0.18.50（662e5ee，本地提交未推送；格式补记） | internal/sod/chain.go（deferredInnerCall 解包助手 + deferredInnerName 复用 + mintDeferredInnerToken 仅两处 approve 路径补铸内层凭证）、internal/sod/deferred_executor_token_test.go（新增） | 0.18.50 延迟转发内层凭证补铸：internal/sod/chain.go 只在 approve 裁决（finalize 与人工改判）为 ExecuteExtraTool 内层工具补铸同源四元组一次性凭证，不改任何判定面与放行清单 | 用户按 A-16 明确授权实施本 Tier-0 安全修复卡（修复受管路径 deferred/MCP 工具被 SoD 执行器全量误拒）；影响面：deny/needs_review 不铸、解不出内层名/放行清单内层跳过补铸、内层键不可转让不可重放；回归钉：internal/sod/deferred_executor_token_test.go 全部用例 + 既有 sod_safety_pins_test.go / token_test.go / executor_test.go；回滚 = 单提交 revert。**格式补记**：原 0.18.50 登记在 `:404` 以 `- ` 列表前缀存在，内容完整（日期/版本/文件/理由/批准齐全）但不是表格行、读表时不可见；本行是格式补记、以标准表格行重述，未改写 `:404` 历史行 |
| 2026-12-18 | 0.18.32（SD-2，c16b473，本地提交未推送；补记 2026-12-14 遗漏文件） | intercept/judge_test.go（判官默认定值 60 的配套测试；由 c16b473 触碰，原 `:329` 行只登记了 intercept/intercept.go） | SD-2 判官 ask 超时默认 300→60（Tier-0 例外，沿用 SD-2 原理由：intercept/intercept.go 只把判官 ask 超时默认常量由 300 改为 60，动作默认与任何放行语义不动）；本行只补记 c16b473 触碰的遗漏文件 intercept/judge_test.go，原 `:329` 行未改写 | 用户 2026-12-14 显式确认「存量 300 秒迁移为 60」并授权按 A-16 流程修改 Tier-0 文件（同 SD-2 原登记）；本行为遗漏文件补记，只补登记不改变任何判定，未改写 `:329` 历史行 |
| 2026-12-18 | AUTO-47（82db6b7，0.18.24）、AUTO-48（d35f769，0.18.26）、AUTO-59 A59-2（5c2e0a0）、AUTO-59 A59-4（f94de08）；追溯登记 | internal/actionpolicy/gate.go（82db6b7、d35f769、5c2e0a0）、internal/actionpolicy/gate_test.go（82db6b7、d35f769）、internal/actionpolicy/gate_run_identity_test.go（5c2e0a0、f94de08） | 四个提交按提交标题如实概括：AUTO-47 回放凭证请求级化 + 消费侧全绑定核销（82db6b7）；AUTO-48 回放重新执行完整安全校验（d35f769）；AUTO-59 A59-2 闸核与接线——运行面身份三字段 + checkActionGateWithWorkDir 新入口（5c2e0a0，该提交自述「internal/actionpolicy/gate.go（classify_path 不给 Tier ⇒ 门禁未分类，按 Tier-0 级人工复核纪律对待）」）；AUTO-59 A59-4 补齐 AUTO-59 运行面身份的等价性与并发证据、纯证据卡生产代码零改动（f94de08）。这三个文件被触碰当时 internal/actionpolicy/ 下 classify_path 返回 None（门禁未分类），0.18.69（810909c）起纳入 Tier-0；本行是追溯登记（不追溯拦截） | 用户 2026-12-18 选择「现在就补」把四个目录纳入 Tier-0 时已知并接受这 3 个文件成为区间 Tier-0 触碰；本行为推送前的追溯留痕 |
| 2026-12-18 | 0.18.71（本地提交未推送） | internal/actionpolicy/classify.go（git branch 长旗标删除判定收窄）、internal/actionpolicy/classify_gitbranch_test.go（新增；internal/actionpolicy/ 是整目录 Tier-0，测试文件不豁免）及本登记行 | A-16 Tier-0 例外（0.18.71）：internal/actionpolicy/classify.go 的 git branch 分支用 ContainsAny(t[1:], "dD") 一律按含 d/D 判删除，把 --merged / --no-merged / --edit-description / --sort=-committerdate 等不删除任何东西的长旗标误判为删除动作，导致 agent 被 delete_pending 卡住并浪费人工审批；本卡把长旗标收窄为只认 --delete 及其唯一前缀缩写与一切以 --delete 开头的形态，短旗标 -d/-D 及组合 bundle 行为逐字不变，可证明不漏任何真实删除，不改其它 case 与任何既有测试文件 | 用户 2026-12-18 已按 A-16 显式授权本 Tier-0 卡（卡面明载 A-16 授权）；影响面：只减少非删除长旗标的误判（--merged/--no-merged/--edit-description/--sort 等转非删除），短旗标 -d/-D 与长旗标 --delete 及其全部合法缩写仍判删除（不漏真实删除），不改其它 case 与任何既有测试文件；回滚 = 单提交 revert |
| 2026-12-19 | 0.18.74（本地提交未推送） | internal/actionpolicy/classify.go（case "git" 内既有 branch 腿之后按子命令补齐删除语义识别：rm/clean/push/update-ref/tag/stash/worktree/remote/reset --hard） | A-16 例外（0.18.74）：internal/actionpolicy/classify.go 属 Tier-0 不可变核心；本次仅在既有 git 分支内按子命令补齐删除语义识别（rm/clean/push/update-ref/tag/stash/worktree/remote/reset --hard），方向为只收紧不放松（fail-closed），既有 branch 腿与所有既有判定逐字不变，不修改任何既有测试文件。 | 用户 2026-12-19 已按 A-16 显式授权本 Tier-0 卡（卡面明载 A-16 授权）；仅收紧不放松（fail-closed），既有 branch 腿与所有既有判定逐字不变，不改任何既有测试文件；回滚 = 单提交 revert |
| 2026-12-19 | 0.18.74（本地提交未推送） | internal/actionpolicy/classify_gitdelete_test.go（新增；internal/actionpolicy/ 是整目录 Tier-0，测试文件不豁免） | A-16 例外（0.18.74）：internal/actionpolicy/classify.go 属 Tier-0 不可变核心；本次仅在既有 git 分支内按子命令补齐删除语义识别（rm/clean/push/update-ref/tag/stash/worktree/remote/reset --hard），方向为只收紧不放松（fail-closed），既有 branch 腿与所有既有判定逐字不变，不修改任何既有测试文件。 | 用户 2026-12-19 已按 A-16 显式授权本 Tier-0 卡（卡面明载 A-16 授权）；仅新增确定性测试文件钉住新增各腿正负例与既有 branch 腿零漂移，不改任何既有测试文件；回滚 = 单提交 revert |
| 2026-12-19 | 0.18.75（本地提交未推送） | internal/actionpolicy/classify.go（case "git" 内追加 0.18.74 未覆盖的删除形态：update-ref --stdin、symbolic-ref -d/--delete、replace -d/-D/--delete、notes remove/prune、submodule deinit、remote set-head -d/-D/--delete） | A-16 例外（0.18.75）：internal/actionpolicy/classify.go 属 Tier-0 不可变核心；本次仅在既有 git 分支内补齐 0.18.74 未覆盖的删除形态（update-ref --stdin、symbolic-ref -d、replace -d、notes remove/prune、submodule deinit、remote set-head --delete），方向为只收紧不放松（fail-closed），0.18.74 新增的九条腿与既有 branch 腿逐字不变，不修改任何既有测试文件。 | 用户 2026-12-19 已按 A-16 显式授权本 Tier-0 卡（卡面明载 A-16 授权）；仅收紧不放松（fail-closed），0.18.74 新增九条腿与既有 branch 腿逐字不变，不改任何既有测试文件；回滚 = 单提交 revert |
| 2026-12-19 | 0.18.75（本地提交未推送） | internal/actionpolicy/classify_gitdelete2_test.go（新增；internal/actionpolicy/ 是整目录 Tier-0，测试文件不豁免） | A-16 例外（0.18.75）：internal/actionpolicy/classify.go 属 Tier-0 不可变核心；本次仅在既有 git 分支内补齐 0.18.74 未覆盖的删除形态（update-ref --stdin、symbolic-ref -d、replace -d、notes remove/prune、submodule deinit、remote set-head --delete），方向为只收紧不放松（fail-closed），0.18.74 新增的九条腿与既有 branch 腿逐字不变，不修改任何既有测试文件。 | 用户 2026-12-19 已按 A-16 显式授权本 Tier-0 卡（卡面明载 A-16 授权）；仅新增确定性测试文件钉住六条新腿正负例与 0.18.74/branch 腿零漂移，不改任何既有测试文件；回滚 = 单提交 revert |
| 2026-12-20 | 0.18.79（本地提交未推送） | internal/actionpolicy/classify.go（case "git" 开头新增全局参数前置形态重基块与 gitDeleteLegSubcommands 子命令表）、internal/actionpolicy/classify_gitglobal_test.go（新增；internal/actionpolicy/ 是整目录 Tier-0，测试文件不豁免）及本登记行 | 修复删除闸在 git 全局参数前置形态（git -C / -c / --git-dir / --work-tree / --namespace）下全部删除腿失效的直执行绕过；只增不删，既有腿与既有断言零改动 | 用户已授权（2026-12-18） |
| 2026-12-20 | 0.18.80（本地提交未推送） | internal/actionpolicy/classify.go（case "git" 内新增 restore/checkout/switch/gc/prune/reflog/filter-branch/filter-repo 删除腿与独立二进制 git-filter-repo case，并扩展 gitDeleteLegSubcommands 表）、internal/actionpolicy/classify_gitdiscard_test.go（新增；internal/actionpolicy/ 是整目录 Tier-0，测试文件不豁免）及本登记行 | 补齐删除闸对 git 丢弃与改写类形态的识别（restore 工作区覆盖、checkout --/-f/.、switch -f、gc --prune、prune、reflog expire/delete、filter-branch/filter-repo 与独立二进制 git-filter-repo），并同步扩展 gitDeleteLegSubcommands；只收紧不放松，既有腿与既有断言零改动 | 用户已授权（2026-12-18） |
| 2026-12-20 | 0.18.81（本地提交未推送） | internal/actionpolicy/classify.go（restore 腿旗标扫描在第一个 -- 处停止）、internal/actionpolicy/classify_gitdiscard2_test.go（新增；internal/actionpolicy/ 是整目录 Tier-0，测试文件不豁免）及本登记行 | 修复 restore 腿把 -- 之后的 pathspec 误当旗标导致的漏判（git restore -- -S 会用索引覆盖工作区同名文件、丢弃未提交改动，却因被当成 --staged 而绕过删除闸）；只收紧不放松，其余腿与既有断言零改动 | 用户已授权（2026-12-18） |
| 2026-12-23 | 0.18.99（本地提交未推送） | intercept/intercept.go（`Interceptor` 增 epoch 字段；`New` 注入 `d.InterceptRuleEpoch`；新增 `ruleEpochGate`（1s 节流/TryLock 单飞/2s 读超时/失败保留缓存且日志限频/首次成功保守失效/版本变化才失效）；`rules()` 与 `IsToolEnabled()` 首行调用 `refreshRuleEpoch`。配套新文件 db/schema_intercept_rule_epoch.sql、db/intercept_rule_epoch.go 及测试，和本登记行 | INTERCEPT-EPOCH-1：规则版本 epoch 轮询，仅收紧缓存一致性，不改判定语义——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 显式授权「授权 INTERCEPT-EPOCH-1 的 Tier-0 改动」；影响面：只让外部直接改库后的旧缓存在约 1s 内失效，读失败仍保留旧缓存（不 fail-open 也不 fail-closed 改变判定），60s ticker 保留兜底；规则匹配与裁决逻辑零改动；回滚 = 单提交 revert |
| 2026-12-23 | 0.18.110（本地提交未推送） | internal/sod/chain.go（taskInternalWriteTools 增 get_finding_retest_context / record_finding_retest_result 两行）、internal/sod/mergedgate.go（mergedVerdictWith 增任务内写早返回分支）、internal/sod/retest_internal_write_test.go（新增），及本登记行 | RETEST-SOD-1：复测工具登记任务内写，仅跳过规整与空目标误拒，其余检查照跑——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23「授权通过，后续的东西全部授权，你有全部的权限做」；影响面：旧链跳过 LLM 规整、scope 按构造通过（pass(task_internal_write)），BaselineHit/熔断/额度/tier2/anomaly 与凭证铸造/审计标记全部照跑；合并闸 enforce 同一分支；两个工具由会话身份限定、入参不能指定 finding（域级校验）；残余风险=evidence 自由文本失去 auditor 内容审阅（已登记）；回滚 = 单提交 revert |
| 2026-12-23 | 0.18.111（本地提交未推送） | internal/actionpolicy/classify.go（splitShellChain/tokenizeArgv 改为对 internal/shellcmd 的薄包装，删除本地实现与 isSpaceRune）、internal/shellcmd/parse.go（新增）、internal/shellcmd/parse_test.go（新增），及本登记行 | C-SHL-1：shell 解析器抽到 internal/shellcmd（legacy 语义逐字不变）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：纯抽取，删除语义判定仍走 legacy 语义，TestClassifyShellChainSplit 与全部 actionpolicy 用例保持绿；新包仅依赖标准库；回滚 = 单提交 revert |
| 2026-12-23 | 0.18.114（本地提交未推送） | internal/sodpolicy/baseline.go（新增 BaselineVerdict 与 BaselineHitDetail；BaselineHit 改为包装；只读命令只扫各段 argv[0] 与重定向目标）、guard/guard.go（改用结构化命中并带命令段定位）、internal/sod/chain.go（同）、internal/sodpolicy/baseline_readonly_test.go（新增），及本登记行 | C-BL-1：锁定基线段级化（只读命令参数里的危险词不再命中）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只在「全部命令段严格只读」时豁免参数扫描，执行头与重定向目标照扫，非只读命令与其它工具整串照旧；不放松任何写/破坏动作；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.115（本地提交未推送） | internal/sod/classifier.go（readOnlyCommand 改用 shellcmd.NoWriteSurface；新增 filterOutsideBySegmentReadOnly 并在 Classify 的 outside 豁免处按段过滤）、internal/shellcmd/readonly.go（NoWriteSurface 对已知命令但条件不满足一律拒绝），internal/sod/classifier_segment_test.go（新增），及本登记行 | C-CL-1：只读判定改用共享判定器 + 出界路径按段过滤（只读段豁免，写段与敏感面保留）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只放宽「只读段里只是看一眼的出界路径」，敏感面读取（单独分支）与写段路径保留，非命令工具不变；既有 golden/回归全绿；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.116（本地提交未推送） | intercept/intercept.go（ruleMatches 增只读豁免分支；新增 commandTool/decodedCommandField），intercept/readonly_exempt_test.go（新增），及本登记行 | C-IC-1：内置入参正则规则对全只读命令豁免（自定义规则与非命令工具不变）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅 [内置]+tool_input+regex+命令类工具，且命令经 shellcmd.ReadOnly 严格判定；自定义规则、tool_name 规则、contains 规则、非命令工具全部不变；命令取解码后字段防双重转义绕过；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.117（本地提交未推送） | internal/sodpolicy/baseline.go（新增 SensitiveHitArgs 与 fileConsumingArgs 参数角色表）、internal/sod/classifier.go（出界豁免改用 SensitiveHitArgs）、internal/sod/categories.go（sensitive_read 种类识别改用 SensitiveHitArgs）、internal/sodpolicy/sensitive_args_test.go（新增），及本登记行 | C-CL-2a：敏感面参数位（grep 模式等搜索位不算访问文件，路径参数照判）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只收窄命令类工具的匹配位（cat/head 等全部非旗标参数仍是路径；grep/sed/awk/find 的模式/脚本位跳过）；非命令工具与解析失败退回整串；不放松真实敏感路径读取；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.118（本地提交未推送） | pathguard/shell_indirection.go（shellBases 改为按真实 cd/pushd 段取值，解析失败退回旧正则）、pathguard/tokens.go（新增 roleFilteredTokens/skipRoleArgs），pathguard/tokens_role_test.go（新增），及本登记行 | C-PG-1：pathguard 按 argv 角色判定（cd 只取真实段，搜索模式位不算路径）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：不做只读豁免（读秘密照拦）；只剔除 grep/sed/awk 模式位与 find -name 模式值；cat/head/Read 等文件参数全部保留判定；未知命令全收；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.120（本地提交未推送） | internal/sodpolicy/blockmessage.go（新增 BaselineBlockMessage/MergedGateBlockMessage）、guard/guard.go（基线改用结构化文案；DB 规则拒绝/审批补规则身份）、internal/sod/chain.go（blockMessage 改用结构化模板）、internal/sodpolicy/blockmessage_test.go（新增），及本登记行 | C-MSG-1：拒绝文案结构化（规则/命中/判定面/继续方式），不改任何判定——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：纯文案——首行 `reason_code=` 形态与 note（含被钉目标句）原样保留，裁决/计数/放行语义零变化；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.121（本地提交未推送） | internal/sod/classifier.go（新增 extractHostsForTool 并在 Classify 使用）、internal/sod/chain.go（新增 commandTouchesNetwork；复合与本地豁免两处改用）、internal/sod/classifier_network_segment_test.go（新增），及本登记行 | C-CL-2b：网络目标按段归属（只读搜索段的 URL 不算出网目标）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只剔除「只读且非网络工具段」里的 URL/IP 指示符；curl/wget 等网络工具段与非只读段照旧；解析失败退回整串（宁多判）；非命令工具不变；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.125（本地提交未推送） | intercept/intercept.go（新增 judgeAskTimeoutFloorSecs 与 effectiveJudgeAskTimeout；judgeConfig 读出口收敛），intercept/approval2_timeout_policy_test.go（新增），及本登记行 | APPROVAL-2：judge 禁用时 ask 超时生效值强制 ≥60s 且 deny（不改通用 [10,900] 下界）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只改 judge 配置的读出口生效值（禁用时），落库值与规则/合并闸的超时语义不变；启用时存储值原样（含 2s，既有测试钉住）；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.127（本地提交未推送） | server/sod_api.go（sodCircuitList 去掉逐行 ToolCircuitState，改用行内 state/opened_at 的读时折算；Query 改 QueryContext；非法状态行显式 unknown+degraded 而不是整页 500）、db/sod.go（导出 EffectiveToolCircuitState 纯函数）、server/server.go（writeJSON 先序列化再写头，失败 500 带错误正文），配套测试（db/sod_effective_state_test.go、server/api_response_test.go、server/sod_circuit_aggregate_test.go），及本登记行 | SOD-LATENCY-1：熔断列表去 N+1 并带 context；writeJSON 先序列化再写头（不产生 200 空 body）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：熔断有效状态折算语义逐字不变（同一纯函数），非法状态从整页 500 变为该行 unknown+degraded（不跳过、不视为未熔断）；writeJSON 正常响应逐字节等价（仅多一次 Marshal）；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.137（本地提交未推送） | third_party/norma/tool/webfetch.go、internal/sod/chain.go、internal/sod/webfetch_circuit_test.go（及 agent/chat.go、agent/capture.go、traffic/egress.go 与配套新测试），及本登记行 | WEBFETCH-HEALTH-1：WebFetch 错误分类/可观测性/同代理有界重试/熔断隔离与 chat 无任务门，不改任何 allow/deny 判定——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：internal/sod/chain.go 仅新增 countsTowardToolCircuit/webFetchFailureClass 并用于 PostToolUse，WebFetch 的网络/目标/治理类失败不再喂工具熔断（成功与其它工具行为不变）；third_party/norma/tool/webfetch.go 保留 Error fetching URL 前缀且不默认开启直连兜底、不把 403/407 当可重试、不把 WebFetch 加入 NotGatedTools；traffic/egress.go 只追加 reason_code 与 403 头/提示，allow/deny 逐条不变；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.145（本地提交未推送） | server/trust_rules.go（删除从未被调用的 registerTrustRuleRoutes 死函数），server/route_no_dup_test.go（新增），及本登记行 | DEAD-ROUTE-1：删除零调用的重复路由注册死函数，不改任何生效路由与判定——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：registerTrustRuleRoutes 全仓零调用，其 3 条路由已在 server/server.go:1577-1579 注册，删除后生效路由逐字不变（消除一处误调用即 ServeMux panic 的隐患）；新增静态护栏钉住 553 条路由唯一；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.177（本地提交未推送） | server/sod_feed.go（6 条 SoD 安全指标改统一上抛入口 sodStat，失败即 500），server/sod_feed_err_test.go（新增），及本登记行 | SOD-FEED-ERR-1：SoD 大屏安全计数读失败不得伪装成 0，不改任何判定语义——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅 GET /api/sod/feed 的 6 条统计查询错误从静默 0 改为 500（与同函数 recent/pending 查询口径一致），recent/pending/stats 正常响应逐字节不变；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.192（本地提交未推送） | server/auditor_gate.go（裁决缓存满时随机淘汰改确定性 FIFO，增 order 序队列），server/auditor_cache_fifo_test.go（新增），及本登记行 | AUDIT-CACHE-FIFO-1：裁决缓存淘汰由随机改确定性 FIFO，降熵且稳定命中率，不改裁决 prompt/判定语义——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅 auditor 本地缓存满额淘汰策略（4096 条上限、30min TTL、key 与裁决逻辑不变），失败/命中/过期语义完全一致；回滚 = 单提交 revert |
| 2026-12-24 | 0.18.200（本地提交未推送） | internal/sod/digest.go（CanonicalDigest 增有界确定性 FIFO 记忆化，无缓存核心抽 canonicalDigestUncached），internal/sod/digest_memo_test.go（新增），及本登记行 | CANON-DIGEST-MEMO-1：纯函数有界记忆化，同字节摘要逐字节等价，不改任何审计/凭证绑定语义——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅重复计算相同载荷时的性能缓存（上界 256 项 × 64KiB ≤16MiB，超大载荷直接计算），摘要算法、规范化口径、审计 payload_digest 逐字节不变；可清空缓存或单提交 revert |
| 2026-12-24 | 0.18.201（本地提交未推送） | server/auditor_gate.go（auditor 请求 ctx 注入固定 "auditor" session id），server/auditor_session_cache_test.go（新增），及本登记行 | AUDITOR-SESSION-CACHE-1：仅给 auditor LLM 请求加稳定 session id 以复用网关前缀缓存，不改裁决 prompt/判定语义——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：LLM 请求元数据（session id 恒定为 "auditor"，与 cold_digest 既有做法同源），裁决 prompt、缓存 key、TTL、pass/deny/ask 逻辑逐字不变；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.207（本地提交未推送） | server/auditor_gate.go（稳定 session id 注入移入重试闭包，恢复 runAuditorAttempts(ctx, pol, ...) 白盒契约），server/auditor_session_cache_test.go（同步断言），及本登记行 | AUDITOR-SESSION-PIN-1：仅修 0.18.201 静态契约与真正重试边界，会话 id/裁决语义不变——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：transcript.WithSessionID 从外层 ctx 移到每次重试闭包内的 actx（同一 "auditor" 值），裁决 prompt、重试次数、缓存 key 与判定语义逐字不变；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.217（本地提交未推送） | third_party/norma/llm/provider.go（StreamEvent.ToolSlot）、llm/openai.go、llm/openai_responses.go、llm/accumulate.go、llm/retry.go（nil HTTPClient 兜底）、harness/query.go（多槽并行工具装配）及配套新测试，及本登记行 | TOOL-SLOT-1：并行 tool_calls 按稳定槽键分流交错 argument delta，修错参/空 {} 派发；兜底旧无槽键流行为不变——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅新增事件字段与多路装配，顺序流与无槽键适配器逐字走旧路径；doStream 仅补 nil HTTPClient 默认客户端；不改任何 SoD/出网/审批判定；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.242（本地提交未推送） | scripts/rsi_guard.py（TIER_0_PREFIXES 增 internal/shellcmd/），docs/SECURITY-HARDENING.md、docs/RSI修改标准.md、docs/安全不变量清单.md（同步 13 前缀/29 单文件口径），及本登记行 | TIER0-SHELLCMD-1：internal/shellcmd 被 6 个 Tier-0 判定面直接依赖，纳入硬锁消除无 A-16 放宽只读/删除闸的缺口，并同步三份文档口径——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只收紧路径分类（新增 1 个 Tier-0 目录前缀），不改任何 SoD/ActionGate/egressGate/pathguard 判定逻辑，不新增放行面；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.243（本地提交未推送） | internal/evolution/apiroutes.go、internal/evolution/apiroutes_test.go（删除 9 条零注册零引用的 /api/evolution/* 孤儿路由合同与同义反复自检，保留特权矩阵与 PromoteGate），及本登记行 | AUDIT-DEAD-ROUTES-1：删除 internal/evolution 9 条零注册零引用的孤儿路由合同与同义反复自检，保留特权矩阵与 PromoteGate 不变，仅删死代码——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅删从未在 HTTP mux 注册、前端 0 引用的常量表与对应自检断言，不改任何 SoD/ActionGate/egressGate/pathguard 判定或 phase4 晋升矩阵；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.244（本地提交未推送） | scripts/rsi_guard.py（parse_name_status + strictest_tier，Tier-0 硬锁覆盖 D/R/C 与 -z 非 ASCII 路径），scripts/rsi_guard_bypass_test.py（新增 8 条绕过单测），docs/安全不变量清单.md、docs/RSI修改标准.md、docs/SECURITY-HARDENING.md（同步 13 前缀/29 单文件/自保护单文件口径），及本登记行 | P0-5 rsi_guard 删除与重命名绕过修复：Tier-0 硬锁覆盖 D/R/C 与 -z 路径（A-16 Tier-0 例外）——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只收紧 diff 路径分类（拦 Tier-0 删除/重命名绕过）并同步文档口径，不改任何 SoD/ActionGate/egressGate/pathguard 判定逻辑、不放宽任何放行面；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.247（本地提交未推送） | guard/testmain_test.go、intercept/testmain_test.go、internal/sod/testmain_test.go（显式 DSN 下 TestMain 失败即 exit 1，消除 CI 假绿）、internal/evolution/nochange.go（删 4 个零引用死常量）、docs/RSI修改标准.md（现行 `--enforce --tier 2`/独立 rsi-guard job/13 前缀口径），及本登记行 | A-16 Tier-0 例外（0.18.247）：历史假通过测试门/CI 门与文档漂移修复——5 个 Tier-0 文件仅补 TestMain fail-closed、删零引用死常量与标准口径对齐，不放宽任何安全判定——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅让显式提供 ARTEX_PG_DSN 的测试在库不可达时 fail-closed，以及文档口径与 rsi_guard.py 同步；不改任何 SoD/ActionGate/egressGate/pathguard 判定逻辑；回滚 = 单提交 revert |
| 2026-12-26 | 0.18.248（本地提交未推送） | docs/RSI修改标准.md、docs/SECURITY-HARDENING.md、docs/安全不变量清单.md（同步现行口径/行号/追加登记标题，仅文档校准），及本登记行 | AUDIT-DOC-CALIBRATION-1：同步 Tier-0 文档行号/标题/现行口径与代码一致，仅文档校准不放宽任何安全判定——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅文档口径校准，不改任何 SoD/ActionGate/egressGate/pathguard 判定或脚本规则；回滚 = 单提交 revert |
| 2026-12-26 | 0.18.254（本地提交未推送，补登记精确清单） | internal/sod/chain.go、internal/sod/mergedgate.go、internal/sod/categories.go、server/role_policy.go（对 recentDenied/credCircuit/lowRiskPassBudget/matcherCache 与 roleLaneStage/laneRedeployCounts 加 512 项/1h 与 24h/4096 有界 FIFO+TTL 清理，零判定改动）、internal/sod/memory_bound_test.go（新增），及本登记行 | A-16：MEM-MAP-BOUND-1 仅对 SoD 进程内按任务/指纹/工具键控的 sync.Map 施加 512 项/1h 有界 FIFO+TTL 清理（对齐 digest.go 256×64KiB 纪律），五道闸顺序、fail-closed、一次性凭证四元组核销与「缓存只存规整线索不存裁决」零改动；定向单测证明上界与判定不回归——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅加内存淘汰辅助与测试，不改任何 SoD/ActionGate/egressGate/pathguard 判定逻辑或放行面；回滚 = 单提交 revert |
| 2026-12-26 | 0.18.255（本地提交未推送） | internal/sod/chain.go、internal/sod/mergedgate.go、internal/sod/memory_bound_test.go（安全态 janitor 改为只清 TTL 过期项、绝不按容量淘汰有效期内拒绝标记/熔断态/20 次预算；凭据熔断按活动刷新 TTL），及本登记行 | A-16-MEM-JANITOR-FAILSAFE-1：移除安全态容量 FIFO 淘汰以防有效期内治理拒绝/熔断/预算被提前抹除造成工具熔断或 fail-open，仅保留 TTL 过期清扫与账本上界，五道闸顺序与 fail-closed 语义不变——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只收紧内存淘汰策略（从「可能误删活键」改为「绝不删活键」），不放宽任何授权或审批判定，回滚 = 单提交 revert |
| 2026-12-26 | 0.18.274（本地提交未推送） | server/role_policy.go、server/task_llm.go、agent/provider.go 及配套测试 | A-16-ROLE-POLICY-PARSE-MEMO-1：role_policy 按 settings 原始 JSON 串做 64 项 FIFO 解析 memo，命中仍复核 profile 可用性、热改立即 miss、ParseRolePolicy 形状/引用/决策槽位禁 backup 校验逐字不变；热路径窄联查复用已读 raw，不放宽任何 lane 策略或 SoD/ActionGate/出网闸判定——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：仅缓存 JSON 解析结果（纯性能），回滚 = 单提交 revert |
| 2026-12-26 | 0.18.282（本地提交未推送） | internal/sod/cache.go、internal/sod/fastpath.go、internal/sod/pattern_narrow_test.go | A-16-SOD-PATTERN-NARROW-1：模式键仅对单 URL/单目标载荷生成（多 URL/多主机 fail-closed 交规整器），精确/模式 LRU 分池且键版本升至 v2，五道检查/裁决/一次性凭证/AgentKeyFromContext/快路径拒绝词零改动——此串原样出现在该提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 用户 2026-12-23 全量授权；影响面：只缩窄模式复用、只缓存规整线索不缓存裁决，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.309（本地提交未推送，05d756f） | internal/sod/cache.go、internal/sod/fastpath.go、internal/sod/pattern_narrow_test.go | Step 3 审计 B P1（Tier-0，需 A-16）：PatternKey 此前仅按 tool+host+method 归集且不检查 fastPathDenied，curl 带 -d 与 curl 管道 sh 同键，后者复用干净结果的 AnomalyFlag=false/单意图，绕过 gate.go:306-314 异常审查与 chain.go:799-830 复合动作审查。修法将模式键入口收束至既有确定性快路径白名单（!fastPathDenied + DeterministicFastPath 命中）与单目标约束，并加入纯确定性形态类别分量；危险形态无模式键、模型结论不落模式池。未放宽任何门，五道检查/裁决/一次性凭证/AgentKeyFromContext/否决字符与词表零改动 | 用户 2026-12-23 全量授权；影响面：只收紧模式缓存复用（fail-closed），回滚 = 单提交 revert；**错误校正（0.18.335，D-P2-3，append-only）**：原理由列误填摘要串 `A-16-SOD-PATTERN-SHAPE-1：...`，与 05d756f / b16c7a9 提交信息「Tier-0 例外理由：」行不一致，导致 `--base` 留痕校验判留痕缺失，现校正为逐字一致的实际理由串，历史登记行未删除 |
| 2026-12-27 | 0.18.316（本地提交未推送） | guard/guard.go、internal/sod/chain.go、intercept/deferred_unwrap.go | Step 3 审计 D P1-2（Tier-0，需 A-16）：把既有 UnwrapDeferredName 从 IsToolEnabled 前移至锁定基线与代码常量短路表之前，闭合 PreToolUse("ExecuteExtraTool", {"tool_name":"Bash","params":{"command":"rm -rf /"}}) 绕过 baselineDestructiveRes/platformDenyTools 的洞，并在 SoD ⑤.8 补防御性复查；未新增任何放行通路，解包失败一律回退外层严格判定，五道检查/裁决/凭证四元组零改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只提前解包并收紧拒绝面，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.317（本地提交未推送） | internal/shellcmd/readonly.go、internal/sodpolicy/baseline.go | Step 3 审计 D P1-3（Tier-0，需 A-16）：shellcmd.ReadOnly 的 awk/sed 分支改为 fail-closed 正向白名单，拒 sed e/r/w 与标志 e、awk 管道/重定向/函数调用/多规则，并补基线破坏正则引号/转义覆盖，闭合只读误判绕过锁定破坏基线的洞；不放宽任何既有只读放行，未新增放行通路——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧只读判定与基线扫描，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.318（本地提交未推送） | pathguard/tokens.go、pathguard/pathguard.go、guard/shortcircuit.go、cmd/artex/main.go | Step 3 审计 D P1-6/7（Tier-0，需 A-16）：glob 通配符改保守模式层+实际展开拒绝，启动期与判定期登记实际 jwt.key / ARTEX_MASTER_KEY_FILE 等动态秘密路径；仅增 fail-closed 拒绝面，不移除任何既有拒绝、不改 resolveReal/procSecretMatch、不放宽逃生开关——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧 glob 与动态秘密路径拒绝面，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.319（本地提交未推送） | traffic/egress.go、traffic/traffic.go、netguard/netguard.go | Step 3 审计 D P1-8/9/10（Tier-0 netguard，需 A-16）：ForbiddenIP 黑面统一前置到所有归属/未归属放行分支与拨号守卫（含 DNS 解析 fail-closed，任何 EscapeEnv 都不放开链路本地/元数据）；traffic.sink 兜底回收 CONNECT/SSE/流式错误路径 flow 归属、Close 幂等停代理监听。仅收紧恒拒黑面与句柄回收，不触及 SoD/ActionGate/审批语义——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧 ForbiddenIP 黑面与回收泄漏句柄，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.329（本地提交未推送） | mcphttp/client.go、notify/http.go、netguard/netguard.go、intercept/intercept.go、internal/ingestsanitize/ingestsanitize.go | STEP3 分片 D P2 安全修复（D-P2-7/8/11/12/14）：仅清出网 Transport 的环境代理以让拨号守卫生效、统一通知逃生口单一事实源、拦截规则非法正则/读设置改为 fail-closed 并补 askListener 读锁、外部数据剥离双向控制符；不放宽 ForbiddenIP 恒拒黑面、不改放行判定语义，仅消除静默 fail-open 与数据竞争——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧出网拨号守卫、拦截读失败与注入净化，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.331（本地提交未推送） | pathguard/tokens.go | Step3 二轮安全门 A-P1-1（Tier-0，需 A-16）：修复 0.18.321 glob 保护收窄导致的 cd 后裸名通配漏判（cd /app && cat jwt.ke?），对所有含 glob 元字符片段按 base 做 denyGlobPattern 模式拒绝（不展开目录，避免 SQL count(*) 误伤），仅真实路径形态追加展开校验；只收紧拒绝面，不放宽任何既有拒绝——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只补 glob 模式层拒绝，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.332（本地提交未推送） | internal/sodpolicy/baseline.go | Step3 二轮安全门 A-P1-2（Tier-0，需 A-16）：锁定基线 commandField 原取首个 "command" 键，而执行侧 json.Unmarshal 取末值，重复键载荷 {"command":"echo ok","command":"shutdown -h now"} 绕过破坏基线；改为仅单键时取该值，重复键 fail-closed 回退全文扫描，不放宽任何门——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧重复键基线扫描，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.333（本地提交未推送） | internal/shellcmd/readonly.go | Step3 二轮安全门 A-P1-3（Tier-0，需 A-16）：jq 原在 pureReadOnly 无条件放行，jq -n system("iptables -F") 绕过只读豁免与锁定破坏基线；改为 qj 程序体含 system/input/@uri/env/load/source 等执行/外联/读文件内建时 fail-closed 返回非只读（明确 jq_readonly 白名单方向，保留 jq . 只读形态），不放宽任何门——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧 jq 危险程序判定，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.334（本地提交未推送） | netguard/netguard.go | Step3 二轮安全门 A-P1-4（Tier-0，需 A-16）：netguard.Policy.Transport 原继承 http.DefaultTransport 的 ProxyFromEnvironment，环境代理使 ResolveOnceDialContext/dialControl 只校验代理地址、ForbiddenIP 与受限段守卫看不到真实目标；与 mcphttp/client.go/notify/http.go 同口径显式 clone.Proxy=nil，仅收紧拨号守卫，不放宽任何放行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：禁用环境代理绕过拨号守卫，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.313（本地提交未推送，b16c7a9；补独立登记，0.18.335 D-P2-3） | internal/sod/sod_safety_pins_test.go（安全钉断言对齐模式键 fail-closed 契约：非只读形态与范围变化后必须重新规整、不得命中模式缓存） | Step 3 审计 B P1（Tier-0，需 A-16）：PatternKey 此前仅按 tool+host+method 归集且不检查 fastPathDenied，curl 带 -d 与 curl 管道 sh 同键，后者复用干净结果的 AnomalyFlag=false/单意图，绕过 gate.go:306-314 异常审查与 chain.go:799-830 复合动作审查。修法将模式键入口收束至既有确定性快路径白名单（!fastPathDenied + DeterministicFastPath 命中）与单目标约束，并加入纯确定性形态类别分量；危险形态无模式键、模型结论不落模式池。未放宽任何门，五道检查/裁决/一次性凭证/AgentKeyFromContext/否决字符与词表零改动 | 用户 2026-12-23 全量授权；影响面：仅改 Tier-0 测试断言以对齐 0.18.309 的 fail-closed 契约，不改任何生产判定；与 0.18.309 共用同一实际理由串（b16c7a9「Tier-0 例外理由：」行逐字一致）；回滚 = 单提交 revert |
| 2026-12-25 | 0.18.247（cc9d056，本地提交未推送；理由列错误校正，D-P2-1，append-only） | guard/testmain_test.go、intercept/testmain_test.go、internal/sod/testmain_test.go、internal/evolution/nochange.go、docs/RSI修改标准.md（沿用 :456 历史登记文件清单，本行仅追加逐字理由校正，不删历史行） | A-16 Tier-0 例外（0.18.247）：历史假通过测试门/CI 门与文档漂移修复——4 个 Tier-0 文件仅补 TestMain fail-closed 与标准口径对齐，不放宽任何安全判定——此串原样出现在 cc9d056 提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 错误校正（D-P2-1，append-only）：原 :456 行理由列误写「5 个 Tier-0 文件仅补 TestMain fail-closed、删零引用死常量与标准口径对齐」，与 cc9d056 提交信息「Tier-0 例外理由：」行不逐字一致（提交实际为「4 个 Tier-0 文件仅补 TestMain fail-closed 与标准口径对齐」），导致 `--base` 留痕校验判留痕缺失；本行以逐字一致的实际串独立追加校正，历史登记行未删除；用户 2026-12-23 全量授权 |
| 2026-12-14 | 0.18.36（SD-6，d55c222，本地提交未推送；理由列错误校正，D-P2-1，append-only） | internal/sod/mergedgate.go、internal/sod/mergedgate_lowrisk_test.go（沿用 :336 历史登记文件清单，本行仅追加逐字理由校正，不删历史行） | SD-6 auditor 失败后的确定性低风险放行：internal/sod/mergedgate.go 只为 cat==nil 的兜底加一条默认关的第二档（Tier-0 例外：默认关 + 显式确认标记；只跳过 LLM 裁决、闸门五道检查照跑；命中种类与越界/授权收紧/配额三出口一律不放行；每任务 20 次预算）——同串亦覆盖新增测试 internal/sod/mergedgate_lowrisk_test.go（internal/sod/ 整目录 Tier-0，测试文件不豁免）；登记见 docs/SECURITY-HARDENING.md 例外表 0.18.36 行与 docs/安全不变量清单.md §4。——此串原样出现在 d55c222 提交信息「Tier-0 例外理由：」行，即 `--allow-tier0` 匹配串 | 错误校正（D-P2-1，append-only）：原 :336 行理由列仅摘取到「每任务 20 次预算）」并接「——此串原样出现在...」，与 d55c222 提交信息「Tier-0 例外理由：」行不逐字一致（缺少「——同串亦覆盖新增测试 ... §4。」整段），导致 `--base` 留痕校验判留痕缺失；本行以逐字一致的实际串独立追加校正，历史登记行未删除；用户 2026-12-14 明确批准 |
| 2026-12-27 | 0.18.343（本地提交未推送） | internal/sodpolicy/baseline.go、internal/shellcmd/readonly.go、internal/sod/chain.go | STEP3 三轮安全门 P0-1/P1-1/P1-6（Tier-0，需 A-16）：闭合 JSON \uXXXX 转义/重复键绕过锁定基线、jq -f/外部程序旗标绕过只读判定、BashLocalTaskDir 原始字节绕过范围检查；执行面与基线/范围门统一按 JSON 解码后的 command 判定，重复键/转义等价键/.. 归一越界一律 fail-closed，五道检查、锁定基线与裁决零放宽，仅减少误放行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只按解码后真实命令扫描与收紧只读白名单，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.344（本地提交未推送） | pathguard/pathguard.go、pathguard/tokens.go | STEP3 三轮安全门 P0-2/P1-2（Tier-0，需 A-16）：修复 pathguard 先词法 Clean 再 EvalSymlinks 导致的软链+.. 绕过与 BraceVariants 32 项静默截断绕过；改为内核一致从左到右逐段现形、BraceVariants 超限 fail-closed 保守拒绝，不扩大根目录收敛、不误伤 SQL count(*)，既有拒绝零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧路径现形与花括号截断防线，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.345（本地提交未推送） | traffic/egress.go、traffic/traffic.go、agent/tools_insert.go、intercept/intercept.go | STEP3 三轮安全门 P1-3/P1-7/P1-8/P1-9（Tier-0 intercept，需 A-16）：录制代理上游拨号一次解析并在 Control 强制 ForbiddenIP 恒拒黑面消除 DNS 重绑定窗口；资产闸门读错与文件导入统一 fail-closed；judgeConfig 读错上抛并走 deny 阻断。仅收紧判定与拨号守卫，既有 allow/审批/SoD 语义零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：出网恒拒黑面在拨号时刻生效、资产与判官读错 fail-closed，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.346（本地提交未推送） | internal/actionpolicy/classify.go、internal/ingestsanitize/ingestsanitize.go | STEP3 三轮安全门 P1-4/P1-5（Tier-0 internal/actionpolicy，需 A-16）：补复合 shell（-lc/env -S/命令替换/eval）与多语句 SQL（WITH...DELETE、分号后 DROP/ALTER）删除识别、外部数据消毒前置再做注入扫描；仅收紧 ActionDelete 判定与消毒顺序，不新增放行路径，既有只读语义零改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只增删除识别与消毒前置，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.350（本地提交未推送） | scripts/rsi_guard.py、scripts/rsi_guard_bypass_test.py | STEP3 四轮治理 D-P2：rsi_guard.py --base 例外留痕由单次全区间子串匹配改为逐条校验「Tier-0 例外理由：」行必须逐字登记在 docs/SECURITY-HARDENING.md 且 --allow-tier0 必须是区间理由行之一，闭合一个理由串放行全部 Tier-0 触碰的假通过门禁；补 3 条回归单测（共 10 条），不放宽任何 Tier-0 硬锁，历史 A-16 前的版本/哈希登记行零倒查误伤——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧 --base 例外留痕校验，历史早于 A-16 理由行约定的版本/哈希登记行不倒查；回滚 = 单提交 revert |
| 2026-12-27 | 0.18.354（本地提交未推送） | internal/sodpolicy/baseline.go、internal/sod/chain.go、internal/shellcmd/readonly.go | STEP3 四轮安全门 G1（Tier-0，需 A-16）：闭合 JSON 大小写折叠重复键绕过锁定基线与 B5 范围门、FileToolLocalWrite 未归一 .. 越界写、BashLocalTaskDir 工作区软链别名误豁免、jq --run-tests/--library-path 与未知长旗漏只读旗标、ReadOnly/NoWriteSurface 写语义与解释器写面假无写面；全部改为 fail-closed 收紧，五道检查/锁定基线/裁决零放宽，仅减少误豁免与误放行——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧执行面/基线/范围门与只读判定，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.355（本地提交未推送） | pathguard/pathguard.go、pathguard/tokens.go、guard/shortcircuit.go | STEP3-G2-PATHGUARD-P0P1-1：Step3 四轮安全门 P0/P1 修复（分片 G2，Tier-0）：只收紧 pathguard/pathguard.go、pathguard/tokens.go、guard/shortcircuit.go 的拒绝面，闭合 Grep/Glob 双参数组合、Bash 非整数花括号范围、glob 后回溯与 file:// URI 四类越权，并补 grep -f 文件操作数、/proc/PID/task/TID/entry 与 SetSecretConfigPath 软链别名三项 P2；零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧秘密路径与花括号/glob 拒绝面，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.356（本地提交未推送） | netguard/netguard.go、traffic/egress.go、traffic/traffic.go、mcphttp/client.go | STEP3 四轮安全门 G3 A-P1-5/A-P1-6/A-P2-3（Tier-0 netguard，需 A-16）：闭合拨号守卫未承接域名解析环回禁令、外部上游代理热切换绕过 ForbiddenIP 恒拒黑面、CheckRedirect 未比 scheme 致 https→http 同源降级外带 Authorization；拨号前统一解析+黑面+环回判据、外部代理路径对真实目标与代理地址 fail-closed 校验、重定向拒绝协议降级并剥离非 https 凭据头，不放宽任何既有 allow/deny 与逃生口语义——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧拨号与重定向守卫，本机靶场字面量与既有 allow 语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.357（本地提交未推送） | server/sod_categories_api.go、db/scope.go、db/config.go、db/schema_personal.sql、db/sod_categories.go、server/personal_delegation.go | STEP3 四轮 C-P1-1/3/4/5（Tier-0 server/sod_categories_api.go，需 A-16）：统一 SoD 范围 URL 先截 /?# 再取 @ 归一化顺序；SaveProfile 两条 UPDATE 补写 base_urls 并删死代码；委派状态机与建议采纳改事务行锁/pending CAS 消除并发绕过、孤儿种类与假成功；仅收紧一致性与并发语义，不削弱安全闸门命中——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只统一归一化/事务 CAS/列写入，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.365（本地提交未推送） | db/crypto.go | STEP3 四轮 C-P2-18（Tier-0 db/crypto.go，需 A-16）：仅把注释中对已删除死函数 reencryptProfileKey 的引用更新为现行 renameProfilePreservingKeyTx 同事务按旧名解密/新名重加密口径，不改任何加解密逻辑、密钥派生或 AAD 语义，不放宽任何门——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：注释-only，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.354（dd98746，理由列尾缀重复校正，STEP3-5 D-P3，append-only） | 沿用原登记行文件清单，本行仅追加逐字理由校正，不删历史行 | STEP3 四轮安全门 G1（Tier-0，需 A-16）：闭合 JSON 大小写折叠重复键绕过锁定基线与 B5 范围门、FileToolLocalWrite 未归一 .. 越界写、BashLocalTaskDir 工作区软链别名误豁免、jq --run-tests/--library-path 与未知长旗漏只读旗标、ReadOnly/NoWriteSurface 写语义与解释器写面假无写面；全部改为 fail-closed 收紧，五道检查/锁定基线/裁决零放宽，仅减少误豁免与误放行——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 校正（D-P3）：原登记行理由列重复拼接尾缀两遍，与提交理由行不逐字相等；本行以单次尾缀的精确串独立追加校正，历史行未删改；用户 2026-12-23 全量授权 |
| 2026-12-27 | 0.18.355（d79a7d4，理由列尾缀重复校正，STEP3-5 D-P3，append-only） | 沿用原登记行文件清单，本行仅追加逐字理由校正，不删历史行 | STEP3-G2-PATHGUARD-P0P1-1：Step3 四轮安全门 P0/P1 修复（分片 G2，Tier-0）：只收紧 pathguard/pathguard.go、pathguard/tokens.go、guard/shortcircuit.go 的拒绝面，闭合 Grep/Glob 双参数组合、Bash 非整数花括号范围、glob 后回溯与 file:// URI 四类越权，并补 grep -f 文件操作数、/proc/PID/task/TID/entry 与 SetSecretConfigPath 软链别名三项 P2；零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 校正（D-P3）：原登记行理由列重复拼接尾缀两遍，与提交理由行不逐字相等；本行以单次尾缀的精确串独立追加校正，历史行未删改；用户 2026-12-23 全量授权 |
| 2026-12-27 | 0.18.356（4f5f83f，理由列尾缀重复校正，STEP3-5 D-P3，append-only） | 沿用原登记行文件清单，本行仅追加逐字理由校正，不删历史行 | STEP3 四轮安全门 G3 A-P1-5/A-P1-6/A-P2-3（Tier-0 netguard，需 A-16）：闭合拨号守卫未承接域名解析环回禁令、外部上游代理热切换绕过 ForbiddenIP 恒拒黑面、CheckRedirect 未比 scheme 致 https→http 同源降级外带 Authorization；拨号前统一解析+黑面+环回判据、外部代理路径对真实目标与代理地址 fail-closed 校验、重定向拒绝协议降级并剥离非 https 凭据头，不放宽任何既有 allow/deny 与逃生口语义——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 校正（D-P3）：原登记行理由列重复拼接尾缀两遍，与提交理由行不逐字相等；本行以单次尾缀的精确串独立追加校正，历史行未删改；用户 2026-12-23 全量授权 |
| 2026-12-27 | 0.18.357（ab8d89f，理由列尾缀重复校正，STEP3-5 D-P3，append-only） | 沿用原登记行文件清单，本行仅追加逐字理由校正，不删历史行 | STEP3 四轮 C-P1-1/3/4/5（Tier-0 server/sod_categories_api.go，需 A-16）：统一 SoD 范围 URL 先截 /?# 再取 @ 归一化顺序；SaveProfile 两条 UPDATE 补写 base_urls 并删死代码；委派状态机与建议采纳改事务行锁/pending CAS 消除并发绕过、孤儿种类与假成功；仅收紧一致性与并发语义，不削弱安全闸门命中——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 校正（D-P3）：原登记行理由列重复拼接尾缀两遍，与提交理由行不逐字相等；本行以单次尾缀的精确串独立追加校正，历史行未删改；用户 2026-12-23 全量授权 |
| 2026-12-27 | 0.18.366（本地提交未推送） | scripts/rsi_guard.py、scripts/rsi_guard_bypass_test.py、.github/workflows/ci.yml | STEP3 五轮治理 D-P2/P3（Tier-0 scripts/rsi_guard.py，需 A-16）：registered_tier0_reasons 改为解析 A-16 表格第 4 列剥离惯例尾缀后的精确理由集合，消除全文子串匹配让已登记理由前缀放行的弱化；CI biome 同步 precommit 删文件过滤与数组传参；补前缀拒绝回归单测，不放宽任何 Tier-0 硬锁——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧理由逐字匹配与 CI 前端 lint 口径，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.367（本地提交未推送） | pathguard/pathguard.go、pathguard/tokens.go、guard/shortcircuit.go、internal/sod/chain.go、internal/shellcmd/readonly.go、intercept/intercept.go | STEP3-G1-A-PATHGUARD-P0P1P2-1：Step3 五轮 A 分片 P0/P1/P2 安全门修复（分片 M1，Tier-0，含新增 A-P1-3 与 resolveExistingPrefix 回归修复，需 A-16）：三入口统一按 EqualFold 折叠归一 JSON 顶层键并 fail-closed 拒重复/转义等价键，闭合 Grep/Glob 双参数绕过；补 /proc/<pid>/{task,fd} 祖先与 "/proc/" 边界判定；FileToolLocalWrite 词法前缀后再按最长存在前缀 EvalSymlinks 现形并改段级 .. 判定同时修 resolveExistingPrefix 在 "/" 根的前缀拼接回归；shell_send 移出只读豁免面并守门实际执行字段，阻断伪装 command 跳过内置破坏性规则；补 sort --o/--out 缩写带 =value 写语义、解释器名单与内联重定向/管道写面；收窄宽根一刀切拒并让短路表 BraceVariants 溢出走保守 globCouldMatch，恢复普通 *.go 宽根检索而不放松 P0-3 双参数组合；零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧折叠键/软链/只读豁免与修复 "/" 根前缀拼接回归，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.367（30930dc，理由列尾缀校正，STEP3-6 D-P1，append-only） | 沿用 :490 历史登记文件清单，本行仅追加逐字理由校正，不删历史行 | STEP3-G1-A-PATHGUARD-P0P1P2-1：Step3 五轮 A 分片 P0/P1/P2 安全门修复（分片 M1，Tier-0，含新增 A-P1-3 与 resolveExistingPrefix 回归修复，需 A-16）：三入口统一按 EqualFold 折叠归一 JSON 顶层键并 fail-closed 拒重复/转义等价键，闭合 Grep/Glob 双参数绕过；补 /proc/<pid>/{task,fd} 祖先与 "/proc/" 边界判定；FileToolLocalWrite 词法前缀后再按最长存在前缀 EvalSymlinks 现形并改段级 .. 判定同时修 resolveExistingPrefix 在 "/" 根的前缀拼接回归；shell_send 移出只读豁免面并守门实际执行字段，阻断伪装 command 跳过内置破坏性规则；补 sort --o/--out 缩写带 =value 写语义、解释器名单与内联重定向/管道写面；收窄宽根一刀切拒并让短路表 BraceVariants 溢出走保守 globCouldMatch，恢复普通 *.go 宽根检索而不放松 P0-3 双参数组合；零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 校正（D-P1）：:490 理由列尾缀仅一次，而 30930dc 提交理由行含尾缀一次，逐条精确理由集合校验剥去登记列尾缀后失配，致 --base CI 例外通道死锁；本行按既有校正口径追加尾缀两遍的独立行（剥最后一处后与提交行逐字相等），历史行未删改；用户 2026-12-23 全量授权 |
| 2026-12-27 | 0.18.377（本地提交未推送） | intercept/intercept.go、pathguard/pathguard.go、pathguard/tokens.go、guard/shortcircuit.go、internal/shellcmd/readonly.go | STEP3-6R-A-P0P2-P1：Step3 六轮 A 分片 2 P0 + 2 P2 安全门修复（分片 P1，Tier-0，需 A-16）：闭合 intercept 只读豁免按精确键取值与执行侧 EqualFold 折叠/后值覆盖不一致的绕过、pathguard 与短路表递归根 "/" 的 "//" 前缀失配与组合候选丢根、globCouldMatch 收窄致秘密目录前段通配+新文件名写面漏判，以及固定名单漏掉版本化解释器内联写面；统一折叠重复键/解析异常 fail-closed 不豁免、根 "/" 覆盖全部分支与过滤位保守判定、字面前缀切入秘密目录段即拒、版本化解释器一律走既有脚本写面正则，纯读形态与非根宽根检索口径不变，零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧折叠键/根边界/秘密目录与解释器写面判定，纯读与非根宽根口径不变，回滚 = 单提交 revert |

| 2026-12-27 | 0.18.380（本地提交未推送） | docs/RSI修改标准.md | STEP3 七轮治理 D-P3（Tier-0 docs/RSI修改标准.md，需 A-16）：仅把绕过回归单测数由 8 校准为 11、A-16 例外口径同步为「Tier-0 例外理由：」行逐字登记与 CI 逐条精确校验，不改任何 Tier-0 安全判定或门禁行为——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：文档口径校准-only，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.382（本地提交未推送） | pathguard/tokens.go、pathguard/pathguard.go、guard/shortcircuit.go、internal/shellcmd/enhanced.go、internal/sodpolicy/baseline.go | STEP3 七轮 A 分片 P0 + P2（分片 S1，Tier-0，需 A-16）：闭合 shell 重定向目标漏判——pathguard.roleFilteredTokens 与 sodpolicy.fileConsumingArgs 同源补收 parseSegment 剥离的非无害设备重定向目标，使动态登记秘密与宿主敏感面在读写重定向下仍走既有拒绝与敏感面判定，排除 /dev/null 等无害设备；修复根 "/" 无条件拒令过滤位分支成死代码的问题——无文件过滤位仍保守拒根，带过滤位的 Grep/Glob 根 "/" 交由 RootSearchFilterHitsSecret/RootFilterHitsProc 仅当过滤位可能命中秘密或 /proc 凭据入口时拒，短路表同步 proc 过滤口径，恢复 *.go 良性根搜索且 PRIVATE KEY/jwt.key 必拒；不放宽任何既有拒绝、不新增无害设备误伤、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧重定向目标/根过滤/折叠键识别，无害设备与只读口径不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.383（本地提交未推送） | internal/actionpolicy/classify.go | STEP3 七轮 A 分片 P1 A7-P1-1（Tier-0 internal/actionpolicy，需 A-16）：闭合 actionpolicy.textField 精确键 + 首值优先与执行侧 EqualFold 折叠/后值覆盖不一致导致的删除审批闸绕过；改为按 Token 流解码 \uXXXX 等价键并以 strings.EqualFold 折叠统计所有顶层命令/查询键，重复折叠键 fail-closed 返回原文+全部折叠键解码值复合串交 classifyShell/classifySQL 严格识别，单键（含仅大写/转义键）取解码值与执行侧一致；仅收紧删除识别，只读 SQL/echo 字面文本与既有元数据回落语义不变，零新增放行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧重定向目标/根过滤/折叠键识别，无害设备与只读口径不变，回滚 = 单提交 revert |

**0.18.366/0.18.377 区间归属设计取舍（D-P3-4，登记说明）：** `--base` 校验逐条核对区间每个「Tier-0 例外理由：」行是否逐字登记，并要求 `--allow-tier0` 是其中一条；因 0.18.50–0.18.68 间存在 15 个早于理由行约定的历史 Tier-0 触碰提交（已由各自版本/哈希登记行覆盖），暂不做「每个触碰提交必须自带理由行」的逐提交归属硬绑定，以避免长区间 CI 误报。新增 Tier-0 触碰按 A-16 流程必须在本提交「Tier-0 例外理由：」行留痕并逐字登记（本说明不改变任何门禁判定）。
| 2026-12-27 | 0.18.386（本地提交未推送） | scripts/rsi_guard.py、docs/RSI修改标准.md | STEP3 八轮治理 D-P2/P3（Tier-0 scripts/rsi_guard.py、docs/RSI修改标准.md，需 A-16）：登记列与提交理由行两侧同等循环剥离惯例尾缀，消除单次尾缀登记死锁与历史双尾缀校正依赖；--staged 输出区分留痕将在 CI --base 校验；补对称尾缀回归单测（12 条）并校准标准文档现行口径，不放宽任何 Tier-0 硬锁或精确理由校验——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：登记列与理由行对称规范化与 --staged 输出口径，精确性零放宽，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.387（本地提交未推送） | pathguard/pathguard.go、guard/shortcircuit.go、internal/shellcmd/readonly.go、internal/sodpolicy/baseline.go | STEP3 八轮 A 分片 2 P0 + 1 P1 + 1 P2（分片 T1，Tier-0，需 A-16）：闭合根 "/" 正向窄过滤位可直读目录型秘密下未登记文件（如 /app/data/traffic/_ca/*.pem）的绕过——恢复递归根 "/" 与 denyReason 无条件 fail-closed，停用 RootSearchFilterHitsSecret/RootFilterHitsProc 末段推算，同步短路表口径，明确以拒绝良性根搜索为安全优先取舍并取代 0.18.382 登记中的根过滤放行分支；闭合 Grep glob 否定式与 type 追加并集绕过——递归过滤位并入 type（未知类型 *.<typ>）、以 ! 开头否定 glob 视为无有效收窄过滤并保守拒，补目录型秘密下真实文件名枚举判定；闭合 shellcmd.ReadOnly/NoWriteSurface 把 >&file 当 fd 复制的误放行，改为复用 IsHarmlessRedirTarget；闭合 sodpolicy.fileConsumingArgs 漏 grep -f/--file/-fFILE 文件操作数的敏感面漏判，与 pathguard skipRoleArgs 同口径；全部仅收紧判定、零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：根 "/" 与否定 glob/type 一律 fail-closed，>&file 与 grep -f 收紧，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.390（本地提交未推送） | docs/RSI修改标准.md | STEP3 九轮治理 D-P3（Tier-0 docs/RSI修改标准.md，需 A-16）：绕过回归单测数由 11 校准为 12，并把 PR 基线解析失败 fail-closed 与 push/tag 无区间响亮跳过的语义拆开写明，不改任何 Tier-0 安全判定或门禁行为——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：文档/CI 标签校准-only，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.391（本地提交未推送） | internal/shellcmd/readonly.go、internal/shellcmd/step3_9_regression_test.go、pathguard/pathguard.go、pathguard/step3_9_regression_test.go | STEP3 九轮 A 分片 P1 + P2（分片 V1，Tier-0，需 A-16）：闭合 NoWriteSurface 在 readonlyArgv 快路径提前 continue 绕过 redirsHarmless 的 P1 假无写面，改为与 ReadOnly 同序先判重定向写面，使 cat /etc/hosts >&/tmp/pwn、sort a >&/tmp/pwn、git log >&/tmp/pwn 均判有写面且 2>&1/>&2 无害 fd 复制口径不变；修复 SearchFilterHitsSecretDir 把 secretRoots 中 4 个文件型秘密条目当目录枚举致 os.ReadDir ENOTDIR fail-closed 误拒宽根良性检索的 P2 误拒，枚举前按 os.Stat().IsDir() 仅保留目录型条目（非 ENOENT 的 stat 失败仍 fail-closed），文件型秘密仍由 searchComboCandidates + denyGlobPattern/globCouldMatch 严格覆盖、根 "/" 仍无条件拒绝；补两包定向回归断言；只修判定顺序与枚举口径，零新增放行、零逃生开关改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只修 NoWriteSurface 顺序与目录型秘密枚举口径并补定向断言，零新增放行，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.394（本地提交未推送） | internal/sod/fastpath.go、internal/shellcmd/readonly.go、internal/sod/mergedgate.go | STEP3 十轮 A 分片 P1 + 2 P2（分片 Z1，Tier-0，需 A-16）：闭合 internal/sod/fastpath.go jsonStringField 精确键取值与执行侧 EqualFold 折叠/后值覆盖不一致致大小写折叠或 \uXXXX 转义等价键构造的假命令/假 URL 命中确定性快路径跳过 LLM 规整并污染 TargetHint 与模式键、internal/shellcmd/readonly.go NoWriteSurface 的 readonlyArgv 快路径漏判 HasSubst/HasHeredoc 致命令替换/heredoc 出界写被误判无写面、以及 internal/sod/mergedgate.go enforce 态多 host 只取 cls.Hosts[0] 构造单目标 TargetHint 致其余 host 绕过范围判定；快路径改为与 pathguard.FoldedInputMap 同口径的顶层折叠计数并对重复/转义等价键或别名共存 fail-closed 返回空串、不命中快路径且不生成模式键，NoWriteSurface 补替换/heredoc 硬前提，多 host 降级既有 auditor/人工裁量并带全量 host 审计标记；仅收紧判定，不放宽任何既有快路径放行、SoD 五道检查、engagement 复核与审计链——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：快路径折叠键 fail-closed、NoWriteSurface 硬前提与多 host 降级审计，零新增放行，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.400（本地提交未推送） | internal/sod/classifier.go、internal/sod/mergedgate.go、internal/sod/classifier_golden_test.go | STEP3 十一轮 A 分片 P1 + P2（分片 AB3，Tier-0，需 A-16）：闭合情报源首链 + 其余非情报源 host 借 priority=80「情报源GET」pass 种类短路范围判定与多 host 降级的绕过，以及默认生产种类表下多 host 被「出网新主机」种类提前接走致 multi_host_target 全量 host 审计标记丢失、auditor pass+AnomalyFlag 的 review 检查在 c.record 前未并入事后追加标记的洞；分类器改按 allIntel(hosts) 校验全部主机，合并闸在 pass/auditor/hard_deny/ask 出口统一贴全量 host 标记并对多 host 降级既有 auditor/人工裁量，enforceGate review 出口先合并 d.markers 再 record；仅收紧判定与审计留痕，单目标情报源放行语义、五道检查、锁定基线、配额与凭证哈希链零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：allIntel 多 host 收口与全量 host 审计标记，单目标情报源语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.404（本地提交未推送） | internal/sod/classifier.go、internal/sod/mergedgate.go、pathguard/tokens.go、guard/shortcircuit.go | STEP3 十二轮 A 分片 2 P1 + 1 P2（分片 AD1，Tier-0，需 A-16）：闭合 DNS/whois 前导命令混合非情报源出网借 priority=80「DNS与whois查询」pass 短路范围门、braceAlts 逗号备选 >16 项静默丢弃致平台凭据读绕过，并收敛 pass 种类多 host 一刀切降级对资产库写入/finding 登记等平台内写的误拒；分类器按 allIntel 收口并清 DNSQuery 形态标志以断开 RecognizeDNSWhois pass、逗号备选超限改 overflow=true 走 ConservativeGlobHitsSecret fail-closed、多 host 降级仅作用于出网类 pass 且非出网 pass 仍贴全量 host 审计标记；仅收紧绕过面并修误拒，单目标情报源语义、五道检查、锁定基线、凭证哈希链与逃生开关零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：DNSQuery 按 allIntel 收口、花括号溢出 fail-closed、多 host 降级收敛出网类 pass，零新增放行，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.409（本地提交未推送） | internal/shellcmd/enhanced.go、internal/shellcmd/readonly.go、internal/shellcmd/step3_13_regression_test.go | A-16 合并登记 A13-P1-1 + A13-P1-2（Step3 十三轮 A 分片 2 / AG1 / Tier-0）：两处均属 shellcmd 解析/只读白名单的 fail-open 缺口，共同导致 outside_write 门被假只读绕过——parseSegment 仅整 token 匹配重定向符，漏拆紧贴式 word>/path（cat /etc/hosts x>/etc/cron.d/pwn 得 Redirs=[]、ReadOnly=true）；tar 只读分支仅拒写模式，放过 -I/--use-compress-program/--to-command 及未知长短旗（借压缩程序执行任意命令）。统一收口为引号/转义感知的重定向拆分（前缀入 argv、目标入 Redirs）与 tar fail-closed 只读模式/旗标白名单，仅收紧、不新增任何放行，保留引号字面 > 与常规只读 tar -tf/-tzf 口径；新增 step3_13_regression_test.go 定向断言——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：紧贴重定向拆分与 tar fail-closed 白名单，常规只读口径不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.414（本地提交未推送） | internal/shellcmd/enhanced.go | STEP3 十三轮回归修复（Tier-0 internal/shellcmd/enhanced.go，需 A-16）：修正 0.18.409 splitSegmentTokens 的三处解析回归——重定向操作符后空白先 flush 致目标为空且落入 argv、引号字符未剥离与 TokenizeArgvLegacy 口径不一致、2>&1 的 fd 未剥离；仅恢复既有解析契约并保持紧贴式 word>/path 拆分与 fail-closed 判定——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只修解析器空白/引号/fd 剥离回归，紧贴重定向 fail-closed 不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.415（本地提交未推送） | internal/shellcmd/readonly.go、internal/shellcmd/step3_13_regression_test.go | STEP3 十四轮 A-P0 回归修复（Tier-0 internal/shellcmd/readonly.go，需 A-16）：0.18.414 恢复未闭合引号返回 nil argv 后，ReadOnly 空 argv 分支漏检 HasSubst/HasHeredoc 致 $(rm -rf ... $'a\'b') 假只读；与 NoWriteSurface 同口径在空 argv 分支补替换/heredoc 硬拒并补定向回归断言，零新增放行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：空 argv 段补 HasSubst/HasHeredoc 硬前提并补回归断言，零新增放行，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.423（本地提交未推送） | internal/shellcmd/readonly.go、internal/sodpolicy/baseline.go、internal/sod/classifier.go | STEP3 十五轮 A 分片 2（分片 AK1，Tier-0，需 A-16）三项合并登记 A15-P1-1 / A15-P1-2 / A15-P2-3：同一裁决链（shellcmd.ReadOnly/NoWriteSurface → sodpolicy 锁定基线 → sod.Classify httpNotGetRe）的「只读/方法白名单欠完备」同类缺陷——sort 漏 --compress-program/-T、date 无条件只读放行 -s/--set=、curl 方法正则漏 --request= 与 --req= 贴值——均使外部程序执行、越界目录写、系统时钟写或 HTTP 写方法绕过锁定基线与 SoD 人工裁决，属同级且仅做 fail-closed 收紧、不放宽既有只读形态，覆盖 internal/shellcmd/readonly.go、internal/sodpolicy/baseline.go、internal/sod/classifier.go 三个 Tier-0 文件，一并纳入 A-16 回归验证——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：sort/date 白名单与 curl 写方法正则 fail-closed 收紧，常规只读与 GET 形态不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.429（本地提交未推送） | internal/sodpolicy/baseline.go、internal/sod/classifier.go、internal/shellcmd/readonly.go、internal/shellcmd/step3_16_regression_test.go | STEP3-16 A 分片 P1-1/P2-1/P2-2 并入同一 A-16 Tier-0 例外登记（4 文件：internal/sodpolicy/baseline.go、internal/sod/classifier.go、internal/shellcmd/readonly.go、internal/shellcmd/step3_16_regression_test.go）：A15-P1-2/A15-P2-3 收紧 curl 写方法与 sort/date 逐旗白名单后，方法值带引号仍同时穿透锁定基线与 httpNotGetRe（情报源白名单 priority=80 pass 自动放行 DELETE），而 -S/--buffer-size/--parallel/--rfc-3339 等纯只读带值旗被误拒；本次两处方法正则统一允许方法值前后引号、sort/date 仅补明确无写/无执行面带值旗并保持正确值消费，所有写/执行面旗与未知旗继续 fail-closed，并新增跨三层定向回归断言。只收紧绕过面、只放行已证实纯只读旗，故与 A-16 同批登记、不改变既有安全边界——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：方法引号收口、纯只读带值旗白名单与三层回归断言，写/执行面旗零放宽，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.436（本地提交未推送） | internal/sodpolicy/baseline.go、internal/sod/classifier.go、internal/shellcmd/step3_17_regression_test.go | A-16 例外（STEP3 十七轮 A 分片 2 P1，分片 AS1，Tier-0）：internal/sodpolicy/baseline.go、internal/sod/classifier.go、internal/shellcmd/step3_17_regression_test.go 同属 curl 写方法/写面识别链；本次仅在既有 A-16 基线上补齐 Shell 引号/转义/拼接绕过（$DELETE、--request=$PUT、"DE"LETE、D\ELETE）与 -d/-F/-T 贴值漏判——shellcmd.Parse 成功时从解码 argv 识别 curl 写方法/写面旗并并入 BaselineHitDetail 与 sod.Classify 的 TargetWrite/HTTPGet 判定，原始串正则同步补 $... 与相邻引号片段的保守兜底；只收紧不放松，curl -f/--fail 与纯 GET 语义不变，新增跨三层定向回归断言，合并登记于同一 A-16 例外——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：curl argv 级写方法与贴值写面识别及三层回归断言，纯 GET/-f 不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.445（本地提交未推送） | internal/shellcmd/parse.go、internal/shellcmd/enhanced.go、internal/shellcmd/readonly.go、internal/shellcmd/step3_19_regression_test.go | STEP3 十九轮独立审计 P0-1 词法层（Tier-0，需 A-16）：internal/shellcmd/parse.go、internal/shellcmd/enhanced.go、internal/shellcmd/readonly.go、internal/shellcmd/step3_19_regression_test.go 四文件同属 shell 词法层/只读判定链；两套 tokenizer 共用 decodeAnsiCQuoted 补齐 $... ANSI-C 引用（\xHH/\uHHHH/\UHHHHHHHH/\OOO/\cX/\\/\'/\" 与 \n/\t 等）解码并把 $"..." 按双引号处理，使 argv 与执行面 bash -c 一致、闭合 cat $.../jwt\x2ekey 三层凭据护栏失配；Segment 新增 HasAnsiC 且命中即由 ReadOnly/NoWriteSurface 一律 fail-closed（ansi_c_quoting），分段器同步保护 $... 内的转义单引号与不闭合形态，并修正紧贴重定向「仅整词全数字才当 fd」（cat file1>out 不再削成 file）；只收紧不放宽任何既有只读形态，新增双 tokenizer、只读/无写面及重定向边界定向断言——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧词法/凭据/删除/方法判定并补定向断言，既有只读与放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.446（本地提交未推送） | pathguard/pathguard.go、pathguard/tokens.go、guard/shortcircuit.go | A-16 Tier-0（P0-1 凭据护栏层 / ANSI-C 引用同源解码）：Bash $.../$"..." 在执行前还原 \xHH/\uHHHH/\OOO 等转义，原串经 resolveLeftToRight 按不存在路径字面拼回且不命中秘密清单，宽松正则字符类亦不含 \/$，导致 cat $.../jwt\x2ekey 及同族 .env/config.json//proc/self/environ 在字符串预筛、glob 保守判定与真实路径解析层出现同源绕过；将 internal/sodpolicy/baseline.go:curlDecodeValue 口径下沉为 pathguard/tokens.go:AnsiCQuoteSources 共用就地解码扫描源，统一并入 CheckInputPaths/tokenCandidates/denyGlobPattern/checkGlobPath、pathguard/pathguard.go:Check 与递归搜索根、以及 guard/shortcircuit.go 主/宽松正则与 globCredentialHit，三文件四层同源拒绝，普通 $ 文本零误伤；与词法层及 ReadOnly fail-closed 同属 Tier-0 控制面凭据防绕过登记——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧词法/凭据/删除/方法判定并补定向断言，既有只读与放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.447（本地提交未推送） | internal/actionpolicy/classify.go、internal/actionpolicy/step3_19_regression_test.go、internal/sod/mergedgate_lowrisk_test.go | fix(actionpolicy)：ANSI-C 引用解码 argv 与删除腿对齐（STEP3-19 P0-2，Tier-0，A-16）：与 P0-1（internal/shellcmd ANSI-C 词法解码与 HasAnsiC fail-closed）同一根因、同一删除审批绕过链，必须同轮原子落地：分类面 classifyShell/classifyArgv 复用 shellcmd.Parse 解码 argv，使 git branch $...-D main / $...git branch -D main / git tag $...-d v1 / $...git clean -fd 在 ClassifyAction 命中 ActionDelete 并由 DeleteApproval 人工审批，消除「既非删除、又只读」双重放行；textField 折叠键 fail-closed 与纯只读语义零改动，新增 internal/actionpolicy/step3_19_regression_test.go 定向留痕与 internal/sod/mergedgate_lowrisk_test.go 情报源前提校准——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧词法/凭据/删除/方法判定并补定向断言，既有只读与放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.448（本地提交未推送） | internal/sodpolicy/baseline.go、internal/sod/classifier.go、internal/shellcmd/step3_17_regression_test.go | Step3 十八轮 A 分片 2（A18-P1-1 / P1-2 / P2-1 / P2-2，Tier-0）：internal/sodpolicy/baseline.go、internal/sod/classifier.go、internal/shellcmd/step3_17_regression_test.go 三个 Tier-0 文件同属 curl 写面与 HTTP 方法识别的单一裁决链（guard 锁定基线 → sod 分类器 → shellcmd/跨三层回归），本轮补齐 --json 写面、替换构造动态方法 fail-closed 与 -T4 短旗外溢收口并补 shellcmd 层直测，仅收紧写/破坏面、不改放行口径，与 A17 同链增量合并计入同一 A-16 Tier-0 例外登记——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：只收紧词法/凭据/删除/方法判定并补定向断言，既有只读与放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.458（本地提交未推送） | attachment/convert.go、db/nuclei.go、server/nuclei_api.go、db/sod.go、internal/sod/chain.go | STEP3 独立审计 P1-11（Tier-0 internal/sod/chain.go，需 A-16）：SoD once 人工改判凭据消费改为原子占用（0 行 fail-closed）并传播错误、同步 use_count/last_used_at，消除先 SELECT 后 DELETE 非原子双放凭证与调用处吞错，五道检查/裁决与一次性凭证四元组核销零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：once 人工改判凭据原子占用与计数，裁决与四元组核销零放宽，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.459（本地提交未推送） | third_party/norma/llm/openai_responses.go、third_party/norma/harness/query.go、third_party/norma/llm/tool_slot_test.go | STEP3 独立审计 P1-14（Tier-0 third_party/norma/llm/openai_responses.go，需 A-16）：统一 Responses 流 start 与 delta 的 TOOL-SLOT-1 槽键（item.id 优先、缺失一致回退 output_index）并保留 call_id 作 ToolID，消除槽键错配致工具入参以空 {} 派发与转录分叉；harness 侧补未匹配槽 delta 缓冲与告警，仅收紧不新增放行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：Responses 工具槽键统一与孤儿 delta 兜底，ToolID/结果配对语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.461（本地提交未推送） | agent/worker.go、agent/chat.go、agent/planner.go、internal/sod/classifier.go | STEP3 独立审计 P1-15（Tier-0 internal/sod/classifier.go，需 A-16）：tempPrefixes 收窄为仅 /tmp/，取消对 /app/data/tasks/ 与 /app/data/sessions/ 跨任务/跨会话目录的无条件良性写入豁免，越界写交完整 SoD 判定，五道检查/降权/fail-closed 语义零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧跨任务目录良性写入豁免并校准注释，五道检查零放宽，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.463（本地提交未推送） | third_party/norma/llm/provider.go | STEP3 独立审计 P2 SSRF与凭据（Tier-0 third_party/norma/llm/provider.go，需 A-16）：统一代理/BaseURL 错误脱敏（redactProxyURL）与 SSE query JWT 移除、https cookie Secure、fetchForIngest/enrich 接入 netguard 与响应上界、认证/审批固定文案与 mcpcenter URL 脱敏；仅收紧凭据泄露与出网面，不放宽任何鉴权或人工专属纪律——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/资源上界与事务原子性，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.465（本地提交未推送） | db/audit_chain.go | STEP3 独立审计 P2 事务与状态机（Tier-0 db/audit_chain.go，需 A-16）：新增 AppendAuditEventTx（pg_advisory_xact_lock + 尾行 FOR UPDATE + 冲突重读重试，SAVEPOINT 保外层事务），接线异常处置/共享上下文/策略裁决/对抗复核同事务入链，并对 findings/审批限速/报告 tags/归档恢复/通知状态/扩权前置补事务 CAS；append-only 哈希链与五道检查零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/资源上界与事务原子性，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.466（本地提交未推送） | third_party/norma/llm/sse.go、third_party/norma/tool/bash.go | STEP3 独立审计 P2 资源上界（Tier-0 third_party/norma/llm/sse.go、third_party/norma/tool/bash.go，需 A-16）：SSE 单行 1MiB/事件 4MiB 与 MCP SSE/JSON 上界；runBashSync 有界缓冲 + Setpgid 超时杀整进程组；分页/DSL 深度/资产树/流式 ZIP/xlsx 解压等全链加上界，仅防 OOM/DoS 不改正常命令与工具语义——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/资源上界与事务原子性，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.467（本地提交未推送） | internal/sod/fastpath.go | STEP3 独立审计 P2 归属/并发/进程安全（Tier-0 internal/sod/fastpath.go，需 A-16）：methodWord 改 (string,bool) 解析失败即不命中快路径、fastPathDenyChars 补反斜杠与引号、curl -sI 得独立 HEAD 形态键；并补 gapClose/附件/chat 归属 CAS、能力证明原子写入、bg_task starttime 防 PID 复用误杀、chat panic recover 与转换器探测锁；五道检查与裁决零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/资源上界与事务原子性，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.471（本地提交未推送） | third_party/norma/llm/anthropic.go、third_party/norma/llm/openai.go、third_party/norma/llm/openai_responses.go、third_party/norma/llm/retry.go、third_party/norma/tool/shell_session.go | STEP3 独立审计 P2 后端残余（Tier-0 third_party/norma/llm 与 tool，需 A-16）：非 200 错误体 64KiB / 成功体 4MiB 有界读取与 PTY 会话并发上限 16，仅防 OOM/FD 耗尽与越界，不改工具语义、鉴权与 fail-closed 判定——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.472（本地提交未推送） | internal/evolution/phase4.go | STEP3 独立审计 P3 晋升路径隔离（Tier-0 internal/evolution/phase4.go，需 A-16）：CandidateIsolated 补绝对路径/.. /EvalSymlinks 真实路径边界校验并传入 Phase4Facts.ProductionPaths，仅收紧晋升路径隔离，不放宽任何门槛——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.476（本地提交未推送） | db/audit_chain.go | STEP3 db 只读审计 P0/P1+P2（Tier-0 db/audit_chain.go，需 A-16）：移除 AppendAuditEventTx 的进程内 appendAuditMu，改由事务级 pg_advisory_xact_lock(auditChainLockKey) 统一串行化进程内与跨进程写者，消除外层事务多 grant 循环下的 AB-BA 永久死锁；auditAppendRetryable 移除 40001（SSI doomed 标记无法由 SAVEPOINT 回滚清除，交调用方整事务重试）；尾行 FOR UPDATE、SAVEPOINT 与 append-only HMAC 口径零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.477（本地提交未推送） | guard/shortcircuit.go、guard/step3_printf_escape_test.go、pathguard/tokens.go、pathguard/step3_printf_escape_test.go、third_party/norma/tool/webfetch.go、third_party/norma/tool/step3_webfetch_redaction_test.go | STEP3 Tier-0 凭据与工具面只读审计（Tier-0 pathguard/tokens.go、guard/shortcircuit.go、third_party/norma/tool/webfetch.go，需 A-16）：新增 PrintfFormatSources 就地解码 $(printf ...)/反引号的 \xHH/\uHHHH/\OOO/\c 并入 CheckInputPaths 与 guard 短路源，闭合 printf 格式串现形绕过凭据硬拒；webfetch 代理与目标 URL 去 userinfo/query/fragment 脱敏；仅收紧拒绝与脱敏，秘密清单/glob/SoD/ActionGate/WF_* fail-closed 与 opt-in 直连默认关闭语义零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.478（本地提交未推送） | server/merged_gate_wiring.go | STEP3 server A-M 只读审计（Tier-0 server/merged_gate_wiring.go，需 A-16）：SoD 合并闸模式与情报源白名单读设置失败显式判错，保持最后已知有效值或 fail-closed 到 enforce/空情报源并标记状态未知，禁止把读失败降级为 MergedGateOff 或默认放宽白名单；同批闭合 settleTask 漏清 settling、goals 失败释放并发槽、MCP/端点切换/诊断包凭据脱敏、enabled 单 SQL 原子、capture_stop 设备归属与 logsink 单调序号；五道检查与 fail-closed 判定零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.479（本地提交未推送） | server/task_scope_guard.go、server/trust_rules.go | STEP3 server N-Z 只读审计 P1 + 6 P2（Tier-0 server/task_scope_guard.go、server/trust_rules.go，需 A-16）：闭合 /api/tasks/{id}/scope 人工侧绕过资产拦截闸，guardTaskScopeAdd 写库前强制接 EvaluateAssetGate 并扩展候选提取覆盖 AddManualScope 全部 kind（解析失败与未知 kind fail-closed）；任务级信任规则 tool_input 撞 DB CHECK 明确返 400 并纳入 50 条上限，不放宽 Tier3/基线/锁定护栏；同批闭合测绘源凭据脱敏、createTask 零副作用校验、合并 ZIP 帧头预算、Nuclei 有界读取与后台 goroutine recover——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.482（本地提交未推送） | guard/shortcircuit.go、guard/step3_printf_escape_test.go、pathguard/tokens.go、pathguard/step3_printf_escape_test.go | STEP3 Tier-0 凭据与工具面只读审计（Tier-0 pathguard/tokens.go、guard/shortcircuit.go，需 A-16）：将 PrintfFormatSources 升级为 Bash printf 真实格式化语义模拟（剥词引号、-v VAR、格式逐参数重复、%b 专用 \0NNN/\c 解码、printf \u 1–4 位 / \U 1–8 位 UTF-8 转义、嵌套命令替换迭代到不动点及超深度全量解码兜底），并入 CheckInputPaths 与 guard/shortcircuit.go:ansiCScanTexts，闭合 1/2/3 后的 9 类 P1 残余绕过；同时以单次 O(n) $()/反引号配对表替代逐 $( 回扫，消除 100KB 未闭合 $( 的二次方 CPU DoS；仅收紧拒绝与扫描源，秘密清单/glob/SoD/ActionGate 判定与良性 printf 放行面零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.483（本地提交未推送） | db/role_grants.sql | STEP3 替换后审查报告 P1-3 与 P2-1/P2-14（Tier-0 db/role_grants.sql，需 A-16）：运行期受限角色对 audit_events/audit_anchors 显式 REVOKE UPDATE, DELETE，ALTER DEFAULT PRIVILEGES 收窄为 SELECT, INSERT（仅收紧 append-only 权限不变量，admin/迁移角色保留维护与篡改检测能力，零放宽任何安全门）；同批登记 kb_token 到 pathguard 秘密清单并移除 ?token= 查询参数鉴权面——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.484（本地提交未推送） | third_party/norma/tool/webfetch.go、third_party/norma/tool/w1b_webfetch_test.go | Tier-0 例外理由：W1B-WEBFETCH-1：WebFetch/WebSearch 出网面补 netguard 同口径段守卫与跨主机重定向拦截（third_party/norma/tool/webfetch.go + 新增 third_party/norma/tool/w1b_webfetch_test.go；norma 独立模块无法 import artex/netguard，落地等价恒拒黑面/ResolveOnce/CheckURLHost/CheckRedirect；保留 WF_PROXY、拒绝直连 fail-closed、opt-in 直连默认关与 redactFetchURL 脱敏，不放宽任何 allow/deny 判定）——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.486（本地提交未推送） | server/sod_api.go、server/sod_categories_api.go、server/trust_rules.go | STEP3 替换后审查报告 P1-2 治理面权威归因（Tier-0 server/sod_api.go、server/sod_categories_api.go、server/trust_rules.go，需 A-16）：所有治理面权威 actor/operator/created_by/decided_by/reviewed_by/WrittenBy 统一由 runProfileOperator 从已验签 JWT sub 派生，客户端自报仅落 payload.reported_actor 或备注，消除审计链与治理库归因伪造；五道检查、审批链哈希与既有 fail-closed 判定零放宽——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.487（本地提交未推送） | internal/sod/classifier.go、internal/sodpolicy/decoded.go、internal/sod/w2b_json_decode_test.go、internal/sodpolicy/w2b_json_decode_test.go | STEP3 替换后审查报告 P1-5（分片 W2B，Tier-0 需 A-16）：internal/sod/classifier.go 与新增 internal/sodpolicy/decoded.go 同源修复 \uXXXX 转义使路径/主机/敏感面识别失明的 fail-open——抽出共享纯函数 DecodePayloadViews 返回原文+全部解码值视图，JSON 非法、大小写折叠重复键或 \uXXXX 等价冲突一律 fail-closed 落 ClassUnclear，否则 Classify 对全部视图逐项取并集，extractCommandField 复用 bashCommandForScope 消除重复键后值覆盖；仅收紧绕过面与绕过检测，五道检查、锁定基线、情报源白名单、裁决与逃生开关零放宽，零新增放行——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.491（本地提交未推送） | server/task_scope_guard.go | STEP3 S3-22C P1 人工范围闸门（Tier-0 server/task_scope_guard.go，需 A-16）：guardTaskScopeInputs 由声明串代表点升级为三层判定（声明串候选 + 启用中 block 规则根域/CIDR 关系 + 按 scopeTargetCTE 同谓词干跑有效资产集交 CheckAssetsIntercept），消除 root_domain/company/cidr 绕过资产 action=block；复用既有 EvaluateAssetGate/CheckAssetsIntercept，解析或干跑失败一律 fail-closed，人工侧仍不吃 agent 扩权预算，零放宽任何安全门——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.492（本地提交未推送） | third_party/norma/harness/query.go、third_party/norma/llm/accumulate.go、third_party/norma/tool/shell_session.go、third_party/norma/harness/w3c_slot_test.go、third_party/norma/llm/w3c_accumulate_test.go、third_party/norma/tool/w3c_shell_session_test.go | W3C §3.2 发现 1/3（V3 复核）Tier-0 例外：third_party/norma/harness/query.go 仅对未知非空 ToolSlot 的 SEToolInputJSON 停喂累加器并在匹配 start 后按槽回放、third_party/norma/llm/accumulate.go 仅丢弃未知非空槽 delta 禁止回退 toolInputs[n-1]、third_party/norma/tool/shell_session.go 仅在并发上限二次检查 treeKill 后补 cmd.Wait() 回收僵尸；安全判定面/放行清单/密钥与出网面零改动，配套三个新增定向测试——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.495（本地提交未推送） | intercept/intercept.go、intercept/trace.go、intercept/w3d_complete_err_test.go | STEP3 替换后审查报告 §6 尾（Tier-0 intercept/intercept.go、intercept/trace.go 与新增 intercept/w3d_complete_err_test.go，需 A-16）：三处 _ = CompleteIntercept 改为显式接 err 并分类记录 ErrInterceptCompletionMismatch 与存储失败日志（[intercept] CompleteIntercept 完成失败），不改 db.CompleteIntercept 0 行 fail-closed 语义与审批链哈希；同批闭合 workspace fd 级 NOFOLLOW、登录限速、报告下载有界流式与小程序上传私有临时目录，零放宽任何安全门——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.504（本地提交未推送） | guard/step3_printf_escape_test.go、pathguard/tokens.go、pathguard/step3_printf_escape_test.go | STEP3 第 23 轮 S3-23C（Tier-0 pathguard/tokens.go，需 A-16）：补齐 0.18.482 printf 格式化模拟残余三项——commandSubstSpans 对 $...\ 帧按 AnsiCQuoteSources 同口径把转义单引号视作转义而非闭合引号，未配对引号/替换且含反斜杠时 fail-closed 全串解码并入扫描源；printfParseDirective 见 * 不再提前返回，按动态宽/精度消费参数并继续解析 %b 等转换字符；printfFormat 单次预编译格式为字面段+指令片段并加 1MiB 输出/格式预算，超预算 fail-closed 保守解码原始参数，消除 O(format×args) CPU DoS；仅收紧拒绝与资源上界，良性 printf 放行面、秘密清单/glob/SoD/ActionGate 判定及 guard/shortcircuit.go 零改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.506（本地提交未推送） | server/task_scope_guard.go | STEP3 第 23 轮 S3-23B 发现 1/3 修复（Tier-0 server/task_scope_guard.go，需 A-16）：guardTaskScopeInputs 第 1 层由整批 inputs 合并 domains/ips 单次 EvaluateAssetGate 改为按每条 guardScopePlan 的 p.domains,p.ips 逐条单独调用 EvaluateAssetGate，任一条未过即整批拒绝（写库之前，零落库），消除命中任务级 allow 的候选把同批不在 allow 内的越权候选夹带放行；保留原拒绝理由文案顺序、第 2/3 层范围展开与 scopeTargetCTE 有效资产干跑判定、解析失败 fail-closed 与人工侧不吃 agent 扩权预算，仅收紧不放松任何安全门——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.509（本地提交未推送） | pathguard/tokens.go、pathguard/step3_printf_escape_test.go | STEP3 第 24 轮 S3-24C 发现 1 修复（Tier-0 pathguard/tokens.go，需 A-16）：compilePrintfFormat 仅在 argCount>0 时生成消费参数的 printfSeg，非法转换字符（%p/%m 等）与末尾孤立 % 按字面保留，并在 printfFormat 取参前加 seg.argCount<=0 防御，消除 printfParseDirective 对非法转换返回 argCount=0 引起的 args[-1] 越界 panic（Stage-1 CheckInputPaths 与 guard.ShortCircuit 双入口可达且无 recover）；仅修复可用性崩溃，秘密清单/glob/SoD/ActionGate 判定、既有 printf 转义拒绝断言、良性 printf 放行面与 1MiB/DoS 预算零改动——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.518（本地提交未推送） | third_party/norma/agentcore/agentcore.go、third_party/norma/harness/capoutput_artifact_test.go、third_party/norma/harness/query.go、third_party/norma/harness/tools.go、third_party/norma/tool/bash.go、third_party/norma/tool/helpers.go、third_party/norma/tool/spill_artifact_test.go、third_party/norma/tool/tool.go | Tier-0 例外理由：架构交付任务 1.2（A-16）：third_party/norma/tool/helpers.go 与 tool.go 将全工具输出阈值收至 8KB/200 行并新增可注册 SpillHook/taskID 归属与行头尾 30 行 rune 对齐摘要（hook 未注册时保持有界本地 spill 降级），third_party/norma/harness/tools.go/query.go 与 agentcore/agentcore.go 透传 TaskID，tool/bash.go 补 exit_code；回读工具 read_artifact_slice/search_artifact 走 blobstore 与 deferred 层，不改 worker 移除 Glob/Grep 决策，不放宽任何安全门/fail-closed 判定、不改 audit_events/audit_anchors——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.519（本地提交未推送） | agent/edge_gate.go、third_party/norma/llm/openai.go、third_party/norma/llm/openai_dynamic_boundary_test.go | A-16-ARCH14-1.4：agent/edge_gate.go 修 promoteEdgeTools 字典序固化 + third_party/norma/llm/openai.go 与配套测试实现 DynamicBoundary 稳态前缀/动态尾块拆分（与 Anthropic 同口径），不改消息/工具调用语义与安全判定——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.520（本地提交未推送） | agent/constraints.go | Tier-0 例外理由：arch/1.5 任务 1.5 要求 agent/constraints.go:18-21 读失败由静默空串改显式「约束不可用」fail-closed，防止 PinnedConstraints 静默丢约束；仅改错误分支文案，不动判定与审批语义——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-27 | 0.18.524（本地提交未推送） | third_party/norma/mcp/stdio.go | 任务 2.1：third_party/norma/mcp/stdio.go 仅增 OnStart/OnClose 生命周期钩子与 -pid 整组回收，供 Go watchdog 监控/强杀浏览器 MCP 进程树，不改 Tier-0 策略或审计语义——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；影响面：仅收紧安全/事务/资源上界，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-29 | 0.18.532（追加列校正，本地提交未推送） | third_party/norma/tool/helpers.go、third_party/norma/tool/nofollow_unix.go、third_party/norma/tool/nofollow_windows.go、third_party/norma/tool/spill_artifact_test.go | P1-9 spillOutput 本地越权写收口（Tier-0，third_party/norma/tool）：不可预测 crypto/rand 128bit 名 + O_EXCL＋O_NOFOLLOW 0600 + 0700 目录属主/类型校验 + 溢出文件数/总字节上限，保留 <persisted-output> 标记与 CaptureOnce 幂等及 1.2 既有测试全绿；仅收紧本地兜底落盘，不放宽宿主 pathguard/SoD/任何判定面——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-23 全量授权；仅收紧本地兜底落盘与权限，既有判定零放宽，回滚 = 单提交 revert |
| 2026-12-29 | 0.18.553（本地提交未推送） | third_party/norma/tool/helpers.go | N-1 将 ensureSpillDir 的 Lstat→os.Chmod 改为 O_NOFOLLOW 目录 fd + fchmod 并复核 fd 属主/类型，消除跟随软链的 TOCTOU；不放宽任何安全门/fail-closed 判定、不改 audit_events/audit_anchors——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-29 授权；仅收紧目录权限变更的 fd 安全性，既有判定零放宽，回滚 = 单提交 revert |
| 2026-12-29 | 0.18.563（本地提交未推送） | internal/sod/classifier.go | N-SOD-1：internal/sod/classifier.go readOnlyCommand 由宽松 shellcmd.NoWriteSurface 改严格 shellcmd.ReadOnly，堵住解释器/包装器内联写面绕过 outside_write；不放宽任何安全门/fail-closed 判定、不改 audit_events/audit_anchors——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-29 授权；仅收紧只读判定，既有放行面缩小不放宽，回滚 = 单提交 revert |
| 2026-12-29 | 0.18.567（本地提交未推送） | third_party/norma/mcp/mcp.go、harness/tools.go、llm/retry.go、llm/openai_responses.go、tool/files.go、tool/bash.go、tool/helpers.go | N-NORMA-P2：third_party/norma 资源与并发收口——mcp pending 泄漏清理、harness execOne panic 隔离、llm/retry 默认超时与有限排空、tool/files O_NOFOLLOW+8MiB 有界读、tool/bash kill 后 3s 有界等待与取消文案、openai_responses output_index→item.id 槽键反查、helpers alreadyCaptured 结构化标记；仅收紧资源/panic/路径边界，不放宽任何安全门/fail-closed 判定——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-29 授权；仅收紧资源上限与 panic 隔离，既有放行语义不变，回滚 = 单提交 revert |
| 2026-12-29 | 0.18.571（本地提交未推送） | netguard/netguard.go | N-NETGUARD-P2：netguard/netguard.go checkHostGuard 字面 IP 分支补 blockedResolvedIP 判定，与域名解析结果同口径并遵循既有逃生开关，仅收紧不放宽任何 fail-closed/安全门判定——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-29 授权；仅收紧字面 IP 受限段判定，既有放行面不变，回滚 = 单提交 revert |
| 2026-12-29 | 0.18.580（本地提交未推送） | internal/sod/classifier.go、internal/sod/classifier_golden_test.go | N-SOD-P2-11：internal/sod/classifier.go scopedScratch 仅放行与当前 taskID 绑定的 sessions/<taskID> 或 sessions/conv-<taskID>，堵住任意跨会话写豁免；仅收紧分类面不放宽任何 fail-closed/安全门判定——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-29 授权；仅收紧跨会话写豁免，既有放行面缩小，回滚 = 单提交 revert |
| 2026-12-30 | 0.18.575（2e92cbd6，本地提交未推送） | netguard/netguard.go | 本提交触碰 Tier-0 netguard/netguard.go，仅把受限段拒绝文案由「目的地字面 IP 落在策略受限段」调整为「拒绝访问受限地址（策略受限段）」，保留 traffic/egress.go 对「拒绝访问受限地址」的 reason_code 分类与既有段守卫/fail-closed 判定，不放宽任何安全门；本提交提交信息未留理由行，本次补登记 | 用户 2026-12-30 授权本轮修复；补登记 |
| 2026-12-30 | 0.18.576（147534b1，本地提交未推送） | server/governance_tools.go | 本提交触碰 Tier-0 server/governance_tools.go，sod_adjust_cap 仅允许下调 cap 不允许上调，仅收紧治理阈值调整方向，不放宽 SoD 合并闸/审批/fail-closed 判定；本提交提交信息未留理由行，本次补登记 | 用户 2026-12-30 授权本轮修复；补登记 |
| 2026-12-30 | 0.18.587（64c136f6，本地提交未推送） | server/auditor_gate.go、server/sod_chain.go | 本提交触碰 Tier-0 server/auditor_gate.go 与 server/sod_chain.go，仅把初始化改为 sync.Once 修复并发竞态，不改审计链 HMAC/Merkle 校验、SoD 判定或任何 fail-closed 分支；本提交提交信息未留理由行，本次补登记 | 用户 2026-12-30 授权本轮修复；补登记 |
| 2026-12-30 | 0.18.599（本地提交未推送） | docs/SECURITY-HARDENING.md、internal/shellcmd/readonly_test.go、internal/sodpolicy/sensitive_args_test.go | 卡5 补 A-16 流程留痕与卡9 Tier-0 测试夹具路径字面量收口：internal/shellcmd/readonly_test.go 与 internal/sodpolicy/sensitive_args_test.go 仅把测试夹具中的机器专属路径字面量替换为通用占位，保留 .ssh/config 等敏感面触发点与全部断言，不改判定逻辑、不放宽任何门禁/fail-closed 语义；本轮同时为 2e92cbd6、147534b1、64c136f6 三个历史提交补台账登记（历史不动）——此串原样出现在该提交信息「Tier-0 例外理由：」行 | 用户 2026-12-30 授权本轮修复；卡9 仅测试夹具占位替换，判定与门禁零放宽，历史不动 |
| 2026-12-30 | 0.18.597（f583f692，本地提交未推送） | internal/shellcmd/readonly_test.go、internal/sodpolicy/sensitive_args_test.go | 本提交触碰 Tier-0 internal/shellcmd/readonly_test.go 与 internal/sodpolicy/sensitive_args_test.go，仅把测试夹具中的机器专属路径字面量替换为通用占位，保留 .ssh/config 等敏感面触发点与全部断言，不改判定逻辑、不放宽任何门禁/fail-closed 语义；本提交提交信息未留理由行，本次补登记（0.18.599 的登记行把触碰归到 0.18.599 系笔误，本行按 append-only 校正） | 用户 2026-12-30 授权本轮修复；补登记 |
| 2026-12-31 | 0.25.1（05456a0d，本地提交未推送） | guard/testmain_test.go、internal/sodpolicy/policy.go | 本提交触碰 Tier-0 guard/testmain_test.go 与 internal/sodpolicy/policy.go，仅修正推送前清洗遗留的注释病句（补标点/顺句），两个文件的改动全部落在注释行内，本提交 .go 非注释改动行数为 0，不改任何判定逻辑、不放宽任何门禁与 fail-closed 语义；本提交提交信息未留理由行，本次补登记 | 用户 2026-12-31 授权本轮修复；补登记 |
> 说明：以上台账行中的短 SHA（2e92cbd6、147534b1、64c136f6、f583f692）为推送前清洗改写前的本地提交引用；改写后这些 SHA 已失效，仅保留作流程留痕。
