package agent

// COLD-DIGEST-1（0.18.134）：压缩失败后的确定性兜底摘要。独立新文件。

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestColdFallbackDigest(t *testing.T) {
	nodes := map[int64]*db.Node{
		1: {ID: 1, Payload: []byte(`{"summary":"发现登录接口"}`)},
		2: {ID: 2, Payload: []byte(`{"summary":"确认存在 SQL 注入"}`)},
	}
	got := coldFallbackDigest(block{Members: []int64{1, 2}}, nodes)
	if !strings.Contains(got, "登录接口") || !strings.Contains(got, "SQL 注入") {
		t.Fatalf("兜底摘要应拼接成员摘要: %q", got)
	}
	// 超过上限要截断。
	long := map[int64]*db.Node{1: {ID: 1, Payload: []byte(`{"summary":"` + strings.Repeat("长", 2000) + `"}`)}}
	if n := len([]rune(coldFallbackDigest(block{Members: []int64{1}}, long))); n > coldFallbackMaxRunes {
		t.Fatalf("兜底摘要必须截断到 %d，实际 %d", coldFallbackMaxRunes, n)
	}
	// 无摘要 ⇒ 空串（仍按失败处理）。
	if got := coldFallbackDigest(block{Members: []int64{99}}, nodes); got != "" {
		t.Fatalf("无素材应返回空串: %q", got)
	}
}
