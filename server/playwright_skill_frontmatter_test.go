package server

// SKILL-TRIM-1（0.18.98）：playwright-cli skill 的 mcps 门控必须指向真正启用、
// 全 agent 可见的 MCP 行（playwright-cli），而不是被判死的旧 browser 行。
// 同时钉住 300 行绝对帽（rsi_guard 规则），防止再次膨胀。
// 纯读文件测试，不需要数据库；独立新文件，不改既有测试。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlaywrightCLISkillFrontmatterAndCap(t *testing.T) {
	path := filepath.Join("..", "skills", "playwright-cli", "SKILL.md")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 skill: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) > 300 {
		t.Fatalf("SKILL.md 共 %d 行，超过 300 行绝对帽（rsi_guard 规则）", len(lines))
	}
	var mcpLine string
	for _, line := range lines[:8] {
		if strings.HasPrefix(strings.TrimSpace(line), "mcps:") {
			mcpLine = strings.TrimSpace(line)
			break
		}
	}
	if mcpLine != "mcps: [playwright-cli]" {
		t.Fatalf("frontmatter 应为 mcps: [playwright-cli]，实际 %q", mcpLine)
	}
}
