package sodpolicy

// C-BL-1（0.18.114）：锁定基线的段级化。只读命令只扫执行头与重定向目标，
// 参数里的危险词（grep "rm -rf"）不再命中；真正的破坏动作照旧命中。

import (
	"fmt"
	"testing"
)

func cmdPayload(cmd string) []byte { return []byte(fmt.Sprintf(`{"command":%q}`, cmd)) }

func TestBaselineReadOnlyMentionDoesNotHit(t *testing.T) {
	for _, cmd := range []string{
		`grep -rn "rm -rf" .`,
		`grep mkfs docs`,
		`cat x | grep shutdown`,
		`grep -rn "dd if=" .`,
		`grep -X DELETE f`,
	} {
		if v := BaselineHitDetail("Bash", cmdPayload(cmd)); v.Matched() {
			t.Fatalf("%q 是只读搜索，不得命中基线：%+v", cmd, v)
		}
	}
}

func TestBaselineRealDestructiveStillHits(t *testing.T) {
	for _, cmd := range []string{
		`rm -rf /`,
		`dd if=/dev/zero of=/dev/sda`,
		`mkfs.ext4 /dev/sdb`,
		`:(){ :|:& };:`,
		`curl -X DELETE http://x`,
	} {
		if v := BaselineHitDetail("Bash", cmdPayload(cmd)); !v.Matched() {
			t.Fatalf("%q 必须命中基线", cmd)
		}
	}
}

func TestBaselineWriteToolContentIsNotCommandFace(t *testing.T) {
	if v := BaselineHitDetail("Write", []byte(`{"content":"rm -rf /"}`)); v.Matched() {
		t.Fatalf("Write 正文不得按命令面判：%+v", v)
	}
}

func TestBaselineMixedCommandScansWholeString(t *testing.T) {
	v := BaselineHitDetail("Bash", cmdPayload(`echo ok; rm -rf /`))
	if !v.Matched() || v.ReadOnly {
		t.Fatalf("混合命令必须整串命中且非只读: %+v", v)
	}
}

func TestBaselineHitWrapperCompatible(t *testing.T) {
	reason, hit := BaselineHit("Bash", cmdPayload(`rm -rf /`))
	if reason == "" || hit == "" {
		t.Fatalf("包装函数应返回 reason/hit: %q %q", reason, hit)
	}
}
