package agent

import (
	"fmt"
	"testing"
)

// loopguard 性能基线（优化#12）：Observe 在【每一次】工具调用前都会跑一遍
// （精确签名层 + 归一目标层两次 SHA-256 + 一次 JSON 规范化），是 agent 主循环
// 里不可绕开的固定开销。这里给三条可重复基线：纯规范化、纯签名、完整 Observe
// 放行路径。
//
// 纪律：本文件只提供对比基准，不内置任何阈值断言——阈值一旦写死就会变成新的
// 门禁语义。改动前后各跑一次 `go test -bench=Loop -benchmem` 即可对比。

// loopguardBenchInputs 覆盖四类典型参数形态：短命令、带 volatile 字段的命令、
// 带嵌套对象的 HTTP 请求、带长字符串的写文件参数。
var loopguardBenchInputs = [][]byte{
	[]byte(`{"command":"curl -sS https://example.com/api/v1/items?id=1","timeout":30}`),
	[]byte(`{"command":"nmap -sV -p 1-1024 10.0.0.7","timestamp":"2026-01-01T00:00:00Z","request_id":"r-1"}`),
	[]byte(`{"url":"https://example.com/a/b/c?x=1&y=2","method":"GET","headers":{"Accept":"*/*","User-Agent":"artex"}}`),
	[]byte(`{"path":"/var/tmp/report.json","content":"{\"ok\":true,\"items\":[1,2,3]}"}`),
}

func BenchmarkLoopCanonicalJSON(b *testing.B) {
	b.ReportAllocs()
	b.SetBytes(int64(len(loopguardBenchInputs[0])))
	for i := 0; i < b.N; i++ {
		_ = loopCanonicalJSON(loopguardBenchInputs[i%len(loopguardBenchInputs)])
	}
}

func BenchmarkLoopSignature(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = loopSignature("Bash", loopguardBenchInputs[i%len(loopguardBenchInputs)])
	}
}

func BenchmarkLoopTargetSignature(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = loopTargetSignature("Bash", loopguardBenchInputs[i%len(loopguardBenchInputs)])
	}
}

// BenchmarkLoopGuardObserve 量放行路径的固定开销：每次换一条互不相同的参数，
// 保证不撞阈值（不量 fmt.Sprintf 拼消息的分支）。守卫每 256 次重建一次，避免
// map 无界增长把「固定开销」量成「随历史调用数线性增长」。
func BenchmarkLoopGuardObserve(b *testing.B) {
	b.ReportAllocs()
	g := NewLoopGuard()
	for i := 0; i < b.N; i++ {
		if i%256 == 0 {
			g = NewLoopGuard()
		}
		in := []byte(fmt.Sprintf(`{"command":"curl https://example.com/%d","n":%d}`, i, i))
		_ = g.Observe("Bash", in)
	}
}
