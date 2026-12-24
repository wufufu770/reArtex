package server

// ARCH-CFG-DEDUP-1：三条 profile→agent.Config 路径共用唯一映射，字段不漏搬。

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestConfigFromProfileMapsAllFields(t *testing.T) {
	s := &Server{m: &Manager{}}
	p := &db.LLMProfile{
		Format: "openai", Model: "m1", BaseURL: "https://api.example.com",
		APIKey: "k", Proxy: "http://127.0.0.1:8788", Models: []string{"m1", "m2"},
		RatePerSecond: 3, RatePerMinute: 60, ContextWindowK: 128,
		ThinkingType: "enabled", ReasoningEffort: "high", Streaming: true,
		MaxTokens: 4096, MaxTokensField: "max_completion_tokens", SessionHeaderKey: "X-Session",
	}
	cfg, ok := s.configFromProfile(p, "https://override.example.com")
	if !ok {
		t.Fatal("有 APIKey 应 ok")
	}
	if cfg.Model != "m1" || cfg.BaseURL != "https://override.example.com" || cfg.APIKey != "k" ||
		cfg.Proxy != p.Proxy || len(cfg.Models) != 2 || cfg.RatePerSecond != 3 || cfg.RatePerMinute != 60 ||
		cfg.ContextWindowK != 128 || cfg.ThinkingType != "enabled" || cfg.ReasoningEffort != "high" ||
		!cfg.Stream || cfg.MaxTokens != 4096 || cfg.MaxTokensField != "max_completion_tokens" ||
		cfg.SessionHeaderKey != "X-Session" {
		t.Fatalf("字段映射不完整: %+v", cfg)
	}
	if _, ok := s.configFromProfile(&db.LLMProfile{}, ""); ok {
		t.Fatal("空 APIKey 应返回 false")
	}
}
