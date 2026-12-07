package agent

// AUTO-37（12.2 功能开关）agent 侧消费面：拓扑旋钮（关=三门禁用）、specialist
// 配额只下调、删除闸不被 ARTEX_DELETE_APPROVAL_REQUIRED=false 关闭（结构面）。
// 闸流夹具复用 delete_gate_matrix_test.go 的同包面（gateFakeStore/
// installGateForTest/gateFakeTool/mustGateDeny）。

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestAutoFlagsTopologyKnobDisablesDelegation ARTEX_AUTO_TOPOLOGY_ENABLED=false
// ⇒ ShouldDelegate 恒不派生（三门全被旋钮压住，理由载明开关）；空串=回默认，
// 派生照常（对照腿钉住旋钮只在关闭时生效）。
func TestAutoFlagsTopologyKnobDisablesDelegation(t *testing.T) {
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "false")
	signals := []SpawnSignals{
		{ContextRatio: 0.80, ContextAfterCompact: 0.80}, // 三门：context
		{BranchCount: 2, BranchesShareWrites: false},    // 三门：parallel（配额 2）
		{NeedsIsolatedVerify: true},                     // 三门：verify
	}
	for i, s := range signals {
		dec := ShouldDelegate(s)
		if dec.Spawn || dec.MaxAgents != 0 || dec.Gate != "" {
			t.Fatalf("信号 %d 旋钮关闭仍派生: %+v", i, dec)
		}
		if !strings.Contains(dec.Reason, "ARTEX_AUTO_TOPOLOGY_ENABLED") {
			t.Fatalf("信号 %d 理由未载明开关: %q", i, dec.Reason)
		}
	}

	// 对照：空串=未设置语义 → 三门照常（并行分支派生、配额 2）。
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "")
	dec := ShouldDelegate(SpawnSignals{BranchCount: 2, BranchesShareWrites: false})
	if !dec.Spawn || dec.MaxAgents != 2 {
		t.Fatalf("回默认后并行分支应照常派生: %+v", dec)
	}
}

// TestAutoFlagsMaxSpecialistsQuotaLowerOnly ARTEX_MAX_SPECIALISTS 只能下调
// 派生配额：=1 时并行分支（门配额 2）被压到 1 且仍派生；越界值钳回契约
// （5→2）；非数字回落契约（abc→2）；下越界钳到 1（-3→1，不出现 0 配额）。
func TestAutoFlagsMaxSpecialistsQuotaLowerOnly(t *testing.T) {
	parallel := SpawnSignals{BranchCount: 2, BranchesShareWrites: false}
	for _, tc := range []struct {
		raw       string
		wantQuota int
	}{
		{"1", 1}, {"2", 2}, {"5", 2}, {"abc", 2}, {"-3", 1},
	} {
		t.Setenv("ARTEX_MAX_SPECIALISTS", tc.raw)
		dec := ShouldDelegate(parallel)
		if !dec.Spawn {
			t.Fatalf("ARTEX_MAX_SPECIALISTS=%q 不应禁用派生: %+v", tc.raw, dec)
		}
		if dec.MaxAgents != tc.wantQuota {
			t.Fatalf("ARTEX_MAX_SPECIALISTS=%q → 配额 %d, want %d", tc.raw, dec.MaxAgents, tc.wantQuota)
		}
	}
}

// TestAutoFlagsCannotDisableStructuralGate ARTEX_DELETE_APPROVAL_REQUIRED=false
// 不关闭删除闸（结构面：闸从不读本开关）——delete_file 照旧 pending 挂起、
// 建单恰 1、不执行；同一 env 下拓扑判定面照常工作（两开关互不牵连）。
func TestAutoFlagsCannotDisableStructuralGate(t *testing.T) {
	t.Setenv("ARTEX_DELETE_APPROVAL_REQUIRED", "false")
	store := &gateFakeStore{approveID: "ap-flag-struct"}
	installGateForTest(t, store, 42) // 注册 delete_file=EffectDelete
	calls := 0
	inner := &gateFakeTool{name: "delete_file", called: &calls}
	pt := enforceToolPolicy(inner)
	mustGateDeny(t, pt, json.RawMessage(`{"path":"/tmp/flag-struct"}`), store, &calls, 1)

	// 拓扑判定不被审批开关牵连（并行分支照常派生）。
	dec := ShouldDelegate(SpawnSignals{BranchCount: 2, BranchesShareWrites: false})
	if !dec.Spawn {
		t.Fatalf("审批开关不得牵连拓扑判定: %+v", dec)
	}
}
