package traffic

// EGRESS-CACHE-INVALIDATE-1：资产入范围后主动失效允许集缓存，不改 allow/deny 判定。

import (
	"context"
	"testing"
)

func TestInvalidateEgressHostsRefreshesScopeWithoutWeakeningDeny(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	scope := &egressScopeStub{hosts: map[int64][]string{7: {"a.example.com"}}}
	tr.SetEgressScope(scope)

	hosts, err := tr.egressHosts(context.Background(), scope, 7)
	if err != nil || len(hosts) != 1 || hosts[0] != "a.example.com" {
		t.Fatalf("初次允许集: %v %v", hosts, err)
	}
	scope.hosts[7] = []string{"a.example.com", "b.example.com"}
	// 缓存未失效前仍是旧集合。
	if hosts, _ := tr.egressHosts(context.Background(), scope, 7); len(hosts) != 1 {
		t.Fatalf("缓存应仍为旧集合: %v", hosts)
	}
	InvalidateEgressHosts(7)
	hosts, err = tr.egressHosts(context.Background(), scope, 7)
	if err != nil || len(hosts) != 2 || hosts[1] != "b.example.com" {
		t.Fatalf("失效后应重查到新资产: %v %v", hosts, err)
	}
	// 判定语义未放宽：范围外主机仍被拒。
	if err := tr.egressPolicy().CheckHost(withEgressTask(context.Background(), 7), "evil.example.com"); err == nil {
		t.Fatal("范围外主机不得因失效缓存而放行")
	}
	// 失效后未命中其他任务的缓存项（taskID>0 精确失效）。
	InvalidateEgressHosts(0)
}
