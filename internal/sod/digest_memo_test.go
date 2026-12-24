package sod

// CANON-DIGEST-MEMO-1：有界确定性记忆化与无缓存计算逐字节等价，且上界有界。

import (
	"fmt"
	"strings"
	"testing"
)

func TestCanonicalDigestMemoEquivalenceAndBound(t *testing.T) {
	cases := [][]byte{
		nil,
		[]byte(`{"b":2,"a":1}`),
		[]byte(`{ "a": 1, "b": 2 }`),
		[]byte(`not-json`),
		[]byte(strings.Repeat("x", canonMemoMaxBytes+1)), // 超大载荷不缓存
	}
	for _, p := range cases {
		if got, want := CanonicalDigest(p), canonicalDigestUncached(p); got != want {
			t.Fatalf("记忆化结果不一致: got=%s want=%s", got, want)
		}
	}
	// 重复调用命中缓存仍等价。
	for _, p := range cases[:3] {
		if got, want := CanonicalDigest(p), canonicalDigestUncached(p); got != want {
			t.Fatalf("二次命中结果不一致: got=%s want=%s", got, want)
		}
	}
	// 超过条目上限后确定性 FIFO，不无界增长。
	for i := 0; i < canonMemoMaxEntries+8; i++ {
		p := []byte(fmt.Sprintf(`{"k":%d}`, i))
		if got, want := CanonicalDigest(p), canonicalDigestUncached(p); got != want {
			t.Fatalf("条目 %d 摘要不一致", i)
		}
	}
	canonMemoMu.Lock()
	n := len(canonMemo)
	order := len(canonMemoOrder)
	canonMemoMu.Unlock()
	if n > canonMemoMaxEntries || order > canonMemoMaxEntries {
		t.Fatalf("记忆化无界增长: entries=%d order=%d", n, order)
	}
}
