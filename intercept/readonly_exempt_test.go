package intercept

// C-IC-1（0.18.116）：内置入参正则规则对全只读命令豁免；自定义规则不变。
// 纯函数测试（直接构造 compiledRule），不需要数据库；独立新文件。

import (
	"regexp"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func compiled(name, target, matchType, pattern string) compiledRule {
	return compiledRule{
		InterceptRule: db.InterceptRule{
			Name: name, MatchTarget: target, MatchType: matchType, Pattern: pattern,
		},
		re: regexp.MustCompile(pattern),
	}
}

func TestBuiltinRuleExemptsReadOnlyCommand(t *testing.T) {
	r := compiled("[内置] 破坏性命令", "tool_input", "regex", `rm\s+-rf`)
	// 只读搜索里出现危险词：豁免。
	if ruleMatches(r, "Bash", []byte(`{"command":"grep -rn \"rm -rf\" ."}`), "") {
		t.Fatal("只读命令不应命中内置规则")
	}
	// 真执行：命中。
	if !ruleMatches(r, "Bash", []byte(`{"command":"rm -rf /tmp/x"}`), "") {
		t.Fatal("真实破坏命令必须命中")
	}
	// 非只读复合：命中。
	if !ruleMatches(r, "Bash", []byte(`{"command":"echo ok; rm -rf /tmp/x"}`), "") {
		t.Fatal("非只读复合命令必须命中")
	}
}

func TestCustomRuleNotExempted(t *testing.T) {
	r := compiled("自定义-敏感名", "tool_input", "regex", `id_rsa`)
	if !ruleMatches(r, "Bash", []byte(`{"command":"grep -rn id_rsa ."}`), "") {
		t.Fatal("自定义规则不得被只读豁免")
	}
}

func TestBuiltinExemptionOnlyForCommandTools(t *testing.T) {
	r := compiled("[内置] 任意入参", "tool_input", "regex", `rm\s+-rf`)
	if !ruleMatches(r, "Write", []byte(`{"content":"grep -rn \"rm -rf\" ."}`), "") {
		// Write 不是命令面，不豁免（内容匹配照旧）。
		t.Fatal("非命令工具不得豁免")
	}
}

func TestBuiltinExemptionOnlyForToolInputRegex(t *testing.T) {
	// 工具名规则不豁免。
	r := compiled("[内置] 工具名", "tool_name", "regex", `Bash`)
	if !ruleMatches(r, "Bash", []byte(`{"command":"grep x ."}`), "") {
		t.Fatal("tool_name 规则不得豁免")
	}
	// 子串匹配规则不豁免（只限 regex）。
	r2 := compiled("[内置] 子串", "tool_input", "contains", `rm -rf`)
	if !ruleMatches(r2, "Bash", []byte(`{"command":"grep -rn \"rm -rf\" ."}`), "") {
		t.Fatal("contains 规则不得豁免")
	}
}

func TestBuiltinExemptionUsesDecodedCommand(t *testing.T) {
	r := compiled("[内置] 破坏性命令", "tool_input", "regex", `rm\s+-rf`)
	// 双重转义形态：解码后是只读 grep，应豁免（不能只在未解码视图上判定）。
	raw := []byte(`{"command":"grep -rn \"rm -rf\" ."}`)
	norm := NormalizeToolInput(raw)
	if ruleMatches(r, "Bash", raw, norm) {
		t.Fatal("解码后为只读命令时应豁免")
	}
}
