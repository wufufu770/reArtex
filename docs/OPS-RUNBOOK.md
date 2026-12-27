# OPS-RUNBOOK —— 运维手册：监控口径 / 备份恢复 / 演练记录

> M-02（0.15.245）。面向已按 `docs/DEPLOY.md`（或 README 快速开始）完成部署的操作者。
> 本文只写**已核实存在的接口与行为**；每个信号给出看什么、阈值、处置步骤。
> 涉及破坏性操作的命令都有确认门，别在本子外抄命令绕过它们。

## 一、必看的四个信号

### 信号 1：`GET /api/health` —— 进程存活

- 语义：`200 {"ok":true,"service":"artex","version":"<BuildVersion>"}"`，免鉴权
  （server/auth.go 豁免清单）。
- **注意边界：它只证明进程活着，不探测数据库。** 库被拔掉时 /api/health 照样 200。
- 阈值：非 200 或超时（建议探活间隔 ≤30s、连续 3 次失败告警）。
- 处置：进程没了 → 看容器/服务日志重启；想连库一起验，加一条库探活：
  `pg_isready -h <pg主机> -p 5432`（compose 部署里 `docker compose exec postgres pg_isready -U artex`）。

### 信号 2：`GET /api/metrics` —— 调度面与熔断面指标（Prometheus 文本格式）

鉴权：JWT（`Authorization: Bearer` / `artex_token` cookie，任一；`?token=` 查询参数已移除以免令牌进访问日志）。
**token 是 7 天有效期**（登录签发），抓取侧要定期换——见文末抓取配置。

| 指标 | 含义 | 告警口径 | 处置 |
|---|---|---|---|
| `artex_scheduler_tick_total` | step() 执行次数 | 增长停滞（>30min 无增长且存在运行中任务）= 调度卡死 | 看服务日志定位卡点；重启是最后手段 |
| `artex_edge_circuit_breaks_total` | 判据停滞熔断次数 | **增长**说明有任务被熔断收尾 | 去任务详情看判据停滞原因，人工决策重开与否 |
| `artex_edge_task_missing_total` | 运行行存在但任务不在 manager | >0 就该对账（归档/删除留下的悬空 run） | 人工关闭悬空 run |
| `artex_audit_append_failures_total` | 审计链追加失败（A-05） | **任何增长都是最高优先级**——每一条都是链上缺口 | 立即按「信号 3」验链，冻结写操作，保留现场 |
| `credbreaker_open{profile_id,host}` | 凭据熔断开窗（A-13：连续 2 次 401/403 → 30min） | >0 = 该凭据对该 host 熔断中 | 换凭据/查配额/查权限；熔断是保护不是故障 |
| `artex_edge_wake_fired_total` / `*_watermark_skips_total` / `*_controller_skips_total` / `*_doctrine_concludes_total` | 唤醒/水位去重/串行排队守卫/机械收尾 | 趋势观察项，无固定阈值 | 对照调度设计（docs/ARCHITECTURE.md）解读 |

（重启归零是进程内计数器的已知边界：累计趋势看时间序列，不看单点值——
server/scheduler_metrics.go 头注同款口径。）

### 信号 3：审计链完整性（A-05）

- `GET /api/audit/chain` → `{"intact":true/false,"broken_at_seq":N,"error":"…"}`
  。**断链也是 200**（断链是结论不是接口故障；500 才是校验没跑成）。
- `GET /api/audit/anchor` → 最近锚点与核对结论；`consistent:null` = 还没配锚点
  （不算不一致，但应当配）。
- 逐行 HMAC 验链需要审计密钥（主密钥派生，DeriveAuditKey）——服务侧自动持有；
  外部只做「跨介质文本核对」（备份的 audit-head.txt vs 库内链尾，restore.sh 第 4 步同款）。
- 阈值：`intact:false` 或锚点 `consistent:false` → **立即告警**。
- 处置：**不要**试图「修链」（接口也绝不修）：保留现场、导出 `/api/audit/chain`
  与 `/api/audit/anchor` 结论、比对外部介质锚点（audit-anchor.txt），按事件流程排查。

- 锚点运维：`scripts/audit-anchor.sh` 把链尾写到 `audit_anchors` 表 + 第二介质
  文件（双写）。crontab 每小时一次（脚本头注释有现成行）；`ANCHOR_DIR` 指到
  备份目录**之外**的介质——锚点跟备份放一起就失去了「第二份」的意义。

### 信号 4：LLM 与凭据熔断（A-13 及 LLM 面）

- 凭据熔断：`credbreaker_open` 指标（信号 2 表格）+ 前端横幅。开窗 30min 自动
  尝试恢复；连续开窗 = 配置问题（key 失效/配额/权限），不是等就能好的。
- LLM 面：调用失败不进熔断指标，落在 `llm_usage` / 记录页（系统→LLM 记录）与
  `/api/metrics/run?task_id=N` 的快照里；轮询池配置面在 系统→LLM。
  观察口径：同一 profile 连续失败 + 任务大面积 blocked → 查 key/配额/网络代理。

## 二、Prometheus 抓取配置（口径二选一里的「片段」方案）

按卡面二选一：独立 `docker-compose.monitoring.yml`（Prometheus+Grafana 全家桶）
**或**只给抓取片段。本仓选**片段**——监控栈的选型是部署方的事，平台只保证
`/api/metrics` 的格式与鉴权契约稳定。Grafana 用户直接把下面 job 抓到的序列画走。

```yaml
scrape_configs:
  - job_name: artex
    # 鉴权：JWT Bearer。token 7 天过期——credentials_file 定期轮换（登录接口签发），
    # 或者更省事：Prometheus 与 reArtex 同机时走内网直连 + 反向代理层鉴权，
    # 平台面只暴露给监控网段。
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/artex-token   # 文件内容 = 纯 JWT
    scheme: http
    static_configs:
      - targets: ["127.0.0.1:8787"]   # compose 部署即宿主映射端口
    metrics_path: /api/metrics
```

## 三、备份与恢复

**备份**（0.14.9 起既有）：`./scripts/backup.sh [输出目录]` —— 三步：pg_dump
全量（`db.sql.gz`）+ 工作目录（`data.tar.gz`，排除 logs）+ 审计链头
（`audit-head.txt`）。默认 docker exec 容器内客户端（宿主机不要求装 psql）。
纪律：**`ARTEX_MASTER_KEY_FILE` 指向的主密钥文件必须单独进备份集**（不是
backup.sh 自动覆盖的范围）——审计链 HMAC 密钥由主密钥派生（DeriveAuditKey），
跨机器恢复时主密钥对不上，恢复出来的链**验不了**；加密凭据列同理。

**恢复**（本卡新增）：`./scripts/restore.sh <备份目录>` —— 四步：预检 → 链头
预读 → 整库替换+导入（破坏性动作，交互逐字输入库名确认；自动化场景用
`RESTORE_CONFIRM=<库名>` 环境变量）→ 链头核对（不一致 = 数据没还原全，⛔ 告警
停下，不进冒烟）。核对通过后自动跑 `scripts/e2e_smoke.sh`（给 `SMOKE_BINARY=`
时）；没给则打印要手动跑的命令——**恢复验证不能静默跳过**。

连接形态：默认找 docker 容器（`PG_CONTAINER`，默认 artex-pg，与 backup.sh
同构）；**显式 `PG_CONTAINER=`（空串）= 强制本机 psql**（裸机部署/演练用；
注意是 `${PG_CONTAINER-…}` 不带冒号的语义——演练实录：带冒号的写法会把显式
空串当未设置处理，本机恢复被静默劫持进容器）。

**演练纪律：每月一次，恢复过才算备份过。** 演练就是拿一份真实备份（或按
backup.sh 格式构造的样本）把 restore.sh 跑到「链头一致 + 冒烟通过」，结果记进
下表。只备份不演练 = 备份的有效性从来没被证明过。

## 四、演练记录

| 日期 | 备份来源 | 恢复目标 | 链头核对 | 冒烟 | 结果与备注 | 执行人 |
|---|---|---|---|---|---|---|
| 2026-12-07 | PG18.4 本机实例（artex 库，按 backup.sh 三件格式构造，audit tail seq=7） | 演练库 artex_m02_drill（restore.sh 本机形态，PG_CONTAINER= 空串） | 一致（`7 96073725a7…`） | e2e_smoke 45 路由 PASS | 正向恢复+负探针全绿：缺 audit-head → 预检 exit 2 未动库；确认名不符 → exit 1 未动库；链头篡改 → 导入完成后核对红、exit 1 不进冒烟（卡面口径）。演练抓出并修正脚本真缺陷：PG_CONTAINER 默认值用 `${..:-..}` 把显式空串当未设置，本机演练被静默劫持进 docker 容器（其 PG16.16 不认识 PG17+ 的 transaction_timeout）——已改为 `${..-..}` 并在注释钉住语义。 | ZCode（M-02 交付验收演练） |
