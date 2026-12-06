# DEPLOY —— 从零部署完整参考（M-02，0.15.245）

> 两种路径：Docker Compose（推荐，README「快速开始」的完整版）与预编译二进制
> （裸机/离线）。**逐步复制粘贴的命令以 README 为准**（README 快速开始 /
> 预编译版本 / 从源码构建三节，随版本由 CI 的 verify-readme-version.sh 与
> VERSION 锁同步）——本文不重复会漂移的命令，只补 README 没展开的：密钥文件、
> 端口内外网口径、部署后检查清单、已知坑。

## 一、路径 A：Docker Compose

README「快速开始」四步（`.env` → 起 PostgreSQL → 初始化 schema 与受限角色 →
起 reArtex）之外，部署前必须理解的三组配置：

### 1. 数据库凭据：两份 secret 文件

compose 把运行期与管理期两份 DSN 以 docker secret 挂进容器：

| secret | 容器内路径 | 来源文件 | 谁写它 |
|---|---|---|---|
| pg_dsn | `/run/secrets/pg_dsn`（`ARTEX_PG_DSN_FILE`） | `./secrets/pg_dsn` | `scripts/init-pg-dsn-secret.sh` / `scripts/db-role-bootstrap.sh` |
| pg_dsn_admin | `/run/secrets/pg_dsn_admin`（`ARTEX_PG_ADMIN_DSN_FILE`） | `./secrets/pg_dsn_admin` | 同上 |

- **为什么分两份**：运行期角色 `artex_app` 只有业务表 DML 权限（无 CREATE、无
  表所有权）——拿到容器里运行期 DSN 的进程（同 UID 的 agent 子进程）直连也建
  不了表；DDL 与 schema 迁移走管理期 DSN。这是数据库权限层面的强制，不靠平台自律。
- **已知坑（历史实锤）**：漏跑/跑坏 `scripts/db-role-bootstrap.sh`、
  `pg_dsn_admin` secret 缺失时，启动期 schema 迁移（DDL）会失败——现象是服务
  起不来且日志里是建表权限错误。首次部署务必按 README 第 3 步把两个 secret 都落好。
- 角色口令轮换：重跑 `db-role-bootstrap.sh` 即可（每次生成新口令，旧口令当场失效）。

### 2. 主密钥：`ARTEX_MASTER_KEY_FILE`

- 管什么：**审计链 HMAC 密钥的派生源**（DeriveAuditKey——链验签全靠它）+
  凭据加密列（小程序 token 等；`require_master_key` 模式下没配它就拒写明文）。
- 部署动作：生成一个强随机密钥文件（0600），compose 侧挂进容器并设环境变量
  指向。**这份文件必须单独进备份集**：丢了/换机对不上，恢复出来的审计链验不了、
  加密列解不开（见 docs/OPS-RUNBOOK.md「备份与恢复」）。
- 服务自身有诊断：`ARTEX_MASTER_KEY_FILE` 配了但读不到会在启动诊断里显式报错
  （server/diagnostics.go），别忽略那一条。

### 3. 端口内外网口径（compose 现状，改前先想）

| 端口 | compose 绑定 | 用途与口径 |
|---|---|---|
| 8787 | `8787:8787`（**所有网卡**） | 主服务（API+内嵌前端）。默认对局域网可达——放公网请自行加反向代理 + 鉴权层，或把映射改成 `127.0.0.1:8787:8787` 只留本机 |
| 8788 | `127.0.0.1:8788:8788`（仅回环） | dev 前端（npm run dev 用的开发口），生产部署用不到 |

「干净的全新实例」辅助：`docker-compose.fresh.yml`（19787/19788）**故意绑
0.0.0.0**（跨机器登录加模型 key 用）——文件头有完整安全提醒；用完把实例停掉
或改回回环绑定，**绝不上公网**。该文件要求三个 `-f` 叠加 + `-p artexdev2`
项目名（用法见其头注释），compose ≥ v2.24（用了 `!override`）。

## 二、路径 B：预编译二进制（裸机）

README「预编译版本」节给下载与校验；这里补裸机运行的最小环境约定：

1. **PostgreSQL 可达**（本机或远端；平台在 PG16/PG18 上实测过：PG16 为 docker
   部署现役，PG18 为开发/测试实例）。
2. 环境变量给足连接与数据面：
   - `ARTEX_PG_DSN`（或 secret 文件形态 `ARTEX_PG_DSN_FILE`——容器/裸机同款环境面）
   - `ARTEX_DATA_DIR`（工作目录：流量证据、会话、产物都在这，默认 `./data`）
   - `ARTEX_MASTER_KEY_FILE`（见上文主密钥节）
   - `ARTEX_ADDR`（默认 `-addr 127.0.0.1:8787` 形态）
3. schema 由服务启动期自动迁移（幂等），无需手工跑 SQL。
4. 用 systemd/supervisor 常驻的，把上面环境写进 unit 的 Environment/EnvironmentFile；
   本仓不含 unit 模板（部署形态太多，写一份就会漂移一份）。

## 三、部署后检查清单

- [ ] `/setup` 可达且完成初始化（首次登录创建管理员；登录要求用户名 `ARTEX`）
- [ ] `GET /api/health` 200，`version` 字段与预期版本一致
- [ ] LLM key 配置完成（Web UI 系统→LLM 或环境变量注入），跑通一次真实调用
- [ ] 受限数据库角色生效：`\du` 里 `artex_app` 无 CREATE（`db-role-bootstrap.sh` 跑过）
- [ ] 主密钥已配置且**已进备份集**（审计链验签依赖它）
- [ ] 备份定时任务配好：`backup.sh`（建议每日）+ `audit-anchor.sh`（建议每小时，
        `ANCHOR_DIR` 指向备份目录之外的第二介质）
- [ ] 恢复演练已做一次（restore.sh 跑通 + 冒烟通过），记进 OPS-RUNBOOK「演练记录」
- [ ] CI 门绿：rsi-guard / readme-version / secret-scan / go-test / e2e-smoke
        （push 后看 Actions；本仓全部提交本地，推送策略由维护者定）
- [ ] `/api/metrics` 能用 JWT 抓到（监控接入见 OPS-RUNBOOK「必看的四个信号」）

## 四、已知坑（深度分析 §5.5 三条，逐条现状核对过）

1. **`db-role-bootstrap.sh` 漏掉 admin DSN secret → DDL 失败**（见上文 1 的
   展开与现象）。首次部署必查：两个 secret 文件都在、compose `secrets:` 都挂上。
2. **`docker-compose.fresh.yml` 绑 0.0.0.0 用完改回**（见上文 3）。该绑定是
   文件内显式写明的设计取向（跨机器初始化用），不是疏漏——用完不复位才是事故。
3. **`ARTEX_SKIP_FRONTEND=1` 曾导致跑旧前端**：这个构建开关复用已有的
   `server/webui/dist`（build.sh 会检查存在性），**不检查新鲜度**——dist 是旧
   构建产物时，二进制里嵌的就是旧前端。只在前端产物刚由当前构建/CI 产出时用
   （release.yml 的用法），手工构建别开。

## 五、相关文档

- 运行后监控/备份/演练：`docs/OPS-RUNBOOK.md`
- 安全边界与使用约束：README「安全使用边界」；`LICENSE`（AGPL-3.0）口径讨论：
  `docs/许可证口径方案对比.md`（M-01，决策待作者）
- 出网守卫与流量治理：`docs/egress-guard.md`；Tier-0 边界与例外流程：
  `docs/SECURITY-HARDENING.md`
