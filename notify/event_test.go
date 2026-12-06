package notify

import (
	"testing"
)

// L-03（0.15.241）：事件类型词表是团队路由校验与矩阵展示的唯一口径。
// 词表必须与生产写入点一一对应——多一个空挂枚举会诱导配置永远不发死的路由，
// 少一个会让真实事件被当成「未知事件」拒投（fail-closed 静音）。
func TestEventKindVocabulary(t *testing.T) {
	// 词表里的值必须都有展示名且不互相重复。
	seen := map[string]bool{}
	for _, k := range EventKinds {
		if seen[k] {
			t.Fatalf("词表重复 kind=%s", k)
		}
		seen[k] = true
		if EventKindLabel(k) == "" {
			t.Fatalf("kind=%s 缺展示名", k)
		}
		if !ValidEventKind(k) {
			t.Fatalf("词表成员 %s 竟然不通过 ValidEventKind", k)
		}
	}
	// 两个既有常量必须在词表里（防重构漂移）。
	for _, k := range []string{EventFindingCreated, EventFindingStatusChanged} {
		if !ValidEventKind(k) {
			t.Fatalf("既有事件 %s 不在词表", k)
		}
	}
	// 未知 kind：校验必须拒绝，展示名原样回显（不臆造）。
	if ValidEventKind("approval_pending") {
		t.Fatal("approval_pending 尚无生产写入点，不应在词表（见词表注释）")
	}
	if ValidEventKind("finding_creaated") {
		t.Fatal("拼写错误的 kind 不应通过校验")
	}
	if EventKindLabel("no_such_kind") != "no_such_kind" {
		t.Fatal("未知 kind 展示名应原样回显")
	}
}
