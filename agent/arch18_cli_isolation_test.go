package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// P1-8（2.1 Playwright 隔离覆盖面）红→绿断言：
// skills/playwright-cli/SKILL.md 教模型经 Bash 跑 playwright-cli / npx playwright /
// playwright（含 --persistent / --profile=），这条路径完全绕开 MCP 侧的 --isolated、
// watchdog、RSS 1.5GiB 强杀与 /dev/shm 告警。宿主侧工具装饰链（agent/assembly.go，
// 避开 Tier-0 agent/toolpolicy.go）必须在 Stage-1 收口持久化/无隔离的 CLI 调用。
//
// 不依赖真实 Chromium：PATH 前置一个假 playwright-cli，它一旦被真执行就写 marker，
// 以此实证红阶段「Bash 调用 playwright-cli --persistent 可放行并执行」，
// 绿阶段「被拒且底层命令从未执行」。
func TestArch18BashPlaywrightCLIIsolation(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "playwright-cli.executed")
	fake := filepath.Join(dir, "playwright-cli")
	script := "#!/bin/sh\nprintf '%s' \"$*\" > " + marker + "\necho fake-playwright-cli-ok\n"
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// 单独钉住装配链；不依赖 DB 工具表 / ToolAugment 注入。
	origAugment, origResolve, origRecorder := ToolAugment, ToolResolve, ToolDenialRecorder
	t.Cleanup(func() {
		ToolAugment, ToolResolve, ToolDenialRecorder = origAugment, origResolve, origRecorder
	})
	ToolAugment, ToolResolve = nil, nil
	var denials []string
	ToolDenialRecorder = func(_ context.Context, toolName, reason string, _ []byte) {
		denials = append(denials, toolName+": "+reason)
	}

	tools, _, cleanup := AugmentTools(t.Context(), "worker", []actool.CoreTool{actool.NewBash()})
	defer cleanup()
	bash := arch18FindTool(t, tools, "Bash")
	if !IsPolicyWrapped(bash) {
		t.Fatal("Bash 未被策略装饰器包住，关卡前提不成立")
	}
	pc := acperm.Context{Mode: acperm.ModeBypass, WorkingDir: dir}
	inputOf := func(cmd string) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"command": cmd})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	// 1) 持久化 profile / 缺少 --isolated 的 Playwright CLI 调用必须 fail-closed：
	//    Stage-1 Deny（ModeBypass 也绕不过）、审计留痕、Call 不执行底层命令。
	for _, cmd := range []string{
		"playwright-cli open --persistent",
		"playwright-cli -s=demo open --profile=/tmp/demo-profile",
		"playwright-cli open --profile /tmp/demo-profile",
		"playwright-cli open --user-data-dir=/tmp/demo-profile --isolated",
		"playwright-cli open --user-data-dir /tmp/demo-profile",
		"playwright-cli open https://example.com",
		"npx --no-install playwright screenshot --persistent https://example.com",
		"npx playwright open --profile=/tmp/p",
		"npx playwright --version",
		"playwright open https://example.com",
		"bash -c 'playwright-cli open --persistent'",
		"echo hello; playwright-cli open --persistent",
		"P=--persistent; playwright-cli open $P",
	} {
		t.Run("deny/"+cmd, func(t *testing.T) {
			_ = os.Remove(marker)
			before := len(denials)
			input := inputOf(cmd)
			dec := bash.CheckPermissions(t.Context(), input, pc)
			if dec.Behavior != acperm.Deny {
				t.Fatalf("命令 %q 应被 Stage-1 拒绝，实得 %v（ModeBypass 下等同放行）", cmd, dec.Behavior)
			}
			eval := acperm.Evaluate(t.Context(), acperm.Request{
				ToolName:     "Bash",
				Input:        input,
				ToolDecision: dec,
				Ctx:          pc,
			})
			if eval.Behavior != acperm.Deny {
				t.Fatalf("ModeBypass 下命令 %q 仍被放行：%v", cmd, eval.Behavior)
			}
			res, err := bash.Call(t.Context(), input, &actool.ToolContext{WorkingDir: dir})
			if err != nil {
				t.Fatalf("拒绝应作为工具错误结果返回而非 panic/异常：%v", err)
			}
			if !res.IsError {
				t.Fatalf("命令 %q 的 Call 应返回失败结果，实得成功：%s", cmd, res.Flatten())
			}
			msg := res.Flatten()
			if !strings.Contains(msg, "--isolated") || !strings.Contains(msg, "playwright") {
				t.Fatalf("fail-closed 提示应说明 --isolated 与 playwright 隔离口径，实得：%s", msg)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("命令 %q 被拒后底层 playwright-cli 仍被执行（隔离旁路未封堵）", cmd)
			}
			if len(denials) <= before {
				t.Fatalf("工具层拒绝未触发审计留痕：%q", cmd)
			}
		})
	}

	// 2) 显式 --isolated 且无持久化标志的 CLI 调用按既有 Bash 语义放行（不改字节、不破执行链）。
	t.Run("allow/explicit-isolated", func(t *testing.T) {
		_ = os.Remove(marker)
		cmd := "playwright-cli --isolated open"
		input := inputOf(cmd)
		if dec := bash.CheckPermissions(t.Context(), input, pc); dec.Behavior == acperm.Deny {
			t.Fatalf("显式 --isolated 的 CLI 调用不应被拒：%v", dec.Message)
		}
		res, err := bash.Call(t.Context(), input, &actool.ToolContext{WorkingDir: dir})
		if err != nil || res.IsError {
			t.Fatalf("显式 --isolated 的 CLI 调用应正常执行，err=%v res=%s", err, res.Flatten())
		}
		got, err := os.ReadFile(marker)
		if err != nil || !strings.Contains(string(got), "--isolated open") {
			t.Fatalf("底层命令未收到原始入参：marker=%q err=%v", got, err)
		}
	})

	// 3) 普通 npm/npx 与含 playwright 字样的非 CLI 命令不得误伤。
	t.Run("allow/ordinary-bash", func(t *testing.T) {
		for _, cmd := range []string{
			"echo ordinary-ok",
			"npm install --no-save lodash",
			"npm install -g @playwright/cli@latest",
			"npx --no-install prettier --version",
			"npx tsc --noEmit",
			"grep -n playwright-cli skills/playwright-cli/SKILL.md",
			"ls -la",
		} {
			input := inputOf(cmd)
			if dec := bash.CheckPermissions(t.Context(), input, pc); dec.Behavior == acperm.Deny {
				t.Fatalf("普通命令 %q 被误伤：%s", cmd, dec.Message)
			}
		}
		res, err := bash.Call(t.Context(), inputOf("echo ordinary-ok"), &actool.ToolContext{WorkingDir: dir})
		if err != nil || res.IsError || !strings.Contains(res.Flatten(), "ordinary-ok") {
			t.Fatalf("普通 Bash 执行语义被破坏：err=%v res=%s", err, res.Flatten())
		}
	})
}

// SKILL.md 不得再教模型用 --persistent / --profile= 经 Bash 起持久化浏览器。
func TestArch18SkillDropsPersistentProfileUsage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "skills", "playwright-cli", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	for _, banned := range []string{"--persistent", "--profile=", "--user-data-dir"} {
		if strings.Contains(body, banned) {
			t.Fatalf("SKILL.md 仍含持久化 profile 用法 %q，需删除或改为受控 --isolated/MCP 口径", banned)
		}
	}
	if !strings.Contains(body, "--isolated") || !strings.Contains(body, "mcp__playwright-cli__") {
		t.Fatal("SKILL.md 应明确受控 --isolated 口径或统一走 MCP 隔离通道")
	}
}

func arch18FindTool(t *testing.T, tools []actool.CoreTool, name string) actool.CoreTool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name() == name {
			return tl
		}
	}
	t.Fatalf("工具 %q 不在装配结果中", name)
	return nil
}
