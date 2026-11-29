package server

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// D-03-W2（0.15.143）：运行档位 Gate 接线。PG 用例：无库自动跳过（仓库通用模式）。
//
// 卡面测试三点：① L1 任务 T3 动作走既有审批（行为不变快照——两闸对 escalate/
// allow 的透传语义与从前一致）；② flag 开 + L3：包内自动 / 包外 deny 无审批
// 卡片；③ 档位变更审计恰一条（action=run_profile.changed，updated_by=人工账号）。
// 另有 agent/ 包隔离 grep（模型侧零改档引用——卡面安全要求，测试固化）。
//
// 口径备忘：inPolicy 的判定源随 D-11（策略包）落地，W2 两闸接线恒传 true——
// 包外 deny 的语义在本文件以直调方式钉死（runProfileAllowsClaim / runProfileGateTool
// 的 inPolicy=false 分支），真实触发面由 D-11 接线。

func newRunProfileGateTest(t *testing.T, desc string) (*Server, *db.DB, *Task, int64) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	if err := pg.EnsureRunProfileSchema(); err != nil {
		t.Fatalf("run profile schema: %v", err)
	}
	task, tid := concurrencyTestTask(t, s, pg, desc)
	return s, pg, task, tid
}

// setL2L3Flag 控制 feature flag。settings 表全局共享：测试结束回落 false
// （显式 false 与缺省同效——只认 "true"），防止污染同包其他用例。
func setL2L3Flag(t *testing.T, pg *db.DB, on bool) {
	t.Helper()
	v := "false"
	if on {
		v = "true"
	}
	if err := pg.SetSetting(RunProfileL2L3SettingKey, v); err != nil {
		t.Fatalf("set %s: %v", RunProfileL2L3SettingKey, err)
	}
	t.Cleanup(func() { _ = pg.SetSetting(RunProfileL2L3SettingKey, "false") })
}

// countAuditAction 数审计链上某 action 对某任务的事件数（payload 是 TEXT 列——
// 读 JSON 字段必须 ::jsonb 显式转型，42883 教训）。必须按 payload.task_id 过滤：
// audit_events 跨用例持久在共享 PG 集群上，全局计数会被同 action 的其他用例
// 污染（0.15.144 教训：API 用例先跑，Gate 审计断言把别用例的行数了进去）。
func countAuditAction(t *testing.T, pg *db.DB, action, payloadTaskID string) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
WHERE action=$1 AND payload::jsonb->>'task_id'=$2`, action, payloadTaskID).Scan(&n); err != nil {
		t.Fatalf("数审计 %s: %v", action, err)
	}
	return n
}

// pendingCards 数一个任务的待决审批卡片（deny 的「无卡片」断言基线）。
// intercept_pending.task_id 是 TEXT 列（intercept 面一律用字符串任务 id）。
func pendingCards(t *testing.T, pg *db.DB, task *Task) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM intercept_pending WHERE task_id=$1`, task.ID).Scan(&n); err != nil {
		t.Fatalf("数审批卡片: %v", err)
	}
	return n
}

// testIntent 落一条 open 意图；tier3 标注走链跳 L4 的同款 payload 约定
// （chain_hop.go 0.15.138 顶层 tier3_required）。
func testIntent(t *testing.T, task *Task, tid int64, text string, tier3 bool) int64 {
	t.Helper()
	payload := map[string]any{"text": text}
	if tier3 {
		payload["tier3_required"] = true
	}
	id, err := task.Store.AddNodeInScope(tid, db.KindIntent, payload, 5, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图 %q: %v", text, err)
	}
	return id
}

// TestRunProfileGateL1BehaviorUnchanged：行为不变快照。flag 关（默认）下即使
// 档位行已落 L3，有效档位仍恒 L1：派发闸对普通意图与 tier3_required 意图都
// 放行（escalate = 照常认领，人工审批在执行层逐动作发生）；动作闸对 T1/T3 都
// 透传（T3 的审批卡片由 guard 链照旧产生，闸不代管）。
func TestRunProfileGateL1BehaviorUnchanged(t *testing.T) {
	s, pg, task, tid := newRunProfileGateTest(t, "L1 行为不变快照")
	if err := pg.UpsertRunProfile(&db.RunProfile{TaskID: tid, Level: db.RunProfileL3}, 0, "operator-a"); err != nil {
		t.Fatalf("预置 L3 档位行: %v", err)
	}
	e := s.engine
	if got := e.effectiveRunProfile(task).Level; got != db.RunProfileL1 {
		t.Fatalf("flag 关时有效档位应恒 L1（L2/L3 不提前生效），实际 %s", got)
	}
	// 派发闸（挂点一）：两条意图都应被正常认领。
	plainID := testIntent(t, task, tid, "普通意图", false)
	tier3ID := testIntent(t, task, tid, "链跳 L4 意图", true)
	claimed := map[int64]bool{}
	for i := 0; i < 2; i++ {
		got := e.claimNext(task, "work#1")
		if got == nil {
			t.Fatalf("第 %d 次认领应成功（L1 恒放行）", i+1)
		}
		claimed[got.ID] = true
	}
	if !claimed[plainID] || !claimed[tier3ID] {
		t.Fatalf("L1 下普通意图与 tier3_required 意图都应照常认领，实际认领 %v（plain=%d tier3=%d）",
			claimed, plainID, tier3ID)
	}
	// 动作闸（挂点二）：T1 只读与 T3 出网均透传（escalate = 既有审批路径）。
	prof := e.effectiveRunProfile(task)
	for _, key := range []string{"list_assets", "Bash"} {
		if block, msg := e.runProfileGateTool(task, prof, key, nil, true); block {
			t.Fatalf("flag 关下 %s 动作应透传（行为不变），实际 block: %s", key, msg)
		}
	}
}

// TestRunProfileGateL3FlagOn：flag 开 + L3——包内自动、包外 deny 且不产生审批
// 卡片（deny 在 guard 链之前拒绝，卡片无从产生）。T3 在 L3 下仍 escalate（不
// 自动执行高风险层）。派发闸的包外 deny 以直调钉死（接线面待 D-11）。
func TestRunProfileGateL3FlagOn(t *testing.T) {
	s, pg, task, tid := newRunProfileGateTest(t, "L3 flag 开")
	setL2L3Flag(t, pg, true)
	if err := pg.UpsertRunProfile(&db.RunProfile{TaskID: tid, Level: db.RunProfileL3}, 0, "operator-a"); err != nil {
		t.Fatalf("落 L3 档位行: %v", err)
	}
	e := s.engine
	prof := e.effectiveRunProfile(task)
	if prof.Level != db.RunProfileL3 {
		t.Fatalf("flag 开时应读到 L3 档位，实际 %s", prof.Level)
	}
	// 派发闸（接线 inPolicy=true）：包内 T1 allow → 认领；tier3_required T3
	// escalate → 也认领（人工审批在执行层发生，派发层不代管）。
	plainID := testIntent(t, task, tid, "L3 包内意图", false)
	tier3ID := testIntent(t, task, tid, "L3 链跳意图", true)
	claimed := map[int64]bool{}
	for i := 0; i < 2; i++ {
		got := e.claimNext(task, "work#1")
		if got == nil {
			t.Fatalf("第 %d 次认领应成功（allow/escalate 都照常认领）", i+1)
		}
		claimed[got.ID] = true
	}
	if !claimed[plainID] || !claimed[tier3ID] {
		t.Fatalf("L3 包内 T1 与 T3 标注意图都应照常认领，实际 %v", claimed)
	}
	// 动作闸：包内 T1 自动放行；T3 仍 escalate（透传 guard 出卡片）。
	if block, msg := e.runProfileGateTool(task, prof, "list_assets", nil, true); block {
		t.Fatalf("L3 包内 T1 应自动放行，实际 block: %s", msg)
	}
	if block, msg := e.runProfileGateTool(task, prof, "Bash", nil, true); block {
		t.Fatalf("L3 下 T3 应 escalate（透传 guard），不应由闸 deny: %s", msg)
	}
	// 包外 T1 → deny：block + 回执文案 + 审计恰一条 + 审批卡片零新增。
	before := pendingCards(t, pg, task)
	block, msg := e.runProfileGateTool(task, prof, "list_assets", nil, false)
	if !block {
		t.Fatal("L3 包外 T1 动作应被 deny")
	}
	if !strings.Contains(msg, "L3") || !strings.Contains(msg, "不是审批等待") {
		t.Errorf("deny 回执应明示档位与终局拒绝语义（防模型重试），实际 %q", msg)
	}
	if after := pendingCards(t, pg, task); after != before {
		t.Fatalf("deny 不得产生审批卡片：before=%d after=%d", before, after)
	}
	if n := countAuditAction(t, pg, "run_profile.deny", task.ID); n != 1 {
		t.Fatalf("deny 审计应恰 1 条，实际 %d", n)
	}
	// 派发闸包外 deny / 包内 allow（直调钉死语义）。
	node, err := task.Store.GetNode(plainID)
	if err != nil {
		t.Fatalf("读意图节点: %v", err)
	}
	if e.runProfileAllowsClaim(task, node, false) {
		t.Fatal("L3 包外 T1 意图派发应 deny（跳过候选）")
	}
	if !e.runProfileAllowsClaim(task, node, true) {
		t.Fatal("L3 包内 T1 意图派发应 allow")
	}
	// T3 标注意图即使包外也 escalate（不是 deny——升级人工，不无故拒死）。
	t3, err := task.Store.GetNode(tier3ID)
	if err != nil {
		t.Fatalf("读 tier3 意图节点: %v", err)
	}
	if !e.runProfileAllowsClaim(task, t3, false) {
		t.Fatal("L3 包外 T3 标注意图应 escalate（照常认领），不得 deny")
	}
}

// TestRunProfileChangeAudit：档位变更审计恰一条——首建（默认 L1→L3）一条、
// 再改（L3→L2）又一条；version 冲突变更没发生不得写审计；缺操作者报错。
func TestRunProfileChangeAudit(t *testing.T) {
	s, pg, _, tid := newRunProfileGateTest(t, "改档审计")
	m := s.m
	old, err := m.SetTaskRunProfile(tid, db.RunProfileL3, 0, "operator-a")
	if err != nil {
		t.Fatalf("首建改档: %v", err)
	}
	if old != db.RunProfileL1 {
		t.Fatalf("无记录旧档应按默认 L1 计，实际 %s", old)
	}
	if n := countAuditAction(t, pg, "run_profile.changed", strconv.FormatInt(tid, 10)); n != 1 {
		t.Fatalf("首建改档审计应恰 1 条，实际 %d", n)
	}
	var actor, updatedBy, oldLevel, newLevel string
	if err := pg.QueryRow(`SELECT actor, payload::jsonb->>'updated_by',
payload::jsonb->>'old_level', payload::jsonb->>'new_level'
FROM audit_events WHERE action='run_profile.changed' ORDER BY seq DESC LIMIT 1`).
		Scan(&actor, &updatedBy, &oldLevel, &newLevel); err != nil {
		t.Fatalf("读变更审计: %v", err)
	}
	if actor != "operator-a" || updatedBy != "operator-a" {
		t.Fatalf("审计 Actor/updated_by 应为人工账号 operator-a，实际 actor=%s updated_by=%s", actor, updatedBy)
	}
	if oldLevel != db.RunProfileL1 || newLevel != db.RunProfileL3 {
		t.Fatalf("审计应含新旧档位 L1→L3，实际 %s→%s", oldLevel, newLevel)
	}
	// 再改一次（乐观锁 version 1→2）：审计恰两条。
	prof, err := pg.GetRunProfile(tid)
	if err != nil || prof == nil {
		t.Fatalf("读档: %+v err=%v", prof, err)
	}
	if _, err := m.SetTaskRunProfile(tid, db.RunProfileL2, prof.Version, "operator-b"); err != nil {
		t.Fatalf("改档 L3→L2: %v", err)
	}
	if n := countAuditAction(t, pg, "run_profile.changed", strconv.FormatInt(tid, 10)); n != 2 {
		t.Fatalf("两次变更审计应恰 2 条，实际 %d", n)
	}
	// 版本冲突：变更没发生，不得写审计。
	if _, err := m.SetTaskRunProfile(tid, db.RunProfileL1, 1, "operator-a"); !errors.Is(err, db.ErrRunProfileVersionConflict) {
		t.Fatalf("旧 version 应冲突，实际 %v", err)
	}
	if n := countAuditAction(t, pg, "run_profile.changed", strconv.FormatInt(tid, 10)); n != 2 {
		t.Fatalf("冲突变更不得写审计，实际 %d 条", n)
	}
	// 缺操作者：人工通道专用，报错不落库。
	if _, err := m.SetTaskRunProfile(tid, db.RunProfileL1, 2, ""); err == nil {
		t.Fatal("缺操作者应报错")
	}
}

// TestAgentNoRunProfileWrites：agent/ 包（含测试文件）零运行档位引用——模型侧
// 既读不到也写不着档位（卡面安全要求「agent 包 grep 钉死无 UpdateProfile/写引用，
// 测试固化」）。改档唯一入口是人工通道 SetTaskRunProfile（W3 API，requireAuth）。
func TestAgentNoRunProfileWrites(t *testing.T) {
	_, thisFile, _, _ := runtime.Caller(0)
	agentDir := filepath.Join(filepath.Dir(thisFile), "..", "agent")
	entries, err := os.ReadDir(agentDir)
	if err != nil {
		t.Fatalf("读 agent 目录: %v", err)
	}
	scanned := 0
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(agentDir, ent.Name()))
		if err != nil {
			t.Fatalf("读 agent/%s: %v", ent.Name(), err)
		}
		scanned++
		for _, banned := range []string{"RunProfile", "run_profile"} {
			if strings.Contains(string(src), banned) {
				t.Errorf("agent/%s 出现 %q 引用——模型侧不得读写运行档位", ent.Name(), banned)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("agent 目录未扫描到任何 .go 文件（路径定位失效？）")
	}
}
