package server

// AUDIT-CACHE-FIFO-1：裁决缓存满时确定性 FIFO 淘汰，禁止随机删（不增熵）。

import (
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/internal/sod"
)

func TestAuditorCacheEvictsDeterministicFIFO(t *testing.T) {
	c := newAuditorCache()
	for i := 0; i < auditorCacheMax; i++ {
		c.put(fmt.Sprintf("k-%d", i), sod.AuditorVerdict{})
	}
	// 插入新键 ⇒ 按插入序最旧的 k-0 必须被确定性淘汰，其余仍在。
	c.put("new-key", sod.AuditorVerdict{})
	if _, ok := c.get("k-0"); ok {
		t.Fatal("FIFO 应淘汰最旧的 k-0")
	}
	if len(c.entries) != auditorCacheMax {
		t.Fatalf("缓存应维持上限 %d，实际 %d", auditorCacheMax, len(c.entries))
	}
	if _, ok := c.get("k-1"); !ok {
		t.Fatal("k-1 不应被淘汰")
	}
	if _, ok := c.get("new-key"); !ok {
		t.Fatal("新键应命中")
	}
}
