package llm

import (
	"encoding/json"
	"testing"
)

// TestOpenAIBuildBodyDynamicBoundary 钉死任务 1.4 ④：
// OpenAI 通道与 Anthropic 同口径按 DynamicBoundary 拆分 system，
// 稳态段作为首个 system 消息进缓存前缀，动态段落在尾部独立 system 消息，
// 动态段变化不改变稳态前缀消息字节；既有 messages/tools 语义不变。
func TestOpenAIBuildBodyDynamicBoundary(t *testing.T) {
	p := openaiProvider{cfg: Config{Format: FormatOpenAI, Model: "m", APIKey: "k"}}
	sys := []string{"稳定系统主体", "全局 MCP 块", "本次意图的专属工作目录 `/data/tasks/42/i7`", "\n\n当前时间：2026-01-01 00:00:00 CST"}
	req := CompletionRequest{
		System:          sys,
		DynamicBoundary: 2,
		Messages:        []Message{UserText("go")},
		Tools:           []ToolSchema{{Name: "Read", Description: "read", InputSchema: map[string]any{"type": "object"}}},
	}
	body, err := p.buildBody(req, false)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("messages=%d want 3 (静态 system + 动态 system + user)", len(decoded.Messages))
	}
	if decoded.Messages[0].Role != "system" || decoded.Messages[0].Content != "稳定系统主体\n\n全局 MCP 块" {
		t.Fatalf("稳态前缀消息不符: %+v", decoded.Messages[0])
	}
	if decoded.Messages[1].Role != "system" || decoded.Messages[1].Content != "本次意图的专属工作目录 `/data/tasks/42/i7`\n\n当前时间：2026-01-01 00:00:00 CST" {
		t.Fatalf("动态尾段消息不符: %+v", decoded.Messages[1])
	}
	if decoded.Messages[2].Role != "user" || decoded.Messages[2].Content != "go" {
		t.Fatalf("用户消息语义被改: %+v", decoded.Messages[2])
	}
	if len(decoded.Tools) != 1 || decoded.Tools[0].Function.Name != "Read" {
		t.Fatalf("工具列表语义被改: %+v", decoded.Tools)
	}

	// 动态段逐轮变化 ⇒ 稳态前缀消息逐字不变。
	req.System[2] = "本次意图的专属工作目录 `/data/tasks/42/i8`"
	body2, err := p.buildBody(req, false)
	if err != nil {
		t.Fatal(err)
	}
	var decoded2 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body2, &decoded2); err != nil {
		t.Fatal(err)
	}
	if decoded2.Messages[0].Content != decoded.Messages[0].Content {
		t.Fatalf("动态段变化打掉了稳态前缀: %q vs %q", decoded2.Messages[0].Content, decoded.Messages[0].Content)
	}
	if decoded2.Messages[1].Content == decoded.Messages[1].Content {
		t.Fatal("动态尾段未随逐请求内容变化")
	}
}

func TestOpenAIBuildBodyDynamicBoundaryDisabledOrWholeStatic(t *testing.T) {
	p := openaiProvider{cfg: Config{Format: FormatOpenAI, Model: "m", APIKey: "k"}}
	cases := []struct {
		name     string
		boundary int
		wantSys  string
	}{
		{"boundary=0 → 单条 system", 0, "a\n\nb"},
		{"boundary>=len → 整段静态单条 system", 5, "a\n\nb"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, err := p.buildBody(CompletionRequest{
				System: []string{"a", "b"}, DynamicBoundary: c.boundary,
				Messages: []Message{UserText("hi")},
			}, false)
			if err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatal(err)
			}
			if len(decoded.Messages) != 2 || decoded.Messages[0].Role != "system" || decoded.Messages[0].Content != c.wantSys {
				t.Fatalf("messages=%+v want leading system %q", decoded.Messages, c.wantSys)
			}
		})
	}
}
