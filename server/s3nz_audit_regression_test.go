package server

// Step3 server N–Z 只读审计 7 项缺陷的回归断言（先钉断言，再改实现）。
// 每一条都对应一个明确的现状证据；所有断言均为收紧，不放宽既有 fail-closed 语义。

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ── 1. P1 测绘源凭据经传输错误明文落库/审计/前端/LLM 转录 ──────────────────────

func TestS3NZReconTransportErrorsAreRedacted(t *testing.T) {
	reconTestMasterKey(t)
	s, pg := taskHallTestServer(t)
	resetReconSource(t, pg, "fofa")

	const secret = "sk-live-s3nz-SECRET-98765"
	const email = "operator@example.com"
	withSecret := func(host string) string {
		return host + "/api/v1/info/my?email=" + url.QueryEscape(email) + "&key=" + url.QueryEscape(secret)
	}

	// 1a. *url.Error（连接拒绝）不得把 URL query 里的凭据原样上抛。
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := withSecret(srv.URL)
	srv.Close()
	req, err := http.NewRequest(http.MethodGet, closedURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, terr := reconDo(context.Background(), &http.Client{Timeout: 2 * time.Second}, req)
	if terr == nil {
		t.Fatal("不可达端点必须报错（fail-closed）")
	}
	if strings.Contains(terr.Error(), secret) || strings.Contains(terr.Error(), email) {
		t.Fatalf("*url.Error 泄露凭据: %s", terr.Error())
	}

	// 1b. 非 200 响应片段回显带凭据的 URL 时，同样必须脱敏。
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":true,"reason":"upstream rejected %s"}`, withSecret("http://upstream.example.test"))
	}))
	defer echo.Close()
	ereq, err := http.NewRequest(http.MethodGet, withSecret(echo.URL), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := reconDo(context.Background(), &http.Client{Timeout: 3 * time.Second}, ereq)
	if rerr == nil {
		t.Fatal("非 200 响应必须报错（fail-closed）")
	}
	if strings.Contains(rerr.Error(), secret) || strings.Contains(rerr.Error(), email) {
		t.Fatalf("响应片段泄露凭据: %s", rerr.Error())
	}

	// 1c. verify 门：verify_error 落库、审计链、HTTP 响应三处都不得带明文凭据。
	if err := pg.SetReconSourceEnabled("fofa", true); err != nil {
		t.Fatal(err)
	}
	if err := pg.SaveReconSourceCredential("fofa", email+":"+secret); err != nil {
		t.Fatal(err)
	}
	verifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":true,"reason":"upstream %s"}`, withSecret("http://verify.example.test"))
	}))
	defer verifySrv.Close()
	client, cerr := s.buildReconClient("fofa", verifySrv.URL, "")
	if cerr != nil {
		t.Fatal(cerr)
	}
	verr := client.Verify(context.Background())
	if verr == nil {
		t.Fatal("verify 必须失败（fail-closed）")
	}
	if strings.Contains(verr.Error(), secret) || strings.Contains(verr.Error(), email) {
		t.Fatalf("Verify 错误泄露凭据: %s", verr.Error())
	}
	// 直接打 HTTP handler（固定 base 需要 credBase 覆盖，这里走 handler 复核审计与 verify_error）。
	_ = pg.MarkReconSourceVerified("fofa", redactExternalTransportError(verr))
	rec := httptest.NewRecorder()
	hreq := httptest.NewRequest(http.MethodPost, "/api/recon/sources/fofa/verify", nil)
	hreq.SetPathValue("name", "fofa")
	s.reconVerifyHandler(rec, hreq)
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("verify HTTP 响应泄露凭据: %s", rec.Body.String())
	}
	row, err := pg.GetReconSource("fofa")
	if err != nil || row == nil {
		t.Fatalf("读源态: %v %v", err, row)
	}
	if strings.Contains(row.VerifyErr, secret) || strings.Contains(row.VerifyErr, email) {
		t.Fatalf("verify_error 落库泄露凭据: %s", row.VerifyErr)
	}
	var auditPayload string
	if err := pg.QueryRow(`SELECT COALESCE(payload::text,'') FROM audit_events WHERE action='recon_verify_failed' ORDER BY id DESC LIMIT 1`).Scan(&auditPayload); err == nil {
		if strings.Contains(auditPayload, secret) || strings.Contains(auditPayload, email) {
			t.Fatalf("审计链泄露凭据: %s", auditPayload)
		}
	}

	// 1d. recon_search 工具结果（喂给 LLM 的 tool_result）不得带明文凭据。
	_ = pg.MarkReconSourceVerified("fofa", "")
	tool := s.reconToolFor("fofa")
	if tool == nil {
		t.Fatal("fofa_search 工具应可构造")
	}
	res, callErr := tool.Call(context.Background(), json.RawMessage(`{"query":"domain=\"example.com\""}`), nil)
	if callErr != nil {
		t.Fatal(callErr)
	}
	if !res.IsError {
		t.Fatal("查询失败必须返回错误结果（fail-closed）")
	}
	if strings.Contains(res.Flatten(), secret) || strings.Contains(res.Flatten(), email) {
		t.Fatalf("recon_search 工具结果泄露凭据: %s", res.Flatten())
	}
}

// ── 2. P2 /api/tasks/{id}/scope 绕过资产拦截闸 ───────────────────────────────

func TestS3NZManualScopeAddAppliesAssetGate(t *testing.T) {
	m := guardTestManager(t)
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "s3nz manual scope gate")
	tag := fmt.Sprint(time.Now().UnixNano())

	blockedSub := fmt.Sprintf("blocked-s3nz-%s.example.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blockedSub, "测试拦截", true); err != nil {
		t.Fatal(err)
	}
	blockedRoot := fmt.Sprintf("blocked-root-%s.example.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blockedRoot, "测试拦截根域", true); err != nil {
		t.Fatal(err)
	}
	blockedCompanyDomain := fmt.Sprintf("company-blocked-%s.example.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blockedCompanyDomain, "测试拦截企业范围", true); err != nil {
		t.Fatal(err)
	}
	// root_domain 会归一化到 eTLD+1：拦根域时必须同时检根域候选。
	blockedApex := fmt.Sprintf("s3nzroot%s.com", tag)
	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blockedApex, "测试拦截归一化根域", true); err != nil {
		t.Fatal(err)
	}
	companyName := "S3NZ公司-" + tag
	_, added, _, invalid, _, err := m.pg.Companies().CreateCompanyWithScope(companyName, "",
		[]db.ScopeInput{{Kind: "domain", Value: blockedCompanyDomain}}, "s3nz")
	if err != nil || added != 1 || invalid != 0 {
		t.Fatalf("create company with scope: added=%d invalid=%d err=%v", added, invalid, err)
	}

	postScope := func(kind, value string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"kind": kind, "value": value, "reason": "人工声明"})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/1/scope", bytes.NewReader(body))
		req.SetPathValue("id", i64s(taskID))
		s.taskScopeAdd(rec, req)
		return rec
	}

	// 被 action=block 命中的 subdomain / root_domain / company 一律拒，且零落库。
	for _, tc := range []struct{ kind, value string }{
		{"subdomain", blockedSub},
		{"root_domain", blockedRoot},
		{"root_domain", "sub." + blockedApex},
		{"company", companyName},
	} {
		rec := postScope(tc.kind, tc.value)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s=%s 应被闸门拒绝 400，实际 %d: %s", tc.kind, tc.value, rec.Code, rec.Body.String())
		}
		if rows := guardScopeRows(t, m, taskID); len(rows) != 0 {
			t.Fatalf("%s 被拒却落库了 %d 行", tc.kind, len(rows))
		}
	}
	// 解析失败 / 未知 kind 一律 fail-closed 拒绝。
	if rec := postScope("not_a_kind", "whatever"); rec.Code != http.StatusBadRequest {
		t.Fatalf("未知 kind 应 400，实际 %d", rec.Code)
	}
	if rec := postScope("subdomain", "   "); rec.Code != http.StatusBadRequest {
		t.Fatalf("空值应 400，实际 %d", rec.Code)
	}

	// 未被拦截的人工声明照常放行（source=manual），且不吃 agent 扩权预算。
	clean := fmt.Sprintf("clean-%s.example.com", tag)
	rec := postScope("subdomain", clean)
	if rec.Code != http.StatusOK {
		t.Fatalf("未拦截 subdomain 应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rows := guardScopeRows(t, m, taskID)
	if len(rows) != 1 || rows[0].Source != "manual" || rows[0].Kind != "subdomain" {
		t.Fatalf("人工范围行不符: %+v", rows)
	}
	cap := db.AgentScopeExpansionCap()
	for i := 0; i < cap+2; i++ {
		r := postScope("subdomain", fmt.Sprintf("manual-%s-%d.example.com", tag, i))
		if r.Code != http.StatusOK {
			t.Fatalf("人工侧第 %d 条被 agent 预算卡住（不该）: %d %s", i+1, r.Code, r.Body.String())
		}
	}
	// agent 侧预算仍然完整可用。
	as := m.pg.Assets()
	for i := 0; i < cap; i++ {
		if _, err := as.AddAgentScope(taskID, "subdomain", fmt.Sprintf("agent-%s-%d.example.com", tag, i), "理由", "agent"); err != nil {
			t.Fatalf("agent 侧第 %d 条被人工声明吃掉预算: %v", i+1, err)
		}
	}
	if _, err := as.AddAgentScope(taskID, "subdomain", fmt.Sprintf("agent-over-%s.example.com", tag), "理由", "agent"); err == nil {
		t.Fatal("agent 侧超上限必须被拒")
	}
}

// ── 3. P2 createTask 校验 engagement_profile 晚于建任务 ───────────────────────

func TestS3NZCreateTaskInvalidEngagementProfileHasNoOrphan(t *testing.T) {
	s, pg := taskHallTestServer(t)
	tag := fmt.Sprint(time.Now().UnixNano())
	scopeCID := arch33HTTPScopeCompany(t, pg)
	const descPrefix = "s3nz-orphan-check-"
	var before int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE description LIKE $1`, descPrefix+"%").Scan(&before); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{
		"description":        descPrefix + tag,
		"goal":               "验证非法授权面零副作用",
		"engagement_profile": "yolo_mode",
		"company_ids":        []int64{scopeCID},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewReader(body))
	s.createTask(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 engagement_profile 应 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var after int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE description LIKE $1`, descPrefix+"%").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("非法授权面留下了 %d 条孤儿任务（before=%d after=%d）", after-before, before, after)
	}

	// 合法授权面仍正常落库（归一化后写入），不是一律拒绝。
	bodyOK, _ := json.Marshal(map[string]any{
		"description":        descPrefix + "ok-" + tag,
		"goal":               "验证合法授权面",
		"engagement_profile": "passive_recon",
		"company_ids":        []int64{scopeCID},
	})
	recOK := httptest.NewRecorder()
	s.createTask(recOK, httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewReader(bodyOK)))
	if recOK.Code != http.StatusCreated {
		t.Fatalf("合法 engagement_profile 应 201，实际 %d: %s", recOK.Code, recOK.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析建任务响应: %v", err)
	}
	id := mustTaskID(t, created.ID)
	if got := pg.TaskEngagementProfile(id); got != db.EngagementPassiveRecon {
		t.Fatalf("授权面应落 passive_recon，实际 %q", got)
	}
	t.Cleanup(func() { _, _ = s.m.DeleteTask(i64s(id), DeleteTaskOptions{}) })
}

// ── 4. P2 任务级信任规则 kind='tool_input' 违反 DB CHECK + 50 条上限 ────────────

func TestS3NZTrustRuleTaskScopeRejectedAndCapCountsTaskRules(t *testing.T) {
	s, pg := taskHallTestServer(t)
	taskID := guardTestTask(t, s.m, "s3nz trust cap")
	tag := fmt.Sprint(time.Now().UnixNano())
	const pattern = `^grep s3nz-[a-z]+ /app/data$`

	// 4a. task_id>0 明确 400（仅支持全局），绝不写 task_intercept_rules。
	body, _ := json.Marshal(map[string]any{
		"tool": "Bash", "pattern": pattern, "task_id": taskID,
		"reason": "s3nz", "operator": "operator", "confirm": false,
	})
	rec := httptest.NewRecorder()
	s.trustRuleCreate(rec, httptest.NewRequest(http.MethodPost, "/api/intercept/trust-rules", bytes.NewReader(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("任务级信任规则应 400（仅支持全局），实际 %d: %s", rec.Code, rec.Body.String())
	}
	var taskRuleCount int
	if err := pg.QueryRow(`SELECT count(*) FROM task_intercept_rules WHERE task_id=$1`, taskID).Scan(&taskRuleCount); err != nil {
		t.Fatal(err)
	}
	if taskRuleCount != 0 {
		t.Fatalf("任务级信任规则不应落库，实际 %d 行", taskRuleCount)
	}

	// 4b. 上限判定纳入已存在的任务级信任规则（49 全局 + 1 任务级 = 50 ⇒ 409）。
	var globalIDs []int64
	for i := 0; i < maxTrustRules-1; i++ {
		rule, err := pg.CreateInterceptRule(fmt.Sprintf("%s s3nz-%s-%d %s", trustRulePrefix, tag, i, pattern),
			"tool_input", "regex", fmt.Sprintf("^grep s3nz-%s-%d /app/data$", tag, i), "allow", "s3nz cap test", 40, false, false, 0, "", nil)
		if err != nil {
			t.Fatalf("seed global trust rule %d: %v", i, err)
		}
		globalIDs = append(globalIDs, rule.ID)
	}
	t.Cleanup(func() {
		for _, id := range globalIDs {
			_ = pg.DeleteInterceptRule(id)
		}
	})
	taskRule, err := pg.Assets().CreateTaskInterceptRule(taskID, "allow", "exact_domain",
		fmt.Sprintf("s3nz-task-%s.example.com", tag), fmt.Sprintf("%s by operator：s3nz cap test", trustRulePrefix), false)
	if err != nil {
		t.Fatalf("seed task-level trust rule: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Assets().DeleteTaskInterceptRule(taskID, taskRule.ID) })

	body2, _ := json.Marshal(map[string]any{
		"tool": "Bash", "pattern": pattern, "task_id": 0,
		"reason": "s3nz", "operator": "operator", "confirm": false,
	})
	rec2 := httptest.NewRecorder()
	s.trustRuleCreate(rec2, httptest.NewRequest(http.MethodPost, "/api/intercept/trust-rules", bytes.NewReader(body2)))
	if rec2.Code != http.StatusConflict {
		t.Fatalf("任务级信任规则应计入 50 条上限，返回 409，实际 %d: %s", rec2.Code, rec2.Body.String())
	}
}

// ── 5. P2 报告合并 ZIP 预算漏帧头/清单开销 ──────────────────────────────────

func TestS3NZCombineZipReservesFrameOverhead(t *testing.T) {
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	// 数据本身比 maxCombineBytes 小 128 字节，但加上 ZIP 帧头/data descriptor/
	// 中央目录/manifest 后超过预算 ⇒ 必须在写下载头之前返回 413。
	rp := &db.Report{ID: 99, Title: "超限报告", Content: strings.Repeat("x", maxCombineBytes-128)}
	rec := httptest.NewRecorder()
	(&Server{}).reportsCombineZip(rec, httptest.NewRequest(http.MethodPost, "/api/reports/combine", nil),
		[]*db.Report{rp}, reportsCombineReq{}, now)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("ZIP 帧头超预算应在写响应头前 413，实际 %d（body=%d 字节，前缀=%q）",
			rec.Code, rec.Body.Len(), string(rec.Body.Bytes()[:min(rec.Body.Len(), 8)]))
	}
	if bytes.HasPrefix(rec.Body.Bytes(), []byte("PK")) {
		t.Fatal("413 响应不得吐出半截 ZIP 归档")
	}

	// 对照组：留足帧头余量时应正常返回 200 且 ZIP 合法。
	rpOK := &db.Report{ID: 100, Title: "正常报告", Content: strings.Repeat("y", maxCombineBytes-4096)}
	recOK := httptest.NewRecorder()
	(&Server{}).reportsCombineZip(recOK, httptest.NewRequest(http.MethodPost, "/api/reports/combine", nil),
		[]*db.Report{rpOK}, reportsCombineReq{}, now)
	if recOK.Code != http.StatusOK {
		t.Fatalf("预算内 ZIP 应 200，实际 %d: %s", recOK.Code, recOK.Body.String()[:min(recOK.Body.Len(), 200)])
	}
	zr, err := zip.NewReader(bytes.NewReader(recOK.Body.Bytes()), int64(recOK.Body.Len()))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("预算内 ZIP 应合法且含 2 成员，err=%v files=%d", err, len(zr.File))
	}
}

// ── 7. P2 scheduler/归档常驻 goroutine 无 recover ─────────────────────────────

func TestS3NZBackgroundGoroutinePanicIsRecoveredAndResetRuns(t *testing.T) {
	var resetRan atomic.Bool
	done := make(chan struct{})
	runGuardedGoroutine("s3nz-test", func() {
		resetRan.Store(true)
		close(done)
	}, func() {
		panic("s3nz injected panic")
	})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("panic 后状态复位/WaitGroup Done 未执行")
	}
	if !resetRan.Load() {
		t.Fatal("panic 后复位回调未执行")
	}
}

// ── 6. P2 Nuclei 模板解析先全量 ReadFile 后判 512KiB + 符号链接 ────────────────

func TestS3NZNucleiTemplateBoundedReadAndSymlink(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "valid.yaml")
	if err := os.WriteFile(valid, []byte("id: s3nz-valid\ninfo:\n  name: ok\n  severity: info\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big.yaml")
	bigContent := "id: s3nz-big\ninfo:\n  name: big\n  severity: info\n# " + strings.Repeat("a", 512*1024)
	if err := os.WriteFile(big, []byte(bigContent), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(valid, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	if _, err := parseNucleiTemplateMeta(big, "big.yaml"); err == nil || !strings.Contains(err.Error(), "模板文件过大") {
		t.Fatalf("超限模板必须以「模板文件过大」拒绝，实际: %v", err)
	}
	if _, err := parseNucleiTemplateMeta(link, "link.yaml"); err == nil {
		t.Fatal("符号链接模板必须拒绝（fail-closed）")
	}
	if got, err := parseNucleiTemplateMeta(valid, "valid.yaml"); err != nil || got.ID != "s3nz-valid" {
		t.Fatalf("合法模板应解析成功: %+v %v", got, err)
	}
	parsed, failed, err := collectNucleiTemplates(dir)
	if err != nil || len(parsed) != 1 || failed != 2 {
		t.Fatalf("收集计数不符（应 1 成功 2 failed）: parsed=%d failed=%d err=%v", len(parsed), failed, err)
	}
}
