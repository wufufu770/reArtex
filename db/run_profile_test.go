package db

import (
	"errors"
	"testing"
)

// run_profiles 访问层（D-03-W1）。PG 用例：无库自动跳过（仓库通用模式）。
//
// Gate 真值表（卡面③，18 组合 = 3 档 × 3 Tier × 包内/外包 + 未知档/tier 边界）：
//	L1：T1/T2 allow（包内外同表）、T3 escalate；
//	L2：同 L1；
//	L3：T3 escalate、包外 deny、包内 T1/T2 allow；
//	未知档 deny；TierUnknown(0) escalate；nil 档 deny。

func newRunProfileTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureRunProfileSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	// 幂等：连续应用第二次不报错。
	if err := d.EnsureRunProfileSchema(); err != nil {
		t.Fatalf("schema 第二次应用应幂等: %v", err)
	}
	return d
}

// TestRunProfileGateTruthTable：18 组合逐格钉死。
func TestRunProfileGateTruthTable(t *testing.T) {
	prof := func(level string) *RunProfile { return &RunProfile{Level: level} }
	type cell struct {
		level    string
		tier     int
		inPolicy bool
		want     string
	}
	cases := []cell{
		// L1（6 格）：T1/T2 放行、T3 升级，包内外同表。
		{"L1", 1, true, GateAllow}, {"L1", 1, false, GateAllow},
		{"L1", 2, true, GateAllow}, {"L1", 2, false, GateAllow},
		{"L1", 3, true, GateEscalate}, {"L1", 3, false, GateEscalate},
		// L2（6 格）：同 L1（T3 升级落 D-12）。
		{"L2", 1, true, GateAllow}, {"L2", 1, false, GateAllow},
		{"L2", 2, true, GateAllow}, {"L2", 2, false, GateAllow},
		{"L2", 3, true, GateEscalate}, {"L2", 3, false, GateEscalate},
		// L3（6 格）：T3 一律升级；包外 deny；包内 T1/T2 allow。
		{"L3", 1, true, GateAllow}, {"L3", 1, false, GateDeny},
		{"L3", 2, true, GateAllow}, {"L3", 2, false, GateDeny},
		{"L3", 3, true, GateEscalate}, {"L3", 3, false, GateEscalate},
	}
	for _, c := range cases {
		if got := prof(c.level).Gate(c.tier, c.inPolicy); got != c.want {
			t.Errorf("%s × T%d × inPolicy=%v: 应 %s，实际 %s", c.level, c.tier, c.inPolicy, c.want, got)
		}
	}
}

// TestRunProfileGateFailClosed：未知档 deny、nil 档 deny、TierUnknown(0) 与
// 非法 tier 值 escalate（fail-closed，不落 allow）。
func TestRunProfileGateFailClosed(t *testing.T) {
	prof := &RunProfile{Level: "L9"}
	for _, tier := range []int{1, 2, 3} {
		if got := prof.Gate(tier, true); got != GateDeny {
			t.Errorf("未知档 L9 × T%d 应 deny，实际 %s", tier, got)
		}
	}
	if got := (*RunProfile)(nil).Gate(1, true); got != GateDeny {
		t.Errorf("nil 档位应 deny，实际 %s", got)
	}
	for _, level := range []string{"L1", "L2", "L3"} {
		p := &RunProfile{Level: level}
		for _, tier := range []int{0, 7, -1} {
			if got := p.Gate(tier, true); got != GateEscalate {
				t.Errorf("%s × 非法 tier %d 应 escalate（fail-closed），实际 %s", level, tier, got)
			}
		}
	}
}

// TestRunProfileGetOrDefault：无记录 → L1 最严档（fail-closed 默认，不是放行）。
func TestRunProfileGetOrDefault(t *testing.T) {
	d := newRunProfileTestDB(t)
	pt, err := d.CreateTask("默认档任务", "验证 GetOrDefault", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(pt.ID) })

	got, err := d.GetOrDefaultRunProfile(pt.ID)
	if err != nil {
		t.Fatalf("GetOrDefault: %v", err)
	}
	if got.Level != RunProfileL1 {
		t.Errorf("无记录默认应为 L1（最严档），实际 %s", got.Level)
	}
	if got.Gate(3, true) != GateEscalate {
		t.Error("默认档 T3 应升级人工（默认不是放行）")
	}
	raw, err := d.GetRunProfile(pt.ID)
	if err != nil || raw != nil {
		t.Errorf("GetOrDefault 不落库：Get 应 nil/nil，实际 %+v err=%v", raw, err)
	}
}

// TestRunProfileUpsertVersionConflict：首次落库（version 0）→ 乐观锁改档 →
// 旧 version 再改 → 冲突；非法档位 400 口径报错；缺操作者报错。
func TestRunProfileUpsertVersionConflict(t *testing.T) {
	d := newRunProfileTestDB(t)
	pt, err := d.CreateTask("改档任务", "验证乐观锁", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(pt.ID) })

	// 首建（expectedVersion=0）。
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: RunProfileL2}, 0, "operator-a"); err != nil {
		t.Fatalf("首建: %v", err)
	}
	got, err := d.GetRunProfile(pt.ID)
	if err != nil || got == nil {
		t.Fatalf("首建后应可读: %+v err=%v", got, err)
	}
	if got.Level != RunProfileL2 || got.Version != 1 || got.CreatedBy != "operator-a" || got.UpdatedBy != "operator-a" {
		t.Fatalf("首建行不符: %+v", got)
	}
	// 正常改档（version 1 → 2）。
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: RunProfileL3}, got.Version, "operator-b"); err != nil {
		t.Fatalf("改档: %v", err)
	}
	got, _ = d.GetRunProfile(pt.ID)
	if got.Level != RunProfileL3 || got.Version != 2 || got.UpdatedBy != "operator-b" {
		t.Fatalf("改档后不符: %+v", got)
	}
	// 旧 version 再改 → 冲突。
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: RunProfileL1}, 1, "operator-a"); !errors.Is(err, ErrRunProfileVersionConflict) {
		t.Fatalf("旧 version 应冲突，实际 %v", err)
	}
	// 并发首建冲突：expectedVersion=0 但行已存在。
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: RunProfileL1}, 0, "operator-a"); !errors.Is(err, ErrRunProfileVersionConflict) {
		t.Fatalf("行已存在时 version=0 首建应冲突，实际 %v", err)
	}
	// 非法档位 / 缺操作者。
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: "L9"}, got.Version, "op"); err == nil {
		t.Error("非法档位应报错")
	}
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: RunProfileL1}, got.Version, ""); err == nil {
		t.Error("缺操作者应报错（人工通道专用）")
	}
}
