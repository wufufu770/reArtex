package server

// 步骤 3 死代码/路由唯一性护栏：ServeMux 对重复 pattern 直接 panic，
// 静态扫描 server/*.go 保证每个 METHOD + path 只注册一次。

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var reHandleFunc = regexp.MustCompile(`HandleFunc\("([A-Z]+) (/[^"]+)"`)

func TestRouteRegistrationsAreUnique(t *testing.T) {
	entries, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, f := range entries {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		fp, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(fp)
		line := 0
		for sc.Scan() {
			line++
			if m := reHandleFunc.FindStringSubmatch(sc.Text()); m != nil {
				key := m[1] + " " + m[2]
				where := fmt.Sprintf("%s:%d", f, line)
				if prev, dup := seen[key]; dup {
					t.Fatalf("重复路由 %q：%s 与 %s（ServeMux 会 panic）", key, prev, where)
				}
				seen[key] = where
			}
		}
		_ = fp.Close()
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) < 100 {
		t.Fatalf("扫描到的路由过少（%d），护栏可能失效", len(seen))
	}
}
