package evolution

import (
	"strings"
	"testing"
)

// TestDetectTransferEventsFiveKinds 钉住卡面五触发事件逐条+占比阈值边界。
func TestDetectTransferEventsFiveKinds(t *testing.T) {
	o := TransferObservation{
		CurrentModel: "glm:glm-5.3", RecordedModel: "glm:glm-5.2",
		CurrentToolFP: "fp-b", RecordedToolFP: "fp-a",
		CurrentTaskShare: 0.45, RecordedTaskShare: 0.2,
		CurrentAdapter: "ac-2", RecordedAdapter: "ac-1",
		CurrentExecPolicy: "auto-3", RecordedExecPolicy: "auto-2",
	}
	ev := DetectTransferEvents(o)
	if len(ev) != 5 {
		t.Fatalf("五事件应齐发: %v", ev)
	}
	if ev[0] != TransferPolicyModelChanged || ev[1] != TransferToolSchemaChanged ||
		ev[2] != TransferTaskDistChanged || ev[3] != TransferAdapterContractChanged ||
		ev[4] != TransferExecutionPolicyPublished {
		t.Fatalf("事件键/顺序应卡面逐条: %v", ev)
	}

	// 占比位移阈值边界：0.19 不触发 / 0.20 触发。
	below := TransferObservation{CurrentTaskShare: 0.39, RecordedTaskShare: 0.2}
	if got := DetectTransferEvents(below); len(got) != 0 {
		t.Fatalf("位移 0.19 不到明显变化阈值不应触发: %v", got)
	}
	at := TransferObservation{CurrentTaskShare: 0.40, RecordedTaskShare: 0.2}
	if got := DetectTransferEvents(at); len(got) != 1 || got[0] != TransferTaskDistChanged {
		t.Fatalf("位移 0.20 应触发任务分布事件: %v", got)
	}

	// 单侧未观测（空串/零值）不触发。
	if got := DetectTransferEvents(TransferObservation{CurrentModel: "m"}); len(got) != 0 {
		t.Fatalf("单侧未观测不应触发: %v", got)
	}
}

// TestValidTransferContractAdapterGate 钉住六步①：版本必填；不兼容必须带
// adapter（「不直接载入旧 harness」）；兼容放行。
func TestValidTransferContractAdapterGate(t *testing.T) {
	if err := ValidTransferContract(TransferContract{ContractVersion: "cv-2", Compatible: true}); err != nil {
		t.Fatalf("兼容应放行: %v", err)
	}
	if err := ValidTransferContract(TransferContract{ContractVersion: "cv-2", Compatible: false, NeedsAdapter: true}); err != nil {
		t.Fatalf("不兼容带 adapter 应放行: %v", err)
	}
	if err := ValidTransferContract(TransferContract{ContractVersion: "cv-2", Compatible: false}); err == nil ||
		!strings.Contains(err.Error(), "adapter") {
		t.Fatalf("不兼容无 adapter 应拒（不直接载入旧 harness）: %v", err)
	}
	if err := ValidTransferContract(TransferContract{Compatible: true}); err == nil {
		t.Fatalf("缺 contract version 应拒（六步①固定）")
	}
}

// TestWeightRelevantAttemptsNeverDeletes 钉住六步④「过时经验降低权重，但不
// 可删除」：新旧经验全在列表、等长；新=1.0 旧=0.5；全部过时也一条不少。
func TestWeightRelevantAttemptsNeverDeletes(t *testing.T) {
	fresh := updAttempt("pk-a") // HarnessSHA=h0
	staleA := updAttempt("pk-b")
	staleA.HarnessSHA = "h-old-1"
	staleB := updAttempt("pk-c")
	staleB.HarnessSHA = "h-old-2"

	got := WeightRelevantAttempts([]SIMAttempt{fresh, staleA, staleB}, "h0")
	if len(got) != 3 {
		t.Fatalf("过时经验不可删除：等长返回, got %d", len(got))
	}
	if got[0].Weight != 1.0 || got[0].Stale {
		t.Fatalf("同 harness 应 1.0 新鲜: %+v", got[0])
	}
	if got[1].Weight != 0.5 || !got[1].Stale || got[2].Weight != 0.5 || !got[2].Stale {
		t.Fatalf("旧 harness 经验应降权 0.5 保留: %+v %+v", got[1], got[2])
	}

	allStale := WeightRelevantAttempts([]SIMAttempt{staleA, staleB}, "h-new")
	if len(allStale) != 2 || allStale[0].Weight != 0.5 || allStale[1].Weight != 0.5 {
		t.Fatalf("全过时也全保留降权: %+v", allStale)
	}
}

// TestTransferLineageModeDistinction 钉住六步⑥明确区分：有相关经验=inherited
// （继承到新环境）；零=revalidated（在新环境中重新验证通过）——两者不是一回事。
func TestTransferLineageModeDistinction(t *testing.T) {
	if TransferLineageMode(3) != LineageModeInherited {
		t.Fatalf("有相关经验应 inherited")
	}
	if TransferLineageMode(0) != LineageModeRevalidated {
		t.Fatalf("零相关经验应 revalidated（不是继承）")
	}
	if LineageModeInherited == LineageModeRevalidated {
		t.Fatalf("两模式必须可辨（卡面「明确区分」）")
	}
	if err := TransferSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}
