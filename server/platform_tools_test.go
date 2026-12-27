package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSkillTools functionally exercises create_skill + update_skill_file against a
// temp skill dir；A-02 起信任记录必须落库，使用本包派生测试库。
func TestSkillTools(t *testing.T) {
	dir := t.TempDir()
	pg := trustTestDBScoped(t, "my-skill")
	s := &Server{skillDir: dir, m: &Manager{pg: pg}}

	// create_skill writes a spec-compliant SKILL.md.
	in, _ := json.Marshal(map[string]any{
		"name": "my-skill", "description": "does X", "instructions": "## do\n1. a",
	})
	res, err := s.toolCreateSkill().Call(context.Background(), in, nil)
	if err != nil || res.IsError {
		t.Fatalf("create_skill: err=%v result=%+v", err, res)
	}
	md, err := os.ReadFile(filepath.Join(dir, "my-skill", "SKILL.md"))
	if err != nil {
		t.Fatalf("SKILL.md not written: %v", err)
	}
	if !strings.Contains(string(md), "name: my-skill") || !strings.Contains(string(md), "description: does X") || !strings.Contains(string(md), "1. a") {
		t.Fatalf("SKILL.md content:\n%s", md)
	}

	// creating the same skill again fails.
	if r, _ := s.toolCreateSkill().Call(context.Background(), in, nil); !r.IsError {
		t.Fatal("duplicate create should error")
	}

	// invalid name rejected.
	bad, _ := json.Marshal(map[string]any{"name": "Bad Name", "description": "x"})
	if r, _ := s.toolCreateSkill().Call(context.Background(), bad, nil); !r.IsError {
		t.Fatal("invalid skill name should error")
	}

	// update_skill_file writes a nested script; path traversal is rejected.
	up, _ := json.Marshal(map[string]any{"name": "my-skill", "file": "scripts/run.py", "content": "print(1)"})
	if r, err := s.toolUpdateSkillFile().Call(context.Background(), up, nil); err != nil || r.IsError {
		t.Fatalf("update_skill_file: err=%v result=%+v", err, r)
	}
	got, err := os.ReadFile(filepath.Join(dir, "my-skill", "scripts", "run.py"))
	if err != nil || string(got) != "print(1)" {
		t.Fatalf("nested file not written: %v %q", err, got)
	}
	evil, _ := json.Marshal(map[string]any{"name": "my-skill", "file": "../escape.txt", "content": "x"})
	if r, _ := s.toolUpdateSkillFile().Call(context.Background(), evil, nil); !r.IsError {
		t.Fatal("path traversal should be rejected")
	}
}

// validateMCPDefinition 是 guard 硬拦之外的兜底层，用例要覆盖两类真实绕过动机：
// 用 stdio 包执行器拿下 root 代码执行，或用 http/sse 把平台变成已认证 SSRF 原语。
//
// 夹具用 RFC 5737 文档保留地址与通用端口（9001/9002），不写真实 MCP 服务地址：
// 这些文件会进版本库，而真实地址与端口会连带暴露本机 MCP 拓扑。
//
// 夹具用 RFC 5737 文档保留地址，不写真实 MCP 服务地址：这些文件会进版本库，
// 真实地址会连带暴露本机 MCP 拓扑。
func TestValidateMCPDefinitionRejectsRisky(t *testing.T) {
	cases := []struct {
		desc string
		in   mcpToolInput
	}{
		{"stdio 用 npx", mcpToolInput{Transport: "stdio", Command: "npx"}},
		{"stdio 用 bash", mcpToolInput{Transport: "stdio", Command: "/bin/bash"}},
		{"stdio 用 python3", mcpToolInput{Transport: "stdio", Command: "python3"}},
		{"stdio 命令为空", mcpToolInput{Transport: "stdio"}},
		{"file 协议", mcpToolInput{Transport: "http", URL: "file:///etc/passwd"}},
		{"缺 host", mcpToolInput{Transport: "http", URL: "http://"}},
		{"内嵌 userinfo", mcpToolInput{Transport: "http", URL: "http://u:p@203.0.113.10:9001/mcp"}},
		{"未知 transport", mcpToolInput{Transport: "grpc", URL: "http://x"}},
	}
	for _, c := range cases {
		if _, err := validateMCPDefinition(&c.in); err == nil {
			t.Fatalf("%s 应被拒: %+v", c.desc, c.in)
		}
	}
}

func TestValidateMCPDefinitionAllowsNormal(t *testing.T) {
	for _, u := range []string{
		"http://203.0.113.10:9001/mcp",
		"https://mcp.example.com/sse",
		"http://203.0.113.10:9002/sse",
	} {
		in := mcpToolInput{Transport: "http", URL: u}
		if tr, err := validateMCPDefinition(&in); err != nil || tr != "" {
			t.Fatalf("正常 URL %s 被误伤: %v", u, err)
		}
	}
	// A-07（0.15.81）：校验要求命令解析出真实路径——夹具从写死的
	// /usr/bin/playwright-mcp（多数环境不存在，旧逻辑只查形态所以碰巧过）改为
	// 真实临时二进制；不存在的命令在登记期就该报错，而不是留到拨号期才炸。
	bin := filepath.Join(t.TempDir(), "playwright-mcp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	in := mcpToolInput{Transport: "stdio", Command: bin}
	got, err := validateMCPDefinition(&in)
	if err != nil {
		t.Fatalf("本地绝对路径 stdio 应放行: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("命令应规范化为绝对路径，得到 %q", got)
	}
}
