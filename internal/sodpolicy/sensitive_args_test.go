package sodpolicy

// C-CL-2a（0.18.117）：敏感面参数位判定。grep 模式里的 id_rsa 不算访问文件；
// cat 的路径参数、Read 的整串仍然算。

import (
	"fmt"
	"testing"
)

func sensPayload(cmd string) []byte { return []byte(fmt.Sprintf(`{"command":%q}`, cmd)) }

func TestSensitiveHitArgsCommandPositions(t *testing.T) {
	hit := []string{
		`cat id_rsa`,
		`cat /etc/shadow`,
		`grep -rn pattern /home/analyst/.ssh/config`,
		`head -5 /etc/sudoers`,
	}
	for _, cmd := range hit {
		if SensitiveHitArgs("Bash", sensPayload(cmd)) == "" {
			t.Errorf("应命中敏感面: %q", cmd)
		}
	}
	miss := []string{
		`grep -rn "id_rsa" .`,
		`sed -n '/id_rsa/p' notes.md`,
		`awk '/authorized_keys/ {print}' f`,
		`find . -name id_rsa`,
		`rg "\.aws/credentials" docs/`,
	}
	for _, cmd := range miss {
		if got := SensitiveHitArgs("Bash", sensPayload(cmd)); got != "" {
			t.Errorf("搜索模式不应命中敏感面: %q → %q", cmd, got)
		}
	}
}

func TestSensitiveHitArgsNonCommandToolWholeString(t *testing.T) {
	// Write 正文里的 id_rsa 仍按整串判（非命令面，不豁免）。
	if SensitiveHitArgs("Write", []byte(`{"content":"id_rsa"}`)) == "" {
		t.Fatal("非命令工具应保持整串判定")
	}
}

func TestSensitiveHitArgsUnparsableFallsBack(t *testing.T) {
	if SensitiveHitArgs("Bash", sensPayload(`cat "id_rsa`)) == "" {
		t.Fatal("解析失败应退回整串（宁多判）")
	}
}
