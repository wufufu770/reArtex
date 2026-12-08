# evals/ — CRSI 评测资产目录（卡 CRSI-18：6.3 I-08）

本目录是 I-08 评测资产的落点。四个子目录的**合同面**在
`internal/evolution/evalsource.go`（确定性纯函数+自检），本 README 声明目录
职责与现状。

## 子目录职责（卡面逐条）

| 目录 | 卡面职责 | 现状 |
| --- | --- | --- |
| `golden/` | 旧 12–15 个 golden tasks——固定锚点，不再代表全部能力 | **在册 14 个冻结任务文件**，`server/golden_suite.go` 只读装载（I-08 旧面，保留零删改） |
| `dynamic/` | 从 SIM `predicted/missed/regressed` 自动产出候选回归案例；通过复现和验证后才晋级为可复用 eval | 合同面已落（`DeriveDynamicCases`/`VerifyDynamicCase`/`PromoteDynamicEval` 三态晋级闸）；目录内容随编排卡落 |
| `holdout/` | Proposer 与 Selector 不可直接读取任务答案/预期 finding，只能获取 aggregate score；按不同目标结构和任务模板变体 | 合同面已落（`HoldoutAccessPolicy` 版本化/只读/访问控制三旗 + `HoldoutView` 仅 aggregate score + `HoldoutLeakCheck` 泄漏闸）；目录内容随编排卡落 |
| `model_transfer/` | 新 policy model / provider 上的模型迁移对比 | 合同面已落（`CompareModelTransfer` minRetain 对比）；目录内容随编排卡落 |
| `contracts/` | 工具 schema、MCP、报告格式、harness I/O contract 的兼容测试 | 合同面已落（四类注册表 + `ValidContractCompatResult` breaking 闸）；目录内容随编排卡落 |

## 差异登记

1. 各子目录的实际评测内容（任务文件、变体清单、对比记录）随宿主编排卡
   （CRSI-29 Phase-2 / CRSI-30 Phase-3）落盘——本卡只冻结确定性合同面，
   不脑补评测数据。
2. Holdout 语义层（`HiddenFromProposer`）已在 CRSI-11 `evalmatrix.go` 冻结；
   本卡补的是访问控制（三旗）与泄漏检查（prompt 引用面）。
3. `golden/` 的执行面（RunGoldenSuite、连续 3 次全过、写 veto_runs）在
   `server/golden_suite.go` 原样保留——本卡零删改。
