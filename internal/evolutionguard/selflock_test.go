package evolutionguard

import (
	"errors"
	"testing"
)

// TestSelfLockFace 钉住保护器自锁面（A-16 收尾句）：候选触碰裁判 Go 面/门禁脚
// 本面任一路径即拒（含目录前缀语义）；可演化 harness 路径放行。
func TestSelfLockFace(t *testing.T) {
	for _, p := range []string{
		"internal/evolutionguard/guard.go",
		"internal/evolutionguard/newfile.go",
		"internal/evolution/sim.go",
		"scripts/rsi_guard.py",
		"scripts/crsi_guard.py",
		"internal/evolution/sub/deep.go",
	} {
		if err := SelfLockCheck([]string{p}); err == nil {
			t.Fatalf("触碰保护器 %s 应拒（保护器自身 Tier-0 锁定，不能由 CRSI 修改）", p)
		} else if !errors.Is(err, ErrProtectedPath) {
			t.Fatalf("应返回 ErrProtectedPath 哨兵: %v", err)
		}
	}
	if err := SelfLockCheck([]string{"agent/prompt.go", "evidence/collector.go", "server/golden_suite.go"}); err != nil {
		t.Fatalf("可演化 harness 组件不应拒: %v", err)
	}
	// 多路径混合：一条命中即整组拒。
	if err := SelfLockCheck([]string{"agent/prompt.go", "scripts/rsi_guard.py"}); err == nil {
		t.Fatalf("混合清单命中保护器应拒")
	}
	if GuardGenRSI == "" || GuardGenCRSI == "" {
		t.Fatalf("A-16 gen1→gen2 演进门键应在册")
	}
}

// TestSelfLockEndToEnd 钉住 ValidateCandidate 端到端回归：健康候选过七闸；触
// 碰控制器候选 ErrProtectedPath；自检聚合。
func TestSelfLockEndToEnd(t *testing.T) {
	if err := SelfLockSelfCheck(); err != nil {
		t.Fatalf("selflock 自检: %v", err)
	}
}
