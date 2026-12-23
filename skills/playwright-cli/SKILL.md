---
name: playwright-cli
description: Automate browser interactions, test web pages and work with Playwright tests.
allowed-tools: Bash(playwright-cli:*) Bash(npx:*) Bash(npm:*)
mcps: [playwright-cli]
---

# Browser Automation with playwright-cli

## Quick start

```bash
playwright-cli open                  # 打开浏览器
playwright-cli goto https://playwright.dev
playwright-cli snapshot              # 拿 ref（e15…）
playwright-cli click e15
playwright-cli type "page.click"
playwright-cli press Enter
playwright-cli screenshot          # 视觉证据（优先用 snapshot）
playwright-cli close
```

## Commands

### Core

```bash
playwright-cli open https://example.com/   # 打开并直接导航
playwright-cli goto https://playwright.dev
playwright-cli type "search query"
playwright-cli click e3
playwright-cli dblclick e7
playwright-cli fill e5 "user@example.com" --submit   # --submit 填完按 Enter
playwright-cli drag e2 e8
playwright-cli drop e4 --path=./image.png            # 从页面外拖入文件
playwright-cli drop e4 --data="text/plain=hello world"
playwright-cli hover e4
playwright-cli select e9 "option-value"
playwright-cli upload ./document.pdf
playwright-cli check e12
playwright-cli uncheck e12
playwright-cli snapshot
playwright-cli find "Sign in"                        # 快照内搜索
playwright-cli find --regex "/sign (in|up)/i"        # 斜杠包裹可带 flags
playwright-cli eval "document.title"
playwright-cli eval "el => el.textContent" e5
playwright-cli eval "el => el.getAttribute('data-testid')" e5
playwright-cli dialog-accept "confirmation text"
playwright-cli dialog-dismiss
playwright-cli resize 1920 1080
playwright-cli close
```

### Navigation / Keyboard / Mouse

```bash
playwright-cli go-back; playwright-cli go-forward; playwright-cli reload
playwright-cli press Enter               # 也可 ArrowDown 等
playwright-cli keydown Shift; playwright-cli keyup Shift
playwright-cli mousemove 150 300
playwright-cli mousedown; playwright-cli mouseup    # 可加 right
playwright-cli mousewheel 0 100
```

### Save as

```bash
playwright-cli screenshot                 # 整页
playwright-cli screenshot e5              # 单元素
playwright-cli screenshot --filename=page.png --hires
playwright-cli pdf --filename=page.pdf
```

### Tabs

```bash
playwright-cli tab-list
playwright-cli tab-new https://example.com/page
playwright-cli tab-select 0
playwright-cli tab-close 2
```

### Storage

```bash
playwright-cli state-save auth.json; playwright-cli state-load auth.json

# Cookies
playwright-cli cookie-list [--domain=example.com]
playwright-cli cookie-get session_id
playwright-cli cookie-set session_id abc123 [--domain=... --httpOnly --secure]
playwright-cli cookie-delete session_id; playwright-cli cookie-clear

# LocalStorage / SessionStorage（同形：-list / -get k / -set k v / -delete k / -clear）
playwright-cli localstorage-set theme dark
playwright-cli sessionstorage-set step 3
```

### Network

```bash
playwright-cli route "**/*.jpg" --status=404
playwright-cli route "https://api.example.com/**" --body='{"mock": true}'
playwright-cli route-list
playwright-cli unroute "**/*.jpg"; playwright-cli unroute
```

### DevTools

```bash
playwright-cli console [warning]     # 控制台（可带级别）
playwright-cli requests; playwright-cli request 5
playwright-cli run-code "async page => await page.context().grantPermissions(['geolocation'])"
playwright-cli run-code --filename=script.js
playwright-cli tracing-start; playwright-cli tracing-stop
playwright-cli show --annotate     # 打开面板让用户标注页面
playwright-cli generate-locator e5 --raw
```

视频录制、元素高亮、视频章节等低频能力见 [references/video-recording.md](references/video-recording.md)。

## Raw output

全局 `--raw` 去掉页面状态/生成代码/快照段，只留结果值，便于管道；`--json` 把每个回复包成 JSON。

```bash
playwright-cli --raw eval "JSON.stringify(performance.timing)" | jq '.loadEventEnd - .navigationStart'
playwright-cli --raw snapshot > before.yml
TOKEN=$(playwright-cli --raw cookie-get session_id)
playwright-cli list --json
```

## Open parameters

```bash
playwright-cli open --browser=chrome        # 也支持 firefox / webkit / msedge
playwright-cli open --mobile               # 移动仿真（快照更小更省）
playwright-cli open --device="iPhone 15"
playwright-cli open --persistent           # 持久 profile（默认为内存 profile）
playwright-cli open --profile=/path/to/profile
playwright-cli attach --extension=chrome   # 经 Playwright 扩展
playwright-cli attach --cdp=chrome         # 或 msedge / http://localhost:9222
playwright-cli open --config=my-config.json
playwright-cli -s=msedge detach            # 断开但不关外部浏览器
playwright-cli delete-data                 # 删默认会话的用户数据
```

Windows 下 URL 含 `&` 会被 cmd/powershell 截断：cmd 用 `^&`，PowerShell 用 `--%` 前缀。

## Snapshots

每次命令后会自动附当前页面快照（文件路径形式）：

```bash
> playwright-cli goto https://example.com
### Page
- Page URL: https://example.com/
- Page Title: Example Domain
### Snapshot
[Snapshot](.playwright-cli/page-2026-02-14T19-22-42-679Z.yml)
```

按需快照（可组合）：

```bash
playwright-cli snapshot --filename=after-click.yaml   # 固定文件名
playwright-cli snapshot "#main"                       # 只拍某元素
playwright-cli snapshot --depth=4                     # 限深度省 token
playwright-cli snapshot --boxes                      # 带包围盒
playwright-cli find "Add to cart"                     # 大快照用 find 检索
```

## Targeting elements

默认用快照里的 ref 操作；也支持 CSS 选择器与 Playwright locator：

```bash
playwright-cli click e15
playwright-cli click "#main > button.submit"
playwright-cli click "getByRole('button', { name: 'Submit' })"
playwright-cli click "getByTestId('submit-button')"
```

## Browser Sessions

```bash
playwright-cli -s=mysession open example.com --persistent
playwright-cli -s=mysession click e6
playwright-cli -s=mysession close      # 停一个命名浏览器
playwright-cli -s=mysession delete-data
playwright-cli list
playwright-cli close-all              # 关全部
playwright-cli kill-all               # 强杀全部浏览器进程
```

## Installation

没有全局 `playwright-cli` 时先试本地：`npx --no-install playwright --version`；本地可用则所有命令用 `npx playwright cli`。否则全局安装：`npm install -g @playwright/cli@latest`。

## Example: Interactive session

需要 UI review / 设计反馈时，让用户在真实页面上画框评论，你会收到标注截图、区域快照与用户备注：

```bash
playwright-cli open https://example.com
playwright-cli show --annotate
```

## Specific tasks

* Running and Debugging Playwright tests - [references/playwright-tests.md](references/playwright-tests.md)
* Request mocking - [references/request-mocking.md](references/request-mocking.md)
* Running Playwright code - [references/running-code.md](references/running-code.md)
* Browser session management - [references/session-management.md](references/session-management.md)
* Storage state (cookies, localStorage) - [references/storage-state.md](references/storage-state.md)
* Test generation (plan / generate / heal) - [references/test-generation.md](references/test-generation.md)
* Tracing - [references/tracing.md](references/tracing.md)
* Video recording - [references/video-recording.md](references/video-recording.md)
* Inspecting element attributes - [references/element-attributes.md](references/element-attributes.md)
