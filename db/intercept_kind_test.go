package db

import (
	"testing"
)

// L-01（0.15.239）：审批三档口径 decision_kind 的写路径三分流。
// 同一工具调用分别走三条路径后，档位各归其位：
//   - 人工点批准/拒绝（ResolveIntercept 的人工分支）→ human
//   - 规则命中自动放行/拦截（含代码常量短路表，CreateDecidedIntercept）→ auto
//   - 模型兜底裁决（CreateDecidedIntercept + [模型] 前缀）→ ai
func TestInterceptDecisionKindWritePaths(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	scope := "decision-kind-" + t.Name()
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, scope) })
	rule, err := d.CreateInterceptRule("kind fixture", "tool_name", "string", "Bash", "deny", "fixture", 1, true, false, 0, "deny", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_rules WHERE id=$1`, rule.ID) })

	// 规则自动放行 → auto。
	idRule, err := d.CreateDecidedIntercept(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "allowed", "规则放行")
	if err != nil {
		t.Fatal(err)
	}
	// 代码常量短路表（无 rule_id，靠 audit RuleName 前缀识别）→ auto。
	idShort, err := d.CreateDecidedIntercept(0, 0, scope, "worker", "Bash", []byte(`{}`), "denied", "短路拒绝", &InterceptAudit{RuleName: "[代码常量] 基线防线"})
	if err != nil {
		t.Fatal(err)
	}
	// 模型兜底裁决（[模型] 前缀、无 rule_id）→ ai。
	idModel, err := d.CreateDecidedIntercept(0, 0, scope, "worker", "Bash", []byte(`{}`), "allowed", "[模型] 判定可以执行")
	if err != nil {
		t.Fatal(err)
	}
	// 来源未知 → 不写档位（留空，不猜）。
	idUnknown, err := d.CreateDecidedIntercept(0, 0, scope, "worker", "Bash", []byte(`{}`), "denied", "无来源特征")
	if err != nil {
		t.Fatal(err)
	}
	for tid, want := range map[int64]string{idRule: DecisionKindAuto, idShort: DecisionKindAuto, idModel: DecisionKindAI, idUnknown: ""} {
		p, err := d.GetInterceptPending(tid)
		if err != nil || p == nil {
			t.Fatalf("row %d: %v", tid, err)
		}
		if p.DecisionKind != want {
			t.Fatalf("row %d decision_kind=%q want %q", tid, p.DecisionKind, want)
		}
	}

	// pending 行在决策前不带档位。
	idPending, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批")
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := d.GetInterceptPending(idPending); p == nil || p.DecisionKind != "" {
		t.Fatalf("pending row should carry empty kind, got %q", p.DecisionKind)
	}

	// 人工批准 → human。
	if ok, err := d.ResolveIntercept(idPending, "allowed", "allow", "人工允许执行"); err != nil || !ok {
		t.Fatalf("human resolve: ok=%v err=%v", ok, err)
	}
	if p, _ := d.GetInterceptPending(idPending); p == nil || p.DecisionKind != DecisionKindHuman {
		t.Fatalf("human kind=%q want human", p.DecisionKind)
	}

	// 人工拒绝（AskTimeout 等价的第二条 pending）→ human。
	idHuman2, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idHuman2, "denied", "deny", "人工拒绝执行"); err != nil || !ok {
		t.Fatalf("human deny: ok=%v err=%v", ok, err)
	}
	if p, _ := d.GetInterceptPending(idHuman2); p == nil || p.DecisionKind != DecisionKindHuman {
		t.Fatalf("human deny kind=%q want human", p.DecisionKind)
	}

	// 审批超时（timeout 策略）→ auto。
	idTimeout, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idTimeout, "timeout", "deny", "审批超时，按超时策略处理"); err != nil || !ok {
		t.Fatalf("timeout resolve: ok=%v err=%v", ok, err)
	}
	if p, _ := d.GetInterceptPending(idTimeout); p == nil || p.DecisionKind != DecisionKindAuto {
		t.Fatalf("timeout kind=%q want auto", p.DecisionKind)
	}

	// 工作取消（任务终止系统兜底）→ auto。
	idCancel, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idCancel, "denied", "deny", interceptCancelReason); err != nil || !ok {
		t.Fatalf("cancel resolve: ok=%v err=%v", ok, err)
	}
	if p, _ := d.GetInterceptPending(idCancel); p == nil || p.DecisionKind != DecisionKindAuto {
		t.Fatalf("cancel kind=%q want auto", p.DecisionKind)
	}

	// 重复决策不能改写档位（ResolveIntercept 只动 pending 行）。
	if ok, err := d.ResolveIntercept(idCancel, "allowed", "allow", "人工允许执行"); err != nil || ok {
		t.Fatalf("re-resolve should no-op: ok=%v err=%v", ok, err)
	}
	if p, _ := d.GetInterceptPending(idCancel); p == nil || p.DecisionKind != DecisionKindAuto {
		t.Fatalf("re-resolve rewrote kind: %q", p.DecisionKind)
	}
}

// 历史行回填：把已决行的档位清空模拟迁移前数据，重跑幂等补丁后按判别式归位。
// 判别式的结构依据：audit.decision_reason 只由 ResolveIntercept 写入（捕获时不写），
// 因此人工决策行可被结构识别，无需猜测。
func TestInterceptDecisionKindBackfillLegacy(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	scope := "kind-backfill-" + t.Name()
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, scope) })
	rule, err := d.CreateInterceptRule("backfill fixture", "tool_name", "string", "Bash", "deny", "fixture", 1, true, false, 0, "deny", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_rules WHERE id=$1`, rule.ID) })

	// 人工决策行（settle 后清空档位模拟旧库）。生产路径 HandleAsk 恒带 audit
	// （auditFor 捕获），夹具同口径——audit 为 NULL 的行 ResolveIntercept 不合并
	// patch（SQL 里 CASE WHEN audit IS NULL THEN NULL），回填判别式依赖该键。
	idHuman, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批", &InterceptAudit{RuleName: "backfill fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idHuman, "allowed", "allow", "人工允许执行"); err != nil || !ok {
		t.Fatalf("human resolve: ok=%v err=%v", ok, err)
	}
	// 超时决策行。
	idTimeout, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批", &InterceptAudit{RuleName: "backfill fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := d.ResolveIntercept(idTimeout, "timeout", "deny", "审批超时，按超时策略处理"); err != nil || !ok {
		t.Fatalf("timeout resolve: ok=%v err=%v", ok, err)
	}
	// 自动规则行。
	idRule, err := d.CreateDecidedIntercept(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "denied", "规则拦截")
	if err != nil {
		t.Fatal(err)
	}
	// 模型兜底行。
	idModel, err := d.CreateDecidedIntercept(0, 0, scope, "worker", "Bash", []byte(`{}`), "allowed", "[模型] 允许")
	if err != nil {
		t.Fatal(err)
	}
	// pending 行保持未决。
	idPending, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批")
	if err != nil {
		t.Fatal(err)
	}

	// 模拟迁移前：已决行档位全部清空。
	if _, err := d.Exec(`UPDATE intercept_pending SET decision_kind='' WHERE task_id=$1 AND id <> $2`, scope, idPending); err != nil {
		t.Fatal(err)
	}
	// 重跑幂等补丁（迁移语句本体——EnsureInterceptKindSchema 在本连接已打就位标记，
	// 删除标记后重入即重放 SQL）。
	interceptKindSchemaReady.Delete(d.DB)
	if err := d.EnsureInterceptKindSchema(); err != nil {
		t.Fatal(err)
	}

	for tid, want := range map[int64]string{
		idHuman: DecisionKindHuman, idTimeout: DecisionKindAuto,
		idRule: DecisionKindAuto, idModel: DecisionKindAI,
		idPending: "", // pending 行不回填——还没有决策，不猜档位
	} {
		p, err := d.GetInterceptPending(tid)
		if err != nil || p == nil {
			t.Fatalf("row %d: %v", tid, err)
		}
		if p.DecisionKind != want {
			t.Fatalf("backfill row %d kind=%q want %q", tid, p.DecisionKind, want)
		}
	}
}

// 三档筛选与细分来源叠加：?decision_kind=ai&decision_source=model 有结果；
// kind 过滤不串档（人工行不落进 auto，超时行不落进 human）。
func TestInterceptDecisionKindFilter(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	scope := "kind-filter-" + t.Name()
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, scope) })
	rule, err := d.CreateInterceptRule("kind filter fixture", "tool_name", "string", "Bash", "deny", "fixture", 1, true, false, 0, "deny", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_rules WHERE id=$1`, rule.ID) })

	mkHuman := func() {
		id, err := d.CreateInterceptPending(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "等待审批")
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := d.ResolveIntercept(id, "allowed", "allow", "人工允许执行"); err != nil || !ok {
			t.Fatalf("human resolve: ok=%v err=%v", ok, err)
		}
	}
	for i := 0; i < 2; i++ {
		mkHuman()
	}
	if _, err := d.CreateDecidedIntercept(0, 0, scope, "worker", "Bash", []byte(`{}`), "allowed", "[模型] 允许"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateDecidedIntercept(rule.ID, 0, scope, "worker", "Bash", []byte(`{}`), "denied", "规则拦截"); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		filter InterceptApprovalFilter
		want   int
	}{
		{"human", InterceptApprovalFilter{DecisionKind: DecisionKindHuman}, 2},
		{"ai", InterceptApprovalFilter{DecisionKind: DecisionKindAI}, 1},
		{"auto", InterceptApprovalFilter{DecisionKind: DecisionKindAuto}, 1},
		{"ai+model 叠加", InterceptApprovalFilter{DecisionKind: DecisionKindAI, DecisionSource: "model"}, 1},
		{"ai+rule 叠加（空）", InterceptApprovalFilter{DecisionKind: DecisionKindAI, DecisionSource: "rule"}, 0},
		{"human+status", InterceptApprovalFilter{DecisionKind: DecisionKindHuman, Status: "allowed"}, 2},
		{"human+denied（空）", InterceptApprovalFilter{DecisionKind: DecisionKindHuman, Status: "denied"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, total, err := d.ListTaskInterceptsPage(scope, 1, 100, tc.filter)
			if err != nil || total != tc.want || len(rows) != tc.want {
				t.Fatalf("count=%d rows=%d err=%v", total, len(rows), err)
			}
			for _, r := range rows {
				if tc.filter.DecisionKind != "" && r.DecisionKind != tc.filter.DecisionKind {
					t.Fatalf("nonmatching kind row: %+v", r)
				}
			}
		})
	}
}
