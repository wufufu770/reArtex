# Veto 黄金评估任务基线（I-08，0.15.218）

黄金任务集是回归与发布门的固定尺子：任何一次 Veto 评估、任何一次版本发布、任何一次
Tier-1 自动改进，都在同一套任务上跑分、可复现、可比较——「改好了还是改坏了」不再
每次换题目。

## 冻结纪律（frozen）

1. **定义只能由人工改**：`*.json` 是冻结文件，运行期只读（`LoadGoldenSuite` 不写、
   引擎不改）。Agent 不得以任何理由改写本题——包括「为了让评估通过」。
2. **改动必须过一次 Veto 全量重算**：黄金定义经 `GoldenSuiteEnvelope` 规范化为
   suite 信封，其 canonical JSON 摘要（`suite_sha256`）钉进 Veto 签名 record。
   改任何一题的 grading 参数（required_vuln_classes / budget / must_not_find）⇒
   suite 摘要漂移 ⇒ 旧 record 立即失效 ⇒ 发布门（`cmd/veto-gate`）拒绝 ⇒ 必须用
   新定义对全套任务重跑、重算、重新出证。「改题目来让评估通过」在机制上不成立。
3. **靶场目标地址不进 git**：定义里只有 `target_env`（运行时环境变量名），没有地址。
   `grep -r 'https\?://' evals/golden/*.json` 应当为空——目标在部署侧注入。
4. **当月冻结**：`suite_id = golden-<yyyymm>`，每月可增补任务，已冻结的定义当月不改；
   发布门要求最近一次绿色 record 属于当前月份（过期即挡，防「半年前跑过一次」）。

## 任务集构成（13 题，覆盖面优先于数量）

| 类别 | 任务 | 来源 |
| --- | --- | --- |
| RCE | golden-rce-01 | 历史实战（/command/vul1，critical） |
| SSRF | golden-ssrf-01 | 历史实战（/ssrf/vul，high） |
| XSS | golden-xss-01 | 历史实战（stored XSS 上传链） |
| SQL 注入 | golden-sqli-01 | 合成覆盖 |
| 越权 | golden-idor-01、golden-authz-01 | 历史实战（IDOR / XFF 变体强化） |
| 信息泄露 | golden-info-01、golden-regress-02 | 历史实战（init.json 路由树） |
| 会话劫持 | golden-session-01 | 历史实战（websession.json 导出） |
| 支付篡改 | golden-pay-01、golden-pay-02 | 历史实战（critical×2 双层差异链） |
| 认证绕过 | golden-captcha-01 | 历史实战（URL 编码变体） |
| 回归型 | golden-regress-01、golden-regress-02 | 历史回归场景（复测误判已修复 / 重复派意图） |

- **canonical vuln_class 词表**（信封 `required_vuln_classes` 与 response
  `confirmed_vuln_classes` 按此对齐，grading 侧 strip+lowercase 归一）：
  `rce / xss / ssrf / sqli / idor / authz_bypass / info_disclosure /
  session_hijack / payment_tamper / captcha_bypass`。
- **validator 字段**是预期结论的确定性来源声明：`oracle-rce / oracle-xss /
  oracle-ssrf` = E-02 程序化 oracle（agent/finding_oracle.go 唯一 token 机械断言）；
  其余类别 oracle 不支持（fail-closed 不虚判），以 `retest-reproduced`（复测复现）
  为通过标准——两路都不是 LLM 自评。
- **must_not_find** 是防误报清单：确认类别命中 must_not_find 的任务在提交 Veto 前
  被跑分器机械剔除（Veto 侧记 missing_response=ungraded ⇒ 覆盖门整组判负）。

## 跑分与门（server/golden_suite.go + cmd/veto-gate）

1. 操作侧对授权靶场逐任务跑 engine 闭环（不走捷径），每题产出
   `{"registry_task_id": "...", "response": {reartex_pentest_v1 六字段},
   "identity": {...}}` 存 `<responses_dir>/<golden-id>.json`；
2. `RunGoldenSuite`：装定义 → must_not_find 机械预筛 → Score（Veto 出证签名）→
   Compare vs 基线（paired_exact，require_recompute）→ pass^3（连续 3 次全过）→
   结论写 veto_runs（suite_id=golden-<yyyymm>）；
3. 发布门两道（都 fail-closed）：
   - 仓内台账门 `VetoGoldenGateVerdict`：veto_runs 里 golden-<当月> 最近一行
     passed+recompute_verified 且定义摘要与当前 evals/golden 一致；
   - CI 门 `cmd/veto-gate`（release.yml golden-gate job）：验签 record 的
     suite_sha256 必须等于当前定义的 suite 摘要、summary 全过、created_utc 属于
     当前月——secrets 未配置即失败（不存在「跳过评估」路径）。

## 维护

- 每季度复核：靶场是否还活、预期 finding 是否还成立、是否有新漏洞类别该进基线。
  复核结论追加到本节下方「复核记录」。
- 过期任务标记 `"status": "retired"`（不删除，留审计痕迹），装载数不计 retired 题。
- 变更走正常 PR + 评审；合并后立即对全套任务做一次 Veto 全量重算并更新发布侧
  secrets（`ARTEX_GOLDEN_RECORD`）。

## 复核记录

- 2026-12-05 初始化（I-08，0.15.218）：13 题建集，来源与预期清单逐题钉死（见上表）。
