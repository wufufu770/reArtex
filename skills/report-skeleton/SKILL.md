# 报告骨架（report-skeleton）

可编辑的报告初稿骨架，按语言分目录：`zh-CN/`、`zh-TW/`、`en-US/`，各目录内 `SKILL.md` 为对应语言的骨架说明与方法论/清单占位。

## 纪律

- 复现步骤以 `findings.reproduction` 结构化字段为准（确定性消费），**禁止 LLM 重建复现**；模型只补描述/影响/修复建议。
- 报告中心保持零 LLM 基线：本骨架仅提供确定性章节与占位，不产生模型调用。
- 有界收敛：单步 response 预览 ≤2000B（保留首段证明片段），全报告复现 transcript 总量 ≤22000B，不按模型名区分。
- 骨架文件读取失败或超限时，回退 `server/report_gen.go` 的 Go 默认拼装，不中断报告生成。

## 占位变量

`{{title}}`、`{{generated_at}}`、`{{reproduction_steps}}`。

<!-- skeleton:start -->
## 复现证据（结构化字段）

{{reproduction_steps}}
<!-- skeleton:end -->
