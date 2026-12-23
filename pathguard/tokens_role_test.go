package pathguard

// C-PG-1（0.18.118）：argv 角色判定。读秘密正是要拦的，所以不做只读豁免：
// 只把「搜索模式/脚本/程序位」从路径候选中剔除，cd 基目录只取真实 cd 段。
// 独立新文件，不改既有测试。

import (
	"reflect"
	"testing"
)

func TestShellBasesOnlyFromRealCdSegments(t *testing.T) {
	// 引号/搜索模式里的 cd 不算基目录。
	if got := shellBases(`grep -rn "cd /app" .`, "/w"); len(got) != 0 {
		t.Fatalf("模式里的 cd 不得成为基目录: %v", got)
	}
	// 真实 cd 段算。
	if got := shellBases(`cd /app && cat jwt.key`, "/w"); !reflect.DeepEqual(got, []string{"/app"}) {
		t.Fatalf("真实 cd 段应成为基目录: %v", got)
	}
	// 不带参数的 cd 回落到家目录（非空）。
	if got := shellBases(`cat x; cd`, "/w"); len(got) != 1 {
		t.Fatalf("裸 cd 应回落到家目录: %v", got)
	}
	// pushd 同上。
	if got := shellBases(`pushd /srv && ls`, "/w"); !reflect.DeepEqual(got, []string{"/srv"}) {
		t.Fatalf("pushd 应成为基目录: %v", got)
	}
}

func TestRoleFilteredTokens(t *testing.T) {
	contains := func(toks []string, want string) bool {
		for _, tok := range toks {
			if tok == want {
				return true
			}
		}
		return false
	}
	// grep 的模式位剔除，路径位保留。
	toks := roleFilteredTokens(`grep -rn "jwt.key" .`)
	if contains(toks, "jwt.key") {
		t.Fatalf("grep 模式位不得作为路径候选: %v", toks)
	}
	if !contains(toks, ".") {
		t.Fatalf("grep 的路径参数应保留: %v", toks)
	}
	// cat 的参数是文件：保留。
	if toks := roleFilteredTokens(`cat jwt.key`); !contains(toks, "jwt.key") {
		t.Fatalf("cat 的文件参数必须保留: %v", toks)
	}
	// sed 脚本位剔除，文件位保留。
	toks = roleFilteredTokens(`sed -n '/jwt.key/p' secrets.txt`)
	if contains(toks, "/jwt.key/p") || contains(toks, "jwt.key") {
		t.Fatalf("sed 脚本位不得作为路径候选: %v", toks)
	}
	if !contains(toks, "secrets.txt") {
		t.Fatalf("sed 文件参数应保留: %v", toks)
	}
	// find 的 -name 模式值剔除。
	toks = roleFilteredTokens(`find /app -name jwt.key`)
	if contains(toks, "jwt.key") {
		t.Fatalf("find -name 模式值不得作为路径候选: %v", toks)
	}
	if !contains(toks, "/app") {
		t.Fatalf("find 的起始路径应保留: %v", toks)
	}
	// 未知命令不跳过（宁多判）。
	if toks := roleFilteredTokens(`customtool jwt.key`); !contains(toks, "jwt.key") {
		t.Fatalf("未知命令必须全收: %v", toks)
	}
}
