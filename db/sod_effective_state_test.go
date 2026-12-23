package db

// SOD-LATENCY-1（0.18.127）：导出的熔断有效状态折算纯函数。独立新文件。

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

func TestEffectiveToolCircuitState(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Duration(sodpolicy.CircuitOpenDurationSeconds+1) * time.Second)
	fresh := now.Add(-time.Second)

	if got, err := EffectiveToolCircuitState(sodpolicy.CircuitClosed, nil, now); err != nil || got != sodpolicy.CircuitClosed {
		t.Fatalf("closed: %v %v", got, err)
	}
	if got, err := EffectiveToolCircuitState(sodpolicy.CircuitOpen, &fresh, now); err != nil || got != sodpolicy.CircuitOpen {
		t.Fatalf("open 未过期: %v %v", got, err)
	}
	if got, err := EffectiveToolCircuitState(sodpolicy.CircuitOpen, &old, now); err != nil || got != sodpolicy.CircuitHalfOpen {
		t.Fatalf("open 超期应折 half_open: %v %v", got, err)
	}
	if _, err := EffectiveToolCircuitState("bogus", nil, now); err == nil {
		t.Fatal("非法状态必须报错")
	}
}
