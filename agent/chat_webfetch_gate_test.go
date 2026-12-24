package agent

// WEBFETCH-HEALTH-1：chat 会话的 WebFetch 联网门是纯函数判定——没有任务身份
// 就不装 WebFetch（代理侧必拒，装了只剩 403 噪声）。

import "testing"

func TestWebFetchAvailableRequiresTaskIdentity(t *testing.T) {
	if webFetchAvailable(0) {
		t.Fatal("无任务身份时 WebFetch 必须关闭")
	}
	if webFetchAvailable(-1) {
		t.Fatal("负任务号不是身份，WebFetch 必须关闭")
	}
	if !webFetchAvailable(1) {
		t.Fatal("有任务身份时 WebFetch 应可用")
	}
}
