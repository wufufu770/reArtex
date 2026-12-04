package agent

import (
	"strings"
	"testing"
	"time"
)

// TestChatNowVarRenders verifies the universal {{.Now}} runtime variable: a custom
// (chat) agent prompt referencing it in its TAIL paragraph still renders the live
// server time — now as the DYNAMIC segment (G-02), re-rendered fresh each turn and
// kept outside the cache boundary, instead of failing template execution.
func TestChatNowVarRenders(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	PromptOverride = func(key string) (string, bool) {
		if key == "tec_benchmark" {
			return "当前时间：{{.Now}}", true
		}
		return "", false
	}

	stable, dyn := chatSystem("tec_benchmark", "/app/data", "/tmp/x")
	if !strings.Contains(dyn, "当前时间：") {
		t.Fatalf("custom prompt body missing from dynamic segment: stable=%q dyn=%q", stable, dyn)
	}
	year := time.Now().Format("2006")
	if !strings.Contains(dyn, year) {
		t.Fatalf("{{.Now}} did not render the live time (want year %s): %q", year, dyn)
	}
	// G-02：时间不得再出现在稳定段（缓存前缀）里。
	if strings.Contains(stable, "当前时间：") || strings.Contains(stable, year) {
		t.Fatalf("稳定段泄漏了时间信息: %q", stable)
	}
	if !strings.Contains(stable, "文件输出规约") {
		t.Fatalf("稳定段缺代码持有的 workdir 尾段: %q", stable)
	}
}

// TestChatDataDirVarRenders verifies the universal {{.DataDir}} runtime variable:
// a custom prompt referencing it renders the server data root (s.m.dir), rather
// than failing template execution and falling back to DefaultAssistantPrompt.
func TestChatDataDirVarRenders(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	PromptOverride = func(key string) (string, bool) {
		return "数据根目录：{{.DataDir}}", true
	}

	stable, dyn := chatSystem("tec_benchmark", "/app/data", "/tmp/x")
	if !strings.Contains(stable, "数据根目录：/app/data") {
		t.Fatalf("{{.DataDir}} did not render the data root: %q", stable)
	}
	if dyn != "" {
		t.Fatalf("无 {{.Now}} 的模板动态段应为空: %q", dyn)
	}
}

// TestChatUnknownVarFallsBack verifies an out-of-catalog {{.X}} still degrades
// safely to the default assistant prompt (never a half-rendered prompt).
func TestChatUnknownVarFallsBack(t *testing.T) {
	prev := PromptOverride
	defer func() { PromptOverride = prev }()

	PromptOverride = func(key string) (string, bool) {
		return "引用了不存在的变量：{{.Bogus}}", true
	}

	stable, _ := chatSystem("whatever", "/app/data", "/tmp/x")
	if strings.Contains(stable, "引用了不存在的变量") {
		t.Fatalf("broken template should have fallen back, got custom body: %q", stable)
	}
	if !strings.Contains(stable, DefaultAssistantPrompt) {
		t.Fatalf("expected fallback to DefaultAssistantPrompt, got: %q", stable)
	}
}
