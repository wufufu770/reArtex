**reArtex** —— 自 v0.15.95 以来的累积发布（0.15.96 → 0.17.3）：任务执行地基（Supervisor 租约/意图生命周期/异常中心）、发现质量门与自动验证、报告导出、LLM 用量治理、单循环守卫、知识引擎与 Veto 评估、Owner 上下文、工具与集成、通知/审批/MITM，以及连接池挂死根因修复。

> 维护纪律：本文件描述「下一个 tag」要发布的内容（自 v0.15.95 起的全跨度累积）。
> 标题**不钉版本号**——release 页的 tag 自带版本显示，钉版本就是旧描述
> 陈旧那次的根源。每次发版有新内容时同步更新本文件。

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

- 知识引擎/Playbook/skills-kb/Peak Search（I-01..I-04）；Amber 记忆观察态接线（I-05）；Veto 评估客户端全 fail-closed + `veto_runs` 台账 + 跨语言 HMAC 签名向量钉死（I-06）；sidequestion 对齐（I-07）；黄金基线 13 题冻结定义 + 套件指纹 + pass^3 跑分器 + 发布门（CI 侧 `cmd/veto-gate` 验签 + 台账门双读面，fail-closed）（I-08）。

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
- 黄金集发布门（release.yml golden-gate）自 0.15.218 起 fail-closed：`ARTEX_GOLDEN_RECORD` / `ARTEX_VETO_TRUST_KEY` 两个 secrets 需操作侧完成一次当月黄金跑分后配置（record 与定义集指纹绑定，改题即失效；仅当月有效）。
- 沿承既有安全口径：CVE/OSV/Monitor/PoC/知识各面只落情报表，绝不直接形成 finding、绝不自动建任务/扩 scope；外部凭据只存环境变量或引用（auth_ref），永不入库、不落日志；未归属出网默认拒绝、SoD 装配缺失翻默认拒绝等硬化语义不变。
- K-10 设备测试命令串为标准公开语法最小实现，未经真机标定（无真机环境，fail-closed 闸门先行）；K-11 wxapkg 按公开文档口径，真实微信版本兼容广测待真实样本。
