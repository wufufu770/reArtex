package server

// AMBER-SIMPLIFY-1：删 stdlib 重复包装与死函数，init 槽装配显式化，curator 去 N+1 HTTP。

import (
	"os"
	"strings"
	"testing"
)

func TestAmberVetoComplexityRemoved(t *testing.T) {
	for _, f := range []string{"amber_client.go", "amber_curator.go", "veto_client.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		for _, dead := range []string{"func amberSearch(", "func osGetenv(", "func urlQueryEscape(", "func stringHasPrefix(", "var _ = func()"} {
			if strings.Contains(src, dead) {
				t.Fatalf("%s 仍含可淘汰复杂度: %s", f, dead)
			}
		}
	}
}
