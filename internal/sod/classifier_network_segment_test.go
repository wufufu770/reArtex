package sod

// C-CL-2b（0.18.121）：网络目标按段归属。只读搜索段里的 URL 字面量只是搜索
// 模式，不算连接目标；网络工具段与非只读段照旧。独立新文件，不改既有测试。

import "testing"

func TestExtractHostsForToolSegmentAttribution(t *testing.T) {
	// 只读搜索：URL 只是模式，不是目标。
	body := `{"command": "grep -rn \"https://example.com\" ."}`
	if hosts := extractHostsForTool("Bash", body); len(hosts) != 0 {
		t.Fatalf("只读搜索里的 URL 不得成为目标: %v", hosts)
	}
	// 真正的出网段：照旧提取。
	body = `{"command": "curl https://example.com/api"}`
	hosts := extractHostsForTool("Bash", body)
	if len(hosts) != 1 || hosts[0] != "example.com" {
		t.Fatalf("curl 段应提取目标: %v", hosts)
	}
	// 混合：搜索段的 URL 不算，出网段的算。
	body = `{"command": "grep -rn http://noise.example . ; curl http://real.example/x"}`
	hosts = extractHostsForTool("Bash", body)
	if len(hosts) != 1 || hosts[0] != "real.example" {
		t.Fatalf("混合命令应只保留出网段目标: %v", hosts)
	}
	// 非命令工具：整串照旧。
	if hosts := extractHostsForTool("web_fetch", `{"url":"https://example.com"}`); len(hosts) == 0 {
		t.Fatal("非命令工具应保持整串提取")
	}
}

func TestCommandTouchesNetworkSegmentAttribution(t *testing.T) {
	if commandTouchesNetwork(`grep -rn "https://example.com" .`) {
		t.Fatal("只读搜索段里的 URL 不得触发出网判定")
	}
	if !commandTouchesNetwork(`curl https://example.com`) {
		t.Fatal("curl 段必须触发出网判定")
	}
	if !commandTouchesNetwork(`grep -rn http://noise.example . ; wget http://real.example/x`) {
		t.Fatal("混合命令中存在出网段时必须触发")
	}
	// 解析失败：宁多判。
	if !commandTouchesNetwork(`cat "unterminated https://example.com`) {
		t.Fatal("解析失败应按整串判定")
	}
}
