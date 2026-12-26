package agent

import (
	"fmt"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// CARD-06：指纹序列化 memo 保留 G-03 命中/未命中计量与 generation 失效语义，且有界。
func TestSchemaFingerprintMemoHitAndInvalidation(t *testing.T) {
	InvalidateSchemaFingerprints()
	t.Cleanup(InvalidateSchemaFingerprints)
	const key = "worker-card06"
	tools := []actool.CoreTool{}
	fingerprintAssembly(key, tools, nil)
	before := SnapshotSchemaFingerprintStats()[key]
	if before.Hits != 0 || before.Misses != 1 {
		t.Fatalf("首轮应 miss: %+v", before)
	}
	fingerprintAssembly(key, tools, nil)
	after := SnapshotSchemaFingerprintStats()[key]
	if after.Hits != 1 || after.Misses != 1 || after.FP8 != before.FP8 {
		t.Fatalf("同代同工具面应命中且指纹不变: before=%+v after=%+v", before, after)
	}
	// generation 变化（InvalidateAssembly）应清空 memo 与指纹记录；
	// meter 是进程级累计观测，按增量断言。
	InvalidateAssembly()
	beforeRegen := SnapshotSchemaFingerprintStats()[key]
	fingerprintAssembly(key, tools, nil)
	regen := SnapshotSchemaFingerprintStats()[key]
	if regen.Misses != beforeRegen.Misses+1 || regen.Hits != beforeRegen.Hits {
		t.Fatalf("generation 变化后应重新 miss: before=%+v after=%+v", beforeRegen, regen)
	}
}

func TestSchemaFingerprintMemoBounded(t *testing.T) {
	InvalidateSchemaFingerprints()
	t.Cleanup(InvalidateSchemaFingerprints)
	gen := assemblyGen.Load()
	for i := 0; i < schemaFPComputeMax+32; i++ {
		schemaFPComputedMemoPut(schemaFPMemoKey{gen: gen, agent: fmt.Sprintf("a-%d", i)}, schemaFPMemoVal{fp: "f", count: 1})
	}
	schemaFPComputeMemo.mu.Lock()
	n := len(schemaFPComputeMemo.entries)
	schemaFPComputeMemo.mu.Unlock()
	if n > schemaFPComputeMax {
		t.Fatalf("指纹计算 memo 无界增长: %d > %d", n, schemaFPComputeMax)
	}
}
