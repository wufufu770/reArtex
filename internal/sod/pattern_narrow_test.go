package sod

import (
	"fmt"
	"testing"
)

// CARD-07：模式键仅允许单 URL/单目标；精确键与模式键分池互不挤占。
func TestPatternKeySingleTargetAndPoolSplit(t *testing.T) {
	c := NewCache(512, "pattern-narrow")
	single := []byte(`{"command":"curl -sS https://a.example/v1/x"}`)
	multiURL := []byte(`{"command":"curl -sS https://a.example/v1/x https://b.example/v2/y"}`)
	multiHostShell := []byte(`{"command":"curl https://a.example/x; wget https://b.example/y"}`)
	if _, ok := c.PatternKey("Bash", single); !ok {
		t.Fatal("单 URL curl 应有模式键")
	}
	for name, payload := range map[string][]byte{"multi-url": multiURL, "multi-host": multiHostShell} {
		if k, ok := c.PatternKey("Bash", payload); ok {
			t.Fatalf("%s 不得生成模式键（只取首个 host 会缩窄纵深防御面）: %s", name, k)
		}
	}
	if _, ok := c.PatternKey("WebFetch", []byte(`{"url":"https://a.example/x"}`)); !ok {
		t.Fatal("WebFetch 单目标应有模式键")
	}

	// 精确池灌满 512+ 后，模式池条目不被挤掉。
	pk, ok := c.PatternKey("Bash", single)
	if !ok {
		t.Fatal("模式键生成失败")
	}
	c.Put(pk, NormalizerResult{})
	for i := 0; i < 600; i++ {
		c.Put(c.Key("Bash", fmt.Sprintf("payload-%d", i), 1, "scope", "worker#1"), NormalizerResult{})
	}
	if _, ok := c.Get(pk); !ok {
		t.Fatal("精确池压力不得淘汰模式池条目")
	}
	if c.PatternLen() != 1 || c.Len() > 512+2048 {
		t.Fatalf("池计数异常: total=%d pattern=%d", c.Len(), c.PatternLen())
	}
}
