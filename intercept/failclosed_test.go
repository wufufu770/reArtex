package intercept

import "testing"

// A6（0.18.5）：规则面读库失败必须上抛，不得 fail-open。
//
// 旧实现两处叠加：IsToolEnabled 吞掉 loadLocked 错误后 enabledTools 仍是 nil、
// nil map 读出 false（= 不在名单内 ⇒ 放行）；Match 把读库错误当「未命中」⇒ 判官
// 不可用即放行。数据源不可用（nil）是最纯粹的读库失败形态。
func TestRulesUnreadableFailsClosed(t *testing.T) {
	ic := New(nil)
	if _, err := ic.IsToolEnabled("Bash"); err == nil {
		t.Fatal("读库失败时 IsToolEnabled 必须返回错误（旧实现吞错后读 nil map 得 false = 放行）")
	}
	if _, _, err := ic.Match("Bash", []byte(`{"command":"rm -rf /"}`)); err == nil {
		t.Fatal("读库失败时 Match 必须返回错误（旧实现当未命中放行）")
	}
}
