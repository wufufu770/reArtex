---
name: playwright-cli
description: Automate browser interactions, test web pages and work with Playwright tests through the isolated MCP channel.
allowed-tools: mcp__playwright-cli__*
mcps: [playwright-cli]
---

# Browser Automation with playwright-cli（隔离 MCP 通道）

## 隔离口径（必须遵守）

浏览器自动化**统一走 MCP 隔离通道** `mcp__playwright-cli__*`，不要在 Bash 里直接运行
`playwright-cli` / `npx playwright` / `playwright`：

- 宿主为该 MCP 通道统一装配 `--isolated`（每会话内存 profile，不落盘 cookie/localStorage）、
  按任务隔离的 storage-state，以及资源护栏：`/dev/shm` ≥1GB 告警、进程树 RSS 1.5GiB
  强杀整进程组（Setpgid + -pid）、有界超时回收；
- Bash 路径没有上述装配，会绕开会话隔离与 watchdog。宿主侧工具闸对含持久化 profile
  标志或缺少 `--isolated` 的 Playwright CLI 调用一律 **fail-closed 拒绝**；确需 Bash 时
  也必须显式带 `--isolated` 且不带任何持久化 profile 参数，仍不推荐；
- 浏览器运行环境由平台统一维护，不要在 Bash 中安装或启动 Playwright CLI。

加载本技能后 `playwright-cli` MCP 的工具会解锁；调用时使用 `mcp__playwright-cli__<工具名>`，
参数以工具 schema 为准。常用映射（左列为原 CLI 习惯，右列为 MCP 工具）：

| 目标 | MCP 工具 |
| --- | --- |
| 打开并导航 | `mcp__playwright-cli__browser_navigate` |
| 拿页面快照/ref | `mcp__playwright-cli__browser_snapshot` |
| 点击 / 双击 / 悬停 | `mcp__playwright-cli__browser_click` / `browser_dblclick` / `browser_hover` |
| 输入 / 填写 / 按键 | `mcp__playwright-cli__browser_type` / `browser_fill_form` / `browser_press_key` |
| 选择 / 上传 / 勾选 | `mcp__playwright-cli__browser_select_option` / `browser_file_upload` / `browser_click` |
| 执行页面 JS | `mcp__playwright-cli__browser_evaluate` |
| 截图 / PDF | `mcp__playwright-cli__browser_take_screenshot` / `browser_pdf_save` |
| 控制台 / 网络请求 | `mcp__playwright-cli__browser_console_messages` / `browser_network_requests` |
| 标签页列表 / 新建 / 切换 / 关闭 | `mcp__playwright-cli__browser_tabs` |
| 调整视口 | `mcp__playwright-cli__browser_resize` |
| 对话框 | `mcp__playwright-cli__browser_handle_dialog` |
| 路由 mock | `mcp__playwright-cli__browser_route` / `browser_unroute` |
| 关闭浏览器 | `mcp__playwright-cli__browser_close` |

## 基本工作流

1. `browser_navigate` 打开目标 URL → `browser_snapshot` 获取元素引用（ref）；
2. 用 `browser_click` / `browser_type` 等操作 ref；每次操作后会自动带页面快照，
   大页面用 `browser_snapshot` 的限深/元素范围参数控制体积；
3. 需要视觉证据时用 `browser_take_screenshot`（优先用 snapshot 省 token）；
4. 结束时调用 `browser_close`，由 MCP 通道统一回收浏览器进程组。

## 交互式 UI review

需要用户在真实页面上画框评论时，用 `mcp__playwright-cli__browser_take_screenshot`
配合 `mcp__playwright-cli__browser_run_code`（宿主允许的脚本能力）展示页面并收集标注；
不要改走 Bash 启动本地 CLI 会话。

## 低频能力

视频录制、元素高亮、视频章节、storage-state 等低频能力受同一隔离策略约束：
只用 MCP 通道提供的对应工具，不通过 Bash 传持久化 profile 参数。
