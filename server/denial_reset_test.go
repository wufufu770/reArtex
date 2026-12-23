package server

// C-ESC-1（0.18.119）：B6 计数键的规则维度与成功清零。纯单测，不需要数据库；
// 独立新文件，不改既有测试。

import "testing"

func TestDenialKeyReasonDistinguishesRules(t *testing.T) {
	// 无结构化 reason_code：不同消息得到不同键，同一消息得到同一键。
	a := denialKeyReason("rule_deny", "【ARTEX】命中规则 A：rm -rf")
	b := denialKeyReason("rule_deny", "【ARTEX】命中规则 B：dd if=")
	if a == b {
		t.Fatalf("不同规则的拒绝不得共用同一个桶: %q", a)
	}
	if again := denialKeyReason("rule_deny", "【ARTEX】命中规则 A：rm -rf"); again != a {
		t.Fatalf("同一规则应稳定同键: %q vs %q", a, again)
	}
	// 有结构化 reason_code：不使用摘要维度（code 已足够）。
	if got := denialKeyReason("out_of_scope", "任意文本"); got != "out_of_scope" {
		t.Fatalf("有 reason_code 时应保持原码: %q", got)
	}
}

func TestDenialResetOnSuccess(t *testing.T) {
	d := newDenialEscalation()
	// 两条不同规则的拒绝：各自计数，不互相累计到阈值。
	d.recordDenial("17", "Bash", denialKeyReason("rule_deny", "规则 A"))
	d.recordDenial("17", "Bash", denialKeyReason("rule_deny", "规则 B"))
	if d.recordDenial("17", "Bash", denialKeyReason("rule_deny", "规则 A")) {
		t.Fatal("两条不同规则 + 一条重复不应达到 3 次阈值")
	}
	// 成功清零：该 (task, tool, intent) 全部桶清空。
	d.resetToolAll("17", "Bash", 0)
	if d.recordDenial("17", "Bash", denialKeyReason("rule_deny", "规则 A")) {
		t.Fatal("成功清零后重新计数，不应立即触发")
	}
	// 其它工具/任务不受影响。
	d.recordDenial("17", "Bash", denialKeyReason("rule_deny", "规则 A"))
	if !d.recordDenial("17", "Bash", denialKeyReason("rule_deny", "规则 A")) {
		t.Fatal("同一桶第三次应触发")
	}
	if d.recordDenial("18", "Bash", denialKeyReason("rule_deny", "规则 A")) {
		t.Fatal("其它任务不得共享计数")
	}
}
