package server

import (
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// E-05 两路共识矩阵全覆盖（纯函数）：一致→回写、冲突→人工、双否→保守不动。
func TestValidationConsensusMatrix(t *testing.T) {
	cases := []struct {
		verdict    string
		oracle     agent.OracleVerdict
		wantAction string
	}{
		{"reproduced", agent.OraclePass, "apply"},
		{"reproduced", agent.OracleUnsupported, "apply"}, // oracle 不参与共识：单独立票可升
		{"reproduced", agent.OracleFail, "conflict"},
		{"fixed", agent.OracleFail, "apply"},
		{"fixed", agent.OracleUnsupported, "apply"},
		{"fixed", agent.OraclePass, "conflict"},
		{"inconclusive", agent.OraclePass, "conflict"}, // 卡面点名的冲突形态
		{"inconclusive", agent.OracleFail, "noop"},
		{"inconclusive", agent.OracleUnsupported, "noop"},
		{"", agent.OracleUnsupported, "noop"}, // 会话无结论按保守处理
	}
	for _, c := range cases {
		action, _ := validationConsensus(c.verdict, c.oracle)
		if action != c.wantAction {
			t.Fatalf("consensus(%s,%s)=%s，期望 %s", c.verdict, c.oracle, action, c.wantAction)
		}
	}
}

func TestFirstQueryParamName(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"https://h/a?id=1&x=2", "id"},
		{"https://h/a", ""},
		{"https://h/a?", ""},
		{"不是 URL", ""},
	}
	for _, c := range cases {
		if got := firstQueryParamName(c.raw); got != c.want {
			t.Fatalf("firstQueryParamName(%q)=%q，期望 %q", c.raw, got, c.want)
		}
	}
}
