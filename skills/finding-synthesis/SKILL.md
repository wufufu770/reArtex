---
name: finding-synthesis
description: 多线索综合与定级：把散落的 facts/findings/traffic 证据拼成完整漏洞链并按平台口径定级。用户要求「综合研判/证据整合/定级复核」时加载。
trigger_intent: 用户要求做综合研判、证据整合、定级复核、发现归一化；或需要把各专项审计的自由文本产出转成结构化 schema。
---

# 多线索综合与定级

在**已授权**前提下，把探索图里散落的线索（facts / findings / traffic / 资产指纹）综合成**完整、可复现、按平台口径定级**的漏洞结论。本 skill 回答两个问题：**这些线索拼起来说明什么？它值几级？**

## 什么时候加载自己

- 单个 work 的结论是「现象 A」「现象 B」，规划者怀疑它们是同一条链；
- 评级拿不准（info 还是 low？medium 还是 high？）；
- 复核既有 finding：证据是否支撑所报级别、有没有组合升权被漏掉。

## 综合四步

### 1. 收全证据

- `graph_overview` / `node_detail` 把相关 fact/finding 的完整 evidence 拉出来（摘要不看细节会漏组合点）；
- `traffic_search`/`traffic_get` 核对每个关键结论的原始请求/响应——**只认落库流量与命令输出，不认转述**；
- `list_task_findings` 看已报结论，避免重复登记。

### 2. 拼链（组合升权对照表）

| 组合 | 升级形态 |
|---|---|
| 信息泄露（凭据/key） + 可达服务 | 认证绕过/接管 |
| XSS + CSRF / XSS + 权限接口 | 账户接管 |
| SSRF + 云元数据端点 | 云接管 |
| 文件上传 + 解析漏洞/路径可达 | webshell/RCE |
| IDOR + 批量遍历（ID 可枚举） | 大规模泄露 |
| 低危注入 + 二阶上下文（存库回显） | 存储型链 |
| 版本指纹 + 公开 exploit 可触发 | 可利用 1day（必须实际触发验证） |

拼链的标准：**每一环都有独立证据**，环与环之间有真实数据流（上一步的产出确实被下一步用了）。缺环就如实写缺在哪，报 fact 而非 finding。

### 3. 定级（平台口径，拿不准降一档）

- **critical**：可验证敏感数据外泄 / RCE / 数据库完全控制 / 认证绕过接管 / 支付金额篡改；
- **high**：可验证 SQLi 可读数据 / SSRF 达内网或云元数据 / IDOR 可读他人敏感数据 / 未授权后台 / 可执行文件上传；
- **medium**：有前置条件的利用（存储型 XSS 有场景 / 敏感操作 CSRF / CORS 泄露了具体数据）；
- **low**：需用户交互（反射 XSS） / 带凭据或利用链的未授权读取；
- **info**：纯信息泄露与暴露类（无凭据无链）、未证实候选面——**漏洞类别是 info_disclosure 且没拿到凭据或可继续利用的链，一律 info**。

定级自问三句：最坏后果是什么？达成最坏后果还需要哪些前置（都已在链内=按组合后定级；缺前置=降档）？不懂安全的开发者能看懂危害吗？

### 4. 落笔

- 综合出的新结论 → `report_finding`（summary 写明**完整链条**与每环证据位置；traffic_refs 按 proof/baseline 分角色绑定）；
- 对既有 finding 的定级修正走复核/更新面，不重复登记新条；
- 拼不成的链 → `record_fact`（inferred，写清缺环），交规划者补探测。

## 纪律

- **综合不是脑补**：每个组合断言都要能回答「证据在哪个节点/哪条流量」；答不上来的组合就是猜想，记 inferred。
- 降级原则优先：定级犹豫时写低一档并说明升级条件——错报 high 的代价大于漏报 low。
- 不为凑链重复探测已有流量覆盖的请求（先查 traffic）。

## 结构化输出 schema（归一化目标形态）

本 skill 是归一化收口：把其余三个专项审计 skill（audit-taint / audit-auth-access / audit-config-hardening）的自由文本发现转成以下统一 schema，再走 `report_finding`：

- `severity`：critical / high / medium / low（+info：见上文体例——info_disclosure 无凭据无链一律 info）；
- `location`：`file:line` 或 `endpoint+param`（从各 skill 产出里抽取，保留原形态）；
- `root_cause`：一句话根因（缺陷类别 + 成因）；
- `impact`：可利用后果（组合后链的最坏可达效果）；
- `evidence`：必须引用真实工具输出/流量（traffic_refs 按 proof/baseline 分角色绑定）；
- `recommended_patch`：修复建议。

## root_cause_key 生成（E-04 去重键）

归一化时为每条发现生成去重键，供证据聚合与去重面使用。**现行实现公式**（`evidence/finding_dedup.go` 的 `hashRootCause`，与本页早期草案的 `cwe|sink|组件` 形态不同——以仓内实现为准）：

```
root_cause_key = "rc_" + hex(sha256( vulnclass + "|" + host + "|" + pathPattern ))[:16]
```

- `vulnclass`：漏洞类别（平台口径的类别名，如 sqli/ssrf/info_disclosure）；
- `host`：从 evidence 首条 URL 抽取的主机名；无 URL → 空串（键退化，允许）；
- `pathPattern`：路径词干模式（归一化后的路径模板，如 `/api/orders/{id}`）。

生成纪律：同链多证据共用一个键；键不同的两条发现不合并；键只是去重提示，最终合并判断仍按证据面复核。
