package server

// 本文件是【API 侧写路径判定闸门】的验收测试。
//
// 验收口径（每个端点三条）：
//   (a) 工具面会接受的请求 ⇒ API 侧也接受；
//   (b) 工具面会拒绝的请求 ⇒ API 侧也拒绝，且**拒绝理由逐字相同**；
//   (c) 范围 / 策略查不到 ⇒ 拒绝（fail closed），绝不放行。
//
// 另有一条单独钉住【操作者侧 vs agent 侧】的区分：操作者声明不受 agent 扩权上限
// 约束、也不消耗 agent 的扩张预算；agent 侧通道受两者约束。
import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// 测试脚手架
// =====================================================================

func guardTestManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// guardTestTask 建一个任务并登记清理。
func guardTestTask(t *testing.T, m *Manager, label string) int64 {
	t.Helper()
	task, err := m.CreateTaskWithOptions(label+" "+fmt.Sprint(time.Now().UnixNano()), "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })
	return mustTaskID(t, task.ID)
}

// guardScopeRows 读任务自己的范围行。
func guardScopeRows(t *testing.T, m *Manager, taskID int64) []db.TaskScope {
	t.Helper()
	rows, err := m.pg.Assets().ListTaskScope(taskID)
	if err != nil {
		t.Fatalf("list task scope: %v", err)
	}
	return rows
}

// =====================================================================
// 端点一：POST /api/tasks/{id}/scope（人工侧范围声明，过资产拦截闸门）
// =====================================================================

// TestGuardTaskScopeAddAgreesWithAssetGateOnEveryVerdict 是通道一致性的主验收：
// /scope 是操作者侧通道（AddManualScope / source='manual'，不吃 agent 扩权预算），
// 但必须与 /assets scope 分支及工具面共用同一道资产拦截闸门：接受/拒绝一致，
// 拒绝时理由逐字相同，解析失败/未知 kind 一律 fail-closed 拒绝。
func TestGuardTaskScopeAddAgreesWithAssetGateOnEveryVerdict(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	tag := fmt.Sprint(time.Now().UnixNano())
	blocked := fmt.Sprintf("blocked-%s.example.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blocked, "测试拦截", true); err != nil {
		t.Fatalf("create intercept rule: %v", err)
	}
	companyName := "Guard公司-" + tag
	companyDomain := fmt.Sprintf("company-%s.org", tag)
	if _, _, _, _, _, err := m.pg.Companies().CreateCompanyWithScope(companyName, "",
		[]db.ScopeInput{{Kind: "domain", Value: companyDomain}}, "guard"); err != nil {
		t.Fatalf("create company: %v", err)
	}
	// 同根域企业：其企业资产会被 scopeTargetCTE 拉入，不得成为 exact_domain 拦截的绕过口。
	bypassCompanyName := "GuardBypass公司-" + tag
	if _, _, _, _, _, err := m.pg.Companies().CreateCompanyWithScope(bypassCompanyName, "",
		[]db.ScopeInput{{Kind: "domain", Value: "example.com"}}, "guard"); err != nil {
		t.Fatalf("create bypass company: %v", err)
	}

	cases := []struct {
		name        string
		kind        string
		value       string
		gateDenied  bool // 命中资产拦截闸门（EvaluateAssetGate）
		rangeDenied bool // 范围展开（根域关系/CIDR 重叠/企业资产）命中拦截规则
		invalid     bool // 解析失败/未知 kind ⇒ fail-closed 拒绝
		domains     []string
		ips         []string
	}{
		{name: "子域放行", kind: "subdomain", value: "api.example.com"},
		{name: "根域放行", kind: "root_domain", value: fmt.Sprintf("clean-%s.org", tag)},
		{name: "企业放行", kind: "company", value: companyName, domains: []string{companyDomain}},
		{name: "IP 放行", kind: "ip", value: "203.0.113.10", ips: []string{"203.0.113.10"}},
		{name: "CIDR 放行", kind: "cidr", value: "203.0.113.0/24", ips: []string{"203.0.113.0"}},
		{name: "关键词放行", kind: "keyword", value: "Acme Security"},
		{name: "ICP 放行", kind: "icp", value: "京ICP备123号"},
		{name: "子域命中拦截", kind: "subdomain", value: blocked, gateDenied: true, domains: []string{blocked}},
		{name: "根域命中拦截", kind: "root_domain", value: blocked, gateDenied: true, rangeDenied: true, domains: []string{blocked}},
		{name: "根域覆盖拦截子域（绕过修复）", kind: "root_domain", value: "example.com", rangeDenied: true},
		{name: "企业覆盖拦截子域（绕过修复）", kind: "company", value: bypassCompanyName, rangeDenied: true},
		{name: "未知 kind", kind: "not_a_kind", value: "whatever", invalid: true},
		{name: "空值", kind: "subdomain", value: "   ", invalid: true},
		{name: "未知企业", kind: "company", value: "不存在-" + tag, invalid: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 每个子用例用独立任务，避免前置断言的范围行干扰后续。
			apiTask := guardTestTask(t, m, "scope gate case")
			apiErr := s.guardTaskScopeAdd(as, apiTask, taskScopeAddRequest{Kind: tc.kind, Value: tc.value, Reason: "理由"})

			decision := db.EvaluateAssetGate(blockRulesOf(t, as), nil, tc.domains, tc.ips, nil)
			if !tc.gateDenied && !tc.invalid && !decision.Allowed {
				t.Fatal("前置条件不成立：工具面闸门竟拒绝")
			}
			if !tc.rangeDenied && (decision.Allowed || tc.invalid) && apiErr == nil {
				// 预期放行（含解析成功且未命中拦截）：确认人工写库真的成功且为 manual 来源。
				if _, werr := as.AddManualScope(apiTask, strings.TrimSpace(tc.kind), tc.value, "理由"); werr != nil {
					t.Fatalf("人工范围写库失败: %v", werr)
				}
				rows := guardScopeRows(t, m, apiTask)
				if len(rows) != 1 || rows[0].Source != "manual" {
					t.Fatalf("人工范围应落 1 行 manual，实际 %+v", rows)
				}
				return
			}
			if apiErr == nil {
				t.Fatalf("预期被拒却放行（decision.Allowed=%v invalid=%v）", decision.Allowed, tc.invalid)
			}
			if !errors.Is(apiErr, errTaskAssetGateDenied) {
				t.Fatalf("必须是资产闸门/fail-closed 拒绝，实际: %v", apiErr)
			}
			if tc.gateDenied && !strings.Contains(apiErr.Error(), decision.Reason) {
				t.Fatalf("拒绝理由与工具面不一致：\n工具面: %s\nAPI  : %s", decision.Reason, apiErr.Error())
			}
			if tc.rangeDenied && !strings.Contains(apiErr.Error(), "命中资产拦截规则") {
				t.Fatalf("范围展开绕过未被拦截规则理由拒绝: %v", apiErr)
			}
			if rows := guardScopeRows(t, m, apiTask); len(rows) != 0 {
				t.Fatalf("被拒的请求落库了 %d 行范围", len(rows))
			}
		})
	}
}

func blockRulesOf(t *testing.T, as *db.AssetStore) []db.AssetInterceptRule {
	t.Helper()
	rules, err := as.ListAssetInterceptRules()
	if err != nil {
		t.Fatalf("list intercept rules: %v", err)
	}
	return rules
}

// TestGuardTaskScopeAddDoesNotConsumeAgentBudget 钉住人工侧不吃 agent 扩权预算，
// 且 agent 侧预算完整、超限时仍按同一句中文理由拒绝。
func TestGuardTaskScopeAddDoesNotConsumeAgentBudget(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "manual vs agent budget")
	cap := db.AgentScopeExpansionCap()
	if cap <= 0 {
		t.Fatalf("扩权上限必须是正数，实际 %d", cap)
	}
	tag := fmt.Sprint(time.Now().UnixNano())
	for i := 0; i < cap+2; i++ {
		domain := fmt.Sprintf("manual-cap-%s-%d.example.com", tag, i)
		if err := s.guardTaskScopeAdd(as, taskID, taskScopeAddRequest{Kind: "subdomain", Value: domain, Reason: "理由"}); err != nil {
			t.Fatalf("人工侧第 %d 条不该受 agent 上限约束: %v", i+1, err)
		}
		if _, err := as.AddManualScope(taskID, "subdomain", domain, "理由"); err != nil {
			t.Fatalf("人工侧第 %d 条写库失败: %v", i+1, err)
		}
	}
	for i := 0; i < cap; i++ {
		domain := fmt.Sprintf("agent-cap-%s-%d.example.com", tag, i)
		if _, err := as.AddAgentScope(taskID, "subdomain", domain, "理由", "agent"); err != nil {
			t.Fatalf("agent 侧第 %d 条被人工声明吃掉预算: %v", i+1, err)
		}
	}
	_, apiErr := as.AddAgentScope(taskID, "subdomain", "agent-over-"+tag+".example.com", "理由", "agent")
	if apiErr == nil || !strings.Contains(apiErr.Error(), "已达单任务扩权上限") {
		t.Fatalf("agent 侧超限必须按中文上限理由拒绝，实际: %v", apiErr)
	}
}

// TestGuardTaskScopeAddFailsClosedWhenScopeLookupFails 钉住 fail closed：
// 规则查不到（数据库故障）⇒ 拒绝写入，绝不「出错就放行」。
func TestGuardTaskScopeAddFailsClosedWhenScopeLookupFails(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "fail closed scope")

	if err := m.pg.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if err := s.guardTaskScopeAdd(as, taskID, taskScopeAddRequest{Kind: "subdomain", Value: "fail-closed.example.com", Reason: "理由"}); err == nil {
		t.Fatal("数据库故障时必须拒绝写入（fail closed）")
	}
}

// =====================================================================
// 端点二：DELETE /api/tasks/{id}/scope/{sid}
// =====================================================================

// TestGuardTaskScopeDeleteOnlyDeletesOwnRows 钉住删除侧的范围归属判定：
// 别的任务的行删不掉（跨任务改授权边界），自己任务的行删得掉。
func TestGuardTaskScopeDeleteOnlyDeletesOwnRows(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}

	owner := guardTestTask(t, m, "scope owner")
	other := guardTestTask(t, m, "scope other")

	if _, err := as.AddManualScope(owner, "subdomain", "owned.example.com", "理由"); err != nil {
		t.Fatalf("owner scope add: %v", err)
	}
	if _, err := as.AddManualScope(other, "subdomain", "foreign.example.com", "理由"); err != nil {
		t.Fatalf("other scope add: %v", err)
	}
	ownerRows := guardScopeRows(t, m, owner)
	otherRows := guardScopeRows(t, m, other)
	if len(ownerRows) != 1 || len(otherRows) != 1 {
		t.Fatalf("前置条件不成立：owner %d 行，other %d 行", len(ownerRows), len(otherRows))
	}

	// 删别的任务的行 ⇒ 不删。
	deleted, err := s.guardTaskScopeDelete(as, owner, otherRows[0].ID)
	if err != nil {
		t.Fatalf("跨任务删除应返回「未删除」而不是错误，实际 err=%v", err)
	}
	if deleted {
		t.Fatal("跨任务的范围行不得被删除")
	}
	if rows := guardScopeRows(t, m, other); len(rows) != 1 {
		t.Fatalf("别的任务的范围行被删掉了，剩 %d 行", len(rows))
	}

	// 删自己的行 ⇒ 删掉。
	deleted, err = s.guardTaskScopeDelete(as, owner, ownerRows[0].ID)
	if err != nil {
		t.Fatalf("delete own scope: %v", err)
	}
	if !deleted {
		t.Fatal("本任务自己的范围行必须删得掉")
	}
	if rows := guardScopeRows(t, m, owner); len(rows) != 0 {
		t.Fatalf("范围行没被删掉，剩 %d 行", len(rows))
	}
}

// TestGuardTaskScopeDeleteFailsClosedWhenScopeLookupFails 钉住 fail closed：
// 归属查询失败 ⇒ 拒绝删除。
func TestGuardTaskScopeDeleteFailsClosedWhenScopeLookupFails(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "fail closed delete")

	if err := m.pg.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	deleted, err := s.guardTaskScopeDelete(as, taskID, 1)
	if err == nil {
		t.Fatal("数据库故障时必须拒绝删除（fail closed）")
	}
	if deleted {
		t.Fatal("数据库故障时不得报告删除成功")
	}
}

// =====================================================================
// 端点三：POST /api/tasks/{id}/assets（与工具面 insert_assets 同副作用）
// =====================================================================

// guardTestAsset 建一个全局资产（不进任何任务范围）。
func guardTestAsset(t *testing.T, m *Manager, domain string) int64 {
	t.Helper()
	id, err := m.pg.Assets().UpsertRootDomain(db.UpsertRootDomainReq{Domain: domain})
	if err != nil {
		t.Fatalf("upsert root domain %s: %v", domain, err)
	}
	return id
}

// TestGuardTaskAssetAttachRejectsBlockedAssetWithToolSurfaceReason 钉住资产闸门：
// 命中拦截规则的资产挂不上，且拒绝理由与工具面逐字相同。
func TestGuardTaskAssetAttachRejectsBlockedAssetWithToolSurfaceReason(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "gate")

	blocked := fmt.Sprintf("blocked-%d.example.com", time.Now().UnixNano())
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blocked, "测试拦截", true); err != nil {
		t.Fatalf("create intercept rule: %v", err)
	}
	assetID := guardTestAsset(t, m, blocked)
	// 先把资产声明进任务范围（操作者侧声明），让判定只落在资产闸门上。
	if err := m.pg.AddTaskScopeAsset(taskID, assetID); err != nil {
		t.Fatalf("declare task scope asset: %v", err)
	}

	err := s.guardTaskAssetAttach(as, taskID, []int64{assetID})
	if err == nil {
		t.Fatal("命中拦截规则的资产不得挂载")
	}
	if !errors.Is(err, errTaskAssetGateDenied) {
		t.Fatalf("必须是资产闸门拒绝，实际: %v", err)
	}
	// 工具面同一条判定的理由必须一致。
	hits, toolErr := as.CheckAssetsIntercept(taskID, []int64{assetID})
	if toolErr != nil {
		t.Fatalf("tool surface gate: %v", toolErr)
	}
	if len(hits) != 1 {
		t.Fatalf("工具面判定应命中 1 条，实际 %d 条", len(hits))
	}
	if !strings.Contains(err.Error(), hits[0].Reason) {
		t.Fatalf("拒绝理由与工具面不一致：\n工具面: %s\nAPI  : %s", hits[0].Reason, err.Error())
	}
}

// TestGuardTaskAssetAttachRejectsOutOfScopeAsset 钉住范围注入视图判定：
// 范围外的资产挂不上 —— 即使用全局资产查询能查到它。
//
// 这条是「范围注入视图是安全前提，不是性能选择」的验收：若判定改用全局查询，
// 范围外的资产会混进判定，判定就等于没做。
func TestGuardTaskAssetAttachRejectsOutOfScopeAsset(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "out of scope")

	assetID := guardTestAsset(t, m, fmt.Sprintf("outofscope-%d.example.com", time.Now().UnixNano()))
	// 全局查询能找到它（它确实存在）。
	if _, err := as.GetByIDs([]int64{assetID}); err != nil {
		t.Fatalf("global asset lookup: %v", err)
	}
	// 但它不在任务的有效范围里。
	inScope, err := as.ScopedAssetIDs(taskID, []int64{assetID})
	if err != nil {
		t.Fatalf("scoped asset ids: %v", err)
	}
	if len(inScope) != 0 {
		t.Fatalf("前置条件不成立：资产竟在范围内 %v", inScope)
	}

	guardErr := s.guardTaskAssetAttach(as, taskID, []int64{assetID})
	if guardErr == nil {
		t.Fatal("范围外的资产不得挂载")
	}
	if !errors.Is(guardErr, errTaskAssetOutOfScope) {
		t.Fatalf("必须是范围外拒绝，实际: %v", guardErr)
	}
}

// TestGuardTaskAssetAttachAcceptsInScopeAsset 钉住 (a)：工具面会接受的请求，
// API 侧也接受 —— 资产已声明进任务范围时挂载成功。
func TestGuardTaskAssetAttachAcceptsInScopeAsset(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "in scope")

	assetID := guardTestAsset(t, m, fmt.Sprintf("inscope-%d.example.com", time.Now().UnixNano()))
	if err := m.pg.AddTaskScopeAsset(taskID, assetID); err != nil {
		t.Fatalf("declare task scope asset: %v", err)
	}
	if err := s.guardTaskAssetAttach(as, taskID, []int64{assetID}); err != nil {
		t.Fatalf("范围内的资产必须允许挂载: %v", err)
	}
}

// TestGuardTaskAssetAttachFailsClosedWhenScopeLookupFails 钉住 fail closed：
// 闸门规则 / 范围判定读不到 ⇒ 拒绝挂载。
func TestGuardTaskAssetAttachFailsClosedWhenScopeLookupFails(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "fail closed attach")

	if err := m.pg.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if err := s.guardTaskAssetAttach(as, taskID, []int64{1}); err == nil {
		t.Fatal("数据库故障时必须拒绝挂载（fail closed）")
	}
}

// TestGuardTaskScopeInputsAppliesAssetGate 钉住 scope 分支（登记范围规则）的
// 资产闸门：命中拦截规则的域名登记不上，且理由与工具面同一套 EvaluateAssetGate。
func TestGuardTaskScopeInputsAppliesAssetGate(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "scope inputs gate")

	blocked := fmt.Sprintf("blocked-scope-%d.example.com", time.Now().UnixNano())
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blocked, "测试拦截", true); err != nil {
		t.Fatalf("create intercept rule: %v", err)
	}

	err := s.guardTaskScopeInputs(as, taskID, []db.ScopeInput{{Kind: "domain", Value: blocked}})
	if err == nil {
		t.Fatal("命中拦截规则的域名不得登记为任务范围")
	}
	if !errors.Is(err, errTaskAssetGateDenied) {
		t.Fatalf("必须是资产闸门拒绝，实际: %v", err)
	}
	// 工具面同一套闸门的理由必须一致。
	blockRules, ruleErr := as.ListAssetInterceptRules()
	if ruleErr != nil {
		t.Fatalf("list intercept rules: %v", ruleErr)
	}
	decision := db.EvaluateAssetGate(blockRules, nil, []string{blocked}, nil, nil)
	if decision.Allowed {
		t.Fatal("前置条件不成立：工具面闸门竟放行")
	}
	if !strings.Contains(err.Error(), decision.Reason) {
		t.Fatalf("拒绝理由与工具面不一致：\n工具面: %s\nAPI  : %s", decision.Reason, err.Error())
	}

	// 用独立根域（同包其它用例会在 example.com 下留全局 block 规则）。
	clean := fmt.Sprintf("clean-scope-%d.org", time.Now().UnixNano())
	if err := s.guardTaskScopeInputs(as, taskID, []db.ScopeInput{{Kind: "domain", Value: clean}}); err != nil {
		t.Fatalf("未被拦截的域名必须允许登记: %v", err)
	}
}

// TestAttachTaskAssetsHTTPRejectsBlockedAsset 走真实 HTTP handler 验一遍：
// 被闸门拒绝的资产一个都不能挂上。
func TestAttachTaskAssetsHTTPRejectsBlockedAsset(t *testing.T) {
	m := guardTestManager(t)
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "http attach")

	blocked := fmt.Sprintf("blocked-http-%d.example.com", time.Now().UnixNano())
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blocked, "测试拦截", true); err != nil {
		t.Fatalf("create intercept rule: %v", err)
	}
	assetID := guardTestAsset(t, m, blocked)
	if err := m.pg.AddTaskScopeAsset(taskID, assetID); err != nil {
		t.Fatalf("declare task scope asset: %v", err)
	}

	body, err := json.Marshal(map[string]any{
		"asset_ids":      []int64{assetID},
		"source_summary": "操作者勾选",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/1/assets", bytes.NewReader(body))
	req.SetPathValue("id", i64s(taskID))
	rec := httptest.NewRecorder()
	s.attachTaskAssets(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("被拦截的资产应返回 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "资产未通过任务测试范围校验") {
		t.Fatalf("拒绝理由不对：%s", rec.Body.String())
	}
	var links int
	if err := m.pg.QueryRow(`SELECT count(*) FROM task_asset_links WHERE task_id=$1 AND asset_id=$2`, taskID, assetID).Scan(&links); err != nil {
		t.Fatalf("count links: %v", err)
	}
	if links != 0 {
		t.Fatalf("被拒绝的挂载仍留下了 %d 条资产链接", links)
	}
}

// =====================================================================
// 端点四：POST/PUT/DELETE /api/tasks/{id}/intercept-rules(+toggle)
// =====================================================================

// TestGuardTaskInterceptRuleProtectsCommandLevelRules 钉住最锋利的那条边：
// 命令级（证据保全）规则是安全控制，API 侧不得新建 / 改写 / 删除 / 停用它。
func TestGuardTaskInterceptRuleProtectsCommandLevelRules(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "intercept protect")

	// 命令级规则由平台的证据保全策略安装（唯一入口：db.AddTaskInterceptRule）。
	if err := as.AddTaskInterceptRule(taskID, "[任务级·证据保全] 改写日志内容", `(?i)\bsed\b`, "禁止改写日志"); err != nil {
		t.Fatalf("install command rule: %v", err)
	}
	rules, err := as.ListTaskInterceptRules(taskID)
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	if len(rules) != 1 {
		t.Fatalf("前置条件不成立：命令级规则 %d 条", len(rules))
	}
	commandRule := rules[0]
	if commandRule.Kind != db.TaskCommandRuleKind {
		t.Fatalf("前置条件不成立：规则 kind=%q", commandRule.Kind)
	}

	// 新建命令级规则 ⇒ 拒绝。
	createErr := guardTaskInterceptRuleCreate(&taskInterceptRuleReq{Kind: db.TaskCommandRuleKind, Pattern: `(?i)rm`})
	if !errors.Is(createErr, errTaskCommandRuleProtected) {
		t.Fatalf("新建命令级规则必须被拒，实际: %v", createErr)
	}

	// 改写命令级规则 ⇒ 拒绝。
	if err := s.guardTaskInterceptRuleMutate(as, taskID, commandRule.ID); !errors.Is(err, errTaskCommandRuleProtected) {
		t.Fatalf("改写命令级规则必须被拒，实际: %v", err)
	}

	// 停用命令级规则 ⇒ 拒绝；启用（加固方向）⇒ 放行。
	if err := s.guardTaskInterceptRuleToggle(as, taskID, commandRule.ID, false); !errors.Is(err, errTaskCommandRuleProtected) {
		t.Fatalf("停用命令级规则必须被拒，实际: %v", err)
	}
	if err := s.guardTaskInterceptRuleToggle(as, taskID, commandRule.ID, true); err != nil {
		t.Fatalf("启用命令级规则（加固）必须放行: %v", err)
	}

	// 规则必须还在（没被任何一条路径动过）。
	after, err := as.ListTaskInterceptRules(taskID)
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	if len(after) != 1 || after[0].ID != commandRule.ID || !after[0].Enabled {
		t.Fatalf("命令级规则被改动：%+v", after)
	}
}

// TestGuardTaskInterceptRuleAllowsAssetLevelRules 钉住另一侧：资产级规则是操作者
// 自己的测试范围声明，改写/删除照常放行（判定不能把操作者的正常功能一起锁死）。
func TestGuardTaskInterceptRuleAllowsAssetLevelRules(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "intercept asset level")

	rule, err := as.CreateTaskInterceptRule(taskID, "block", "exact_domain", "example.com", "操作者自己加的", true)
	if err != nil {
		t.Fatalf("create asset rule: %v", err)
	}
	if err := s.guardTaskInterceptRuleMutate(as, taskID, rule.ID); err != nil {
		t.Fatalf("资产级规则的改写必须放行: %v", err)
	}
	if err := s.guardTaskInterceptRuleToggle(as, taskID, rule.ID, false); err != nil {
		t.Fatalf("资产级规则的停用必须放行: %v", err)
	}
}

// TestGuardTaskInterceptRuleFailsClosedWhenRuleLookupFails 钉住 fail closed：
// 规则读不到 ⇒ 拒绝改动（不能因为「查不到这条规则是什么」就放行）。
func TestGuardTaskInterceptRuleFailsClosedWhenRuleLookupFails(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "intercept fail closed")

	if err := m.pg.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if err := s.guardTaskInterceptRuleMutate(as, taskID, 1); err == nil {
		t.Fatal("数据库故障时必须拒绝改写（fail closed）")
	}
	if err := s.guardTaskInterceptRuleToggle(as, taskID, 1, false); err == nil {
		t.Fatal("数据库故障时必须拒绝停用（fail closed）")
	}
}

// TestTaskInterceptRuleHTTPMutationRejected 走真实 HTTP handler 验一遍：
// 命令级规则经 API 改不动。
func TestTaskInterceptRuleHTTPMutationRejected(t *testing.T) {
	m := guardTestManager(t)
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "intercept http")

	if err := m.pg.Assets().AddTaskInterceptRule(taskID, "[任务级·证据保全] 清理日志", `(?i)\bhistory\s+-c\b`, "禁止清历史"); err != nil {
		t.Fatalf("install command rule: %v", err)
	}
	rules, err := m.pg.Assets().ListTaskInterceptRules(taskID)
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	ruleID := rules[0].ID

	// 新建命令级规则 ⇒ 400。
	createBody, err := json.Marshal(map[string]any{
		"enabled": true, "action": "block", "kind": db.TaskCommandRuleKind, "pattern": `(?i)rm`,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/1/intercept-rules", bytes.NewReader(createBody))
	req.SetPathValue("id", i64s(taskID))
	rec := httptest.NewRecorder()
	s.taskInterceptCreateRule(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("新建命令级规则应返回 400，实际 %d：%s", rec.Code, rec.Body.String())
	}

	// 删除命令级规则 ⇒ 400（且规则必须还在）。
	delReq := httptest.NewRequest(http.MethodDelete, "/api/tasks/1/intercept-rules/1", nil)
	delReq.SetPathValue("id", i64s(taskID))
	delReq.SetPathValue("rid", i64s(ruleID))
	delRec := httptest.NewRecorder()
	s.taskInterceptDeleteRule(delRec, delReq)
	if delRec.Code != http.StatusBadRequest {
		t.Fatalf("删除命令级规则应返回 400，实际 %d：%s", delRec.Code, delRec.Body.String())
	}

	// 停用命令级规则 ⇒ 400。
	toggleBody, err := json.Marshal(map[string]any{"enabled": false})
	if err != nil {
		t.Fatal(err)
	}
	toggleReq := httptest.NewRequest(http.MethodPost, "/api/tasks/1/intercept-rules/1/toggle", bytes.NewReader(toggleBody))
	toggleReq.SetPathValue("id", i64s(taskID))
	toggleReq.SetPathValue("rid", i64s(ruleID))
	toggleRec := httptest.NewRecorder()
	s.taskInterceptToggleRule(toggleRec, toggleReq)
	if toggleRec.Code != http.StatusBadRequest {
		t.Fatalf("停用命令级规则应返回 400，实际 %d：%s", toggleRec.Code, toggleRec.Body.String())
	}

	after, err := m.pg.Assets().ListTaskInterceptRules(taskID)
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	if len(after) != 1 || !after[0].Enabled {
		t.Fatalf("命令级规则被 API 改动了：%+v", after)
	}
}

// =====================================================================
// 操作者侧 vs agent 侧的区分
// =====================================================================

// TestOperatorScopeDeclarationIsNotCappedAndDoesNotConsumeAgentBudget 钉住区分：
//
//   - 操作者侧声明（db.AddTaskScopeAsset / db.RegisterTaskAssetScopes）不受 agent
//     扩权上限约束 —— 人工设范围是授权决定本身。
//   - 操作者侧声明不消耗 agent 的扩张预算 —— 否则人工设一次范围就把 agent 的
//     额度吃光了。
//   - agent 侧通道（add_task_scope 工具面）两者都受约束；
//   - 人工侧 API 闸门（/scope）不吃 agent 预算，但同样过资产拦截闸门。
func TestOperatorScopeDeclarationIsNotCappedAndDoesNotConsumeAgentBudget(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "operator vs agent")

	// 操作者侧：声明 12 个资产（远超 agent 的扩权上限 8 条）—— 全部成功。
	for i := 0; i < 12; i++ {
		assetID := guardTestAsset(t, m, fmt.Sprintf("operator-%d-%d.example.com", time.Now().UnixNano(), i))
		if err := m.pg.AddTaskScopeAsset(taskID, assetID); err != nil {
			t.Fatalf("操作者侧资产声明第 %d 条被拒（不该受 agent 上限约束）: %v", i+1, err)
		}
	}

	// 操作者侧：声明根域范围（agent 侧被拒的 kind）—— 仍然成功。
	if _, err := as.RegisterTaskAssetScopes(taskID, []db.ScopeInput{{Kind: "domain", Value: "operator-root.example.com"}}); err != nil {
		t.Fatalf("操作者侧根域范围声明被拒（不该受 agent kind 白名单约束）: %v", err)
	}
	rows := guardScopeRows(t, m, taskID)
	manualRows := 0
	for _, row := range rows {
		if row.Source == "manual" {
			manualRows++
		}
	}
	if manualRows != 13 {
		t.Fatalf("操作者侧声明应落 13 行 manual 来源，实际 %d 行（共 %d 行）", manualRows, len(rows))
	}

	// 人工侧 /scope 闸门：不吃 agent 预算，仍可声明根域（独立根域避开同包其它用例的全局拦截规则）。
	apiRoot := fmt.Sprintf("api-root-%d.org", time.Now().UnixNano())
	if err := s.guardTaskScopeAdd(as, taskID, taskScopeAddRequest{Kind: "root_domain", Value: apiRoot, Reason: "理由"}); err != nil {
		t.Fatalf("人工侧 /scope 根域声明被 agent kind 白名单误拒: %v", err)
	}
	if _, err := as.AddManualScope(taskID, "root_domain", apiRoot, "理由"); err != nil {
		t.Fatalf("人工侧 /scope 根域写库失败: %v", err)
	}

	// agent 侧：预算没被操作者吃掉，仍能加满上限。
	cap := db.AgentScopeExpansionCap()
	for i := 0; i < cap; i++ {
		domain := fmt.Sprintf("agent-%d-%d.example.com", time.Now().UnixNano(), i)
		if _, err := as.AddAgentScope(taskID, "subdomain", domain, "理由", "agent"); err != nil {
			t.Fatalf("agent 侧第 %d 条被拒（操作者的声明不该占 agent 预算）: %v", i+1, err)
		}
	}
	// 再加一条 ⇒ 上限拒绝。
	if _, err := as.AddAgentScope(taskID, "subdomain", "agent-over.example.com", "理由", "agent"); err == nil {
		t.Fatal("agent 侧超出上限必须被拒")
	}

	// agent 侧：kind 白名单仍生效（操作者侧能声明 root_domain，agent 侧不能）。
	if _, err := as.AddAgentScope(taskID, "root_domain", "agent-root.example.com", "理由", "agent"); err == nil {
		t.Fatal("agent 侧不得自行把范围扩到 root_domain")
	}
}

// =====================================================================
// S3-22C：人工范围展开不得绕过资产拦截闸（scopeTargetCTE 干跑）
// =====================================================================

// TestGuardTaskScopeAddEffectiveAssetsBypass 钉住「闸门判定对象 = 该范围按
// scopeTargetCTE 将拉入的有效资产集」，覆盖三类绕过与混装：
//   - root_domain 拉入被 exact_domain 拦截的子域；
//   - company 拉入被 exact_domain / fuzzy_domain 拦截的企业资产；
//   - cidr 覆盖被 cidr / exact_ip 拦截的 IP；
//   - 混装批次中只要一条范围越界，整批拒绝、零落库；
//   - 干净范围照常写 manual，不吃 agent 扩权预算。
func TestGuardTaskScopeAddEffectiveAssetsBypass(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	tag := fmt.Sprint(time.Now().UnixNano())

	blockedDomain := fmt.Sprintf("blocked-%s.example.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blockedDomain, "禁测子域", true); err != nil {
		t.Fatalf("create exact_domain block: %v", err)
	}
	if _, err := m.pg.CreateAssetInterceptRule("cidr", "203.0.113.128/25", "禁测网段", true); err != nil {
		t.Fatalf("create cidr block: %v", err)
	}

	// 企业及其资产：company 范围按 a.company_id 拉入全部资产。
	companyName := "Bypass公司-" + tag
	companyID, _, _, _, _, err := m.pg.Companies().CreateCompanyWithScope(companyName, "",
		[]db.ScopeInput{{Kind: "domain", Value: "example.com"}}, "bypass")
	if err != nil {
		t.Fatalf("create company: %v", err)
	}
	blockedAssetID := guardTestAsset(t, m, blockedDomain)
	if _, err := m.pg.Exec(`UPDATE assets SET company_id=$1 WHERE id=$2`, companyID, blockedAssetID); err != nil {
		t.Fatalf("bind company asset: %v", err)
	}
	// 网段内被 CIDR 规则覆盖的资产。
	blockedIPAssetID, err := as.UpsertIP(db.UpsertIPReq{IP: "203.0.113.200"})
	if err != nil {
		t.Fatalf("upsert blocked ip: %v", err)
	}
	_ = blockedIPAssetID

	bypassCases := []struct {
		name  string
		kind  string
		value string
	}{
		{"root_domain 拉入拦截子域", "root_domain", "example.com"},
		{"company 拉入拦截企业资产", "company", companyName},
		{"cidr 覆盖范围与拦截网段重叠", "cidr", "203.0.113.0/24"},
		{"ip 落在拦截网段内", "ip", "203.0.113.200"},
		{"混装：干净子域 + 越界根域", "", ""}, // 由下方特殊构造
	}

	for _, tc := range bypassCases {
		t.Run(tc.name, func(t *testing.T) {
			taskID := guardTestTask(t, m, "scope bypass")
			inputs := []db.ScopeInput{{Kind: tc.kind, Value: tc.value}}
			if tc.name == "混装：干净子域 + 越界根域" {
				inputs = []db.ScopeInput{
					{Kind: "subdomain", Value: fmt.Sprintf("clean-%s.org", tag)},
					{Kind: "root_domain", Value: "example.com"},
					{Kind: "cidr", Value: "203.0.113.0/24"},
				}
			}
			gerr := s.guardTaskScopeInputs(as, taskID, inputs)
			if gerr == nil {
				t.Fatalf("范围展开绕过被放行：%v", inputs)
			}
			if !errors.Is(gerr, errTaskAssetGateDenied) {
				t.Fatalf("必须是资产闸门拒绝，实际: %v", gerr)
			}
			if !strings.Contains(gerr.Error(), "命中资产拦截规则") {
				t.Fatalf("必须保留拦截规则理由，实际: %v", gerr)
			}
			if rows := guardScopeRows(t, m, taskID); len(rows) != 0 {
				t.Fatalf("被拒批次落库了 %d 行范围", len(rows))
			}
		})
	}

	// 干净范围仍可写 manual，且不吃 agent 扩权预算。
	cleanTask := guardTestTask(t, m, "scope clean")
	cap := db.AgentScopeExpansionCap()
	for i := 0; i < cap; i++ {
		value := fmt.Sprintf("ok-%s-%d.org", tag, i)
		if err := s.guardTaskScopeAdd(as, cleanTask, taskScopeAddRequest{Kind: "root_domain", Value: value}); err != nil {
			t.Fatalf("干净根域第 %d 条被误拒: %v", i+1, err)
		}
		if _, err := as.AddManualScope(cleanTask, "root_domain", value, "理由"); err != nil {
			t.Fatalf("干净根域第 %d 条写库失败: %v", i+1, err)
		}
	}
	for i := 0; i < cap; i++ {
		if _, err := as.AddAgentScope(cleanTask, "subdomain", fmt.Sprintf("agent-%s-%d.org", tag, i), "理由", "agent"); err != nil {
			t.Fatalf("agent 侧预算被人工范围吃掉: %v", err)
		}
	}
}

// TestTaskScopeAddHTTPRejectsRootDomainBypass 走真实 handler：root_domain 展开
// 命中 exact_domain 拦截规则时必须 400 且零落库。
func TestTaskScopeAddHTTPRejectsRootDomainBypass(t *testing.T) {
	m := guardTestManager(t)
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "http scope bypass")
	tag := fmt.Sprint(time.Now().UnixNano())
	blocked := fmt.Sprintf("blocked-%s.example.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blocked, "禁测", true); err != nil {
		t.Fatalf("create block: %v", err)
	}

	body, err := json.Marshal(map[string]any{"kind": "root_domain", "value": "example.com", "reason": "绕过尝试"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/1/scope", bytes.NewReader(body))
	req.SetPathValue("id", i64s(taskID))
	rec := httptest.NewRecorder()
	s.taskScopeAdd(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("绕过必须返回 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rows := guardScopeRows(t, m, taskID); len(rows) != 0 {
		t.Fatalf("被拒请求落库了 %d 行范围", len(rows))
	}
}
