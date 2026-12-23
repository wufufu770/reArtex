package server

// BROWSER-1（0.18.96）：录制代理同步的 canonical 目标必须是真正启用、全 agent
// 可见的 MCP 行（playwright-cli）。旧的 browser 行用 npx 启动，在 stdio 命令守卫下
// 即使启用也连不上。独立新文件，不改既有测试。
//
// 说明：skill frontmatter（mcps: [browser] → [playwright-cli]）的修正被拆到
// SKILL-TRIM-1 —— skills/*/SKILL.md 有 300 行绝对帽，该文件 421 行，必须先缩行。

import "testing"

func TestBrowserMCPNameIsCanonicalPlaywrightCLI(t *testing.T) {
	if browserMCPName != "playwright-cli" {
		t.Fatalf("browserMCPName = %q，必须指向默认启用且全 agent 可见的行", browserMCPName)
	}
}
