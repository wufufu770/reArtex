package db

import (
	"errors"
	"strings"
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

// ---------- AUTO-28（0.17.31）：mode 解析面与 bounded 裁决 ----------

// TestRunProfileModeResolution 钉住卡面 §8.1：mode=auto 在验证过的策略包下
// 解析成 L3；策略包缺失/无效拒绝自主执行落 L1（绝不静默给 L3、不把旧审批
// 关闭当 fallback）；manual 原样（旧任务保留已有 profile）；非法 mode 报错。
func TestRunProfileModeResolution(t *testing.T) {
	// auto + 验证通过 → L3 bounded。
	if got, err := ResolveRunProfileLevel(RunProfileModeAuto, RunProfileL1, true); err != nil || got != RunProfileL3 {
		t.Fatalf("auto+验证应解析 L3: got %s err %v", got, err)
	}
	// auto + 未验证 → L1（拒绝自主执行，fail-closed）。
	if got, err := ResolveRunProfileLevel(RunProfileModeAuto, RunProfileL1, false); err != nil || got != RunProfileL1 {
		t.Fatalf("auto+未验证应拒绝自主落 L1: got %s err %v", got, err)
	}
	// manual → current 原样（不被解析改写；current 即为 L3 也不动）。
	if got, err := ResolveRunProfileLevel(RunProfileModeManual, RunProfileL2, true); err != nil || got != RunProfileL2 {
		t.Fatalf("manual 应保留已锁档位: got %s err %v", got, err)
	}
	if got, err := ResolveRunProfileLevel(RunProfileModeManual, RunProfileL3, false); err != nil || got != RunProfileL3 {
		t.Fatalf("manual L3 不因未验证被降档（历史语义保留）: got %s err %v", got, err)
	}
	// 非法 mode → error。
	if _, err := ResolveRunProfileLevel("", RunProfileL1, true); err == nil {
		t.Fatal("空 mode 应报错")
	}
	if _, err := ResolveRunProfileLevel("bogus", RunProfileL1, true); err == nil {
		t.Fatal("带外 mode 应报错")
	}
}

// TestRunProfileGateActionBounded 钉住卡面 bounded 真值表（定义由代码保证）：
// 未验证 deny / 越界 deny / 删除 delete_approval / 其余 allow；nil 档位 deny。
func TestRunProfileGateActionBounded(t *testing.T) {
	p := &RunProfile{Level: RunProfileL3, Mode: RunProfileModeAuto}
	// 策略包未验证 → deny（自主前提不存在）。
	if got := p.GateAction("write", false, true); got != GateDeny {
		t.Fatalf("未验证应 deny: %s", got)
	}
	// 越界 → deny（不产生人工「放行一次」入口）。
	if got := p.GateAction("write", true, false); got != GateDeny {
		t.Fatalf("越界应 deny: %s", got)
	}
	// 删除 → delete_approval（唯一人工确认类）。
	if got := p.GateAction("delete", true, true); got != GateDeleteApproval {
		t.Fatalf("删除应转审批: %s", got)
	}
	// scope 内非删除 → allow。
	for _, cls := range []string{"read", "write", "execute"} {
		if got := p.GateAction(cls, true, true); got != GateAllow {
			t.Fatalf("非删除 %s 应 allow: %s", cls, got)
		}
	}
	// nil 档位 → deny。
	var nilP *RunProfile
	if got := nilP.GateAction("read", true, true); got != GateDeny {
		t.Fatalf("nil 档位应 deny: %s", got)
	}
}

// TestRunProfileModeColumn 钉住 DDL 落列与读写面（真实库）：列默认 auto、
// Upsert 落 manual、GetOrDefault 默认行 auto。
func TestRunProfileModeColumn(t *testing.T) {
	d := newRunProfileTestDB(t)
	// ① 列默认值 = auto（information_schema 钉死 DDL 漂移即红）。
	var colDefault string
	if err := d.QueryRow(`SELECT column_default FROM information_schema.columns
WHERE table_name='run_profiles' AND column_name='mode'`).Scan(&colDefault); err != nil {
		t.Fatalf("mode 列应存在: %v", err)
	}
	if !strings.Contains(colDefault, "auto") {
		t.Fatalf("mode 列默认应为 auto: %s", colDefault)
	}
	// ② Upsert（人工通道）落 manual。
	pt, err := d.CreateTask("mode 落列任务", "验证 mode 读写", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(pt.ID) })
	if err := d.UpsertRunProfile(&RunProfile{TaskID: pt.ID, Level: RunProfileL2}, 0, "op-1"); err != nil {
		t.Fatalf("首建: %v", err)
	}
	row, err := d.GetRunProfile(pt.ID)
	if err != nil || row == nil {
		t.Fatalf("读档: %v %+v", err, row)
	}
	if row.Mode != RunProfileModeManual {
		t.Fatalf("人工写档应落 manual: %s", row.Mode)
	}
	// ③ GetOrDefault 无记录默认行 Mode=auto（新任务不要求人工选档）。
	pt2, err := d.CreateTask("mode 默认任务", "验证默认行", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务2: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(pt2.ID) })
	def, err := d.GetOrDefaultRunProfile(pt2.ID)
	if err != nil {
		t.Fatalf("GetOrDefault: %v", err)
	}
	if def.Mode != RunProfileModeAuto || def.Level != RunProfileL1 {
		t.Fatalf("默认行应 auto+L1: %+v", def)
	}
}
