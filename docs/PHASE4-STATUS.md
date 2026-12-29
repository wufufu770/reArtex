# Phase-4 设计契约样例状态（P2-34）

`internal/evolution/phase4.go` 中的 `CandidateIsolated` / `ApprovePhase4Promotion` /
`Phase4AutoSwitch` / `Phase4SelfCheck` 为 CRSI-31 Phase-4 的**设计契约样例**，
当前生产编排零调用、goroutine 与集成测试之外不存在运行期接线。

因此本文件**不是运行期安全门禁**，不得在验收或审计中把它当作已生效的隔离/
晋级/自动切换保证；真实隔离与晋升判定由 CI/worktree、自更新面与人工审批承担。

后续若要启用：必须先在生产编排中接线并补集成测试，同时按 A-16 流程登记
`internal/evolution/`（Tier-0）改动理由；若确定废弃，则删除该包并从文档承诺移除。
