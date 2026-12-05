package server

// I-06（0.15.216）Veto 客户端测试：fail-closed 矩阵（卡面：不可用/超时/不可
// 解析 ⇒ Passed=false，不存在「跳过评估」路径）、结论落账（veto_runs + 审计
// 链）、pass^k 解析、知识晋级门接线（amberVetoVerifiedFn ← promo:<scope>）、
// 发布门判定、人工 REST 面。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// vetoTestTokenFile 写一个夹具 token 文件（客户端约定：token 走文件不走环境）。
func vetoTestTokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "veto_token")
	if err := os.WriteFile(p, []byte("veto-fixture-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// vetoTestStub 起一个按脚本出牌的假 Veto 服务（compare/pass-k 共用入口，按
// path 分流；handler 返回 script() 的产物）。
func vetoTestStub(t *testing.T, script func(path string) (int, string)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, body := script(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
}

// vetoGreenCompare 是 non_inferior 全过形态的 compare 响应（契约字段按
// veto-eval 0.5.0 eval_core._contract/_finish 投影）。
const vetoGreenCompare = `{
  "decision": "non_inferior", "reason": "ok",
  "release_eligible": true, "recompute_verified": true,
  "recompute_checked": {"baseline": true, "candidate": true},
  "n_pairs": 2, "delta_candidate_minus_baseline": 0.5,
  "interval": [0.5, 0.5], "method": "paired_exact (small-sample regression-count gate; p_regress informational)",
  "limitations": ["paired_exact: n_01=1, n_10=0, max_allowed_regressions=0, p_regress=0.5000"]
}`

// newVetoTestClient 装一个指向 stub 的客户端（带落账 pg）。
func newVetoTestClient(stubURL, tokenFile string, pg *db.DB) *VetoClient {
	return &VetoClient{
		BaseURL:   stubURL,
		TokenFile: tokenFile,
		HTTP:      &http.Client{Timeout: 3 * time.Second},
		pg:        pg,
	}
}

// TestVetoClientFailClosedMatrix 卡面故障语义：未配置 / 不可达 / 非 200 /
// 不可解析 / 缺 decision / 超时 ⇒ 一律 (Passed=false, err)。
func TestVetoClientFailClosedMatrix(t *testing.T) {
	pg := newVetoOnlyPG(t)
	token := vetoTestTokenFile(t)
	in := &VetoCompareInput{
		SuiteID: "ut-veto-fc", TaskIDs: []int64{1},
		BaselineRecord:  json.RawMessage(`{"results":{}}`),
		CandidateRecord: json.RawMessage(`{"results":{}}`),
	}
	// ① 未配置（token 文件缺失）。
	c := newVetoTestClient("http://127.0.0.1:1", "", pg)
	res, err := c.Compare(context.Background(), in)
	if err == nil || res == nil || res.Passed {
		t.Fatalf("未配置应 fail-closed: res=%v err=%v", res, err)
	}
	// ② 不可达（无监听端口）。
	c = newVetoTestClient("http://127.0.0.1:1", token, pg)
	if res, err = c.Compare(context.Background(), in); err == nil || res.Passed {
		t.Fatalf("不可达应 fail-closed: res=%v err=%v", res, err)
	}
	// ③ HTTP 500。
	stub := vetoTestStub(t, func(string) (int, string) { return 500, `{"detail":"boom"}` })
	defer stub.Close()
	c = newVetoTestClient(stub.URL, token, pg)
	if res, err = c.Compare(context.Background(), in); err == nil || res.Passed {
		t.Fatalf("500 应 fail-closed: res=%v err=%v", res, err)
	}
	// ④ 不可解析（200 + 非 JSON）。
	stub2 := vetoTestStub(t, func(string) (int, string) { return 200, `<html>not json</html>` })
	defer stub2.Close()
	c = newVetoTestClient(stub2.URL, token, pg)
	if res, err = c.Compare(context.Background(), in); err == nil || res.Passed {
		t.Fatalf("不可解析应 fail-closed: res=%v err=%v", res, err)
	}
	// ⑤ 200 JSON 但缺 decision（数据面不完整）。
	stub3 := vetoTestStub(t, func(string) (int, string) { return 200, `{"release_eligible":true}` })
	defer stub3.Close()
	c = newVetoTestClient(stub3.URL, token, pg)
	if res, err = c.Compare(context.Background(), in); err == nil || res.Passed {
		t.Fatalf("缺 decision 应 fail-closed: res=%v err=%v", res, err)
	}
	// ⑥ 超时（服务睡 200ms，客户端 30ms）。
	stub4 := vetoTestStub(t, func(string) (int, string) {
		time.Sleep(200 * time.Millisecond)
		return 200, vetoGreenCompare
	})
	defer stub4.Close()
	c = newVetoTestClient(stub4.URL, token, pg)
	c.HTTP.Timeout = 30 * time.Millisecond
	if res, err = c.Compare(context.Background(), in); err == nil || res.Passed {
		t.Fatalf("超时应 fail-closed: res=%v err=%v", res, err)
	}
	// 输入缺 record 同罪。
	c = newVetoTestClient(stub.URL, token, pg)
	if _, err = c.Compare(context.Background(), &VetoCompareInput{SuiteID: "ut-veto-fc"}); err == nil {
		t.Fatal("缺 record 输入应 fail-closed")
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'ut-veto-fc%'`) })
}

// newVetoOnlyPG 拿一个测试库连接（不起新 Server——本组用例只需要 pg）。
func newVetoOnlyPG(t *testing.T) *db.DB {
	t.Helper()
	s, pg := taskHallTestServer(t)
	_ = s
	return pg
}

// TestVetoClientGreenPathAndLedger 全过形态：Passed=true、配对计数解析、
// veto_runs 落 passed=true/recompute_verified=true、审计链有 veto_eval 行。
func TestVetoClientGreenPathAndLedger(t *testing.T) {
	_, pg := taskHallTestServer(t)
	stub := vetoTestStub(t, func(path string) (int, string) {
		if path == "/api/eval/compare" {
			return 200, vetoGreenCompare
		}
		return 404, `{}`
	})
	defer stub.Close()
	c := newVetoTestClient(stub.URL, vetoTestTokenFile(t), pg)
	res, err := c.Compare(context.Background(), &VetoCompareInput{
		SuiteID: "ut-veto-green", TaskIDs: []int64{7, 9},
		BaselineRecord: json.RawMessage(`{}`), CandidateRecord: json.RawMessage(`{}`),
	})
	if err != nil || !res.Passed {
		t.Fatalf("green 路径应通过: res=%+v err=%v", res, err)
	}
	if !res.PairedExactWin || !res.RecomputeVerified || !res.Recomputed {
		t.Fatalf("结论字段不对: %+v", res)
	}
	if res.N01 != 1 || res.N10 != 0 {
		t.Fatalf("配对计数应从 limitations 解析: n01=%d n10=%d", res.N01, res.N10)
	}
	var passed, verified bool
	var taskCount int
	if err := pg.QueryRow(`SELECT passed, recompute_verified, cardinality(task_ids)
		FROM veto_runs WHERE suite_id='ut-veto-green'`).Scan(&passed, &verified, &taskCount); err != nil {
		t.Fatalf("veto_runs 应有行: %v", err)
	}
	if !passed || !verified || taskCount != 2 {
		t.Fatalf("台账行不对: passed=%v verified=%v tasks=%d", passed, verified, taskCount)
	}
	var audits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events
		WHERE tool_name='veto_eval' AND actor='veto' AND payload::text LIKE '%ut-veto-green%'`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits < 1 {
		t.Fatal("评估应落审计链")
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'ut-veto-%'`) })
}

// TestVetoClientRegressionNotEligible regression 是真实结论（无 error）但
// Passed=false 且落账 passed=false——「结论诚实」与「不放行」并存。
func TestVetoClientRegressionNotEligible(t *testing.T) {
	_, pg := taskHallTestServer(t)
	stub := vetoTestStub(t, func(string) (int, string) {
		return 200, `{"decision":"regression","reason":"interval_confirms_regression",
			"release_eligible":false,"recompute_verified":true,
			"recompute_checked":{"baseline":true,"candidate":true},"method":"two-sided Hoeffding bound",
			"interval":[-0.6,-0.2],"n_pairs":5}`
	})
	defer stub.Close()
	c := newVetoTestClient(stub.URL, vetoTestTokenFile(t), pg)
	res, err := c.Compare(context.Background(), &VetoCompareInput{
		SuiteID:        "ut-veto-reg",
		BaselineRecord: json.RawMessage(`{}`), CandidateRecord: json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("regression 是合法结论不是故障: %v", err)
	}
	if res.Passed || res.PairedExactWin {
		t.Fatalf("regression 应 Passed=false 且非 paired_exact win: %+v", res)
	}
	if res.HoeffdingBound <= 0 {
		t.Fatalf("Hoeffding 档应给出界半径: %v", res.HoeffdingBound)
	}
	var passed bool
	if err := pg.QueryRow(`SELECT passed FROM veto_runs WHERE suite_id='ut-veto-reg'`).Scan(&passed); err != nil || passed {
		t.Fatalf("regression 台账应 passed=false: %v %v", passed, err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id='ut-veto-reg'`) })
}

// TestVetoClientPassK pass^k 解析：pass_pow_k==1 ⇒ Passed；全排除（null）⇒
// fail-closed。
func TestVetoClientPassK(t *testing.T) {
	_, pg := taskHallTestServer(t)
	stub := vetoTestStub(t, func(path string) (int, string) {
		if path == "/api/eval/pass-k" {
			return 200, `{"k":3,"n_tasks":2,"excluded_ungraded":0,"pass_at_k":1.0,"pass_pow_k":1.0}`
		}
		return 404, `{}`
	})
	defer stub.Close()
	c := newVetoTestClient(stub.URL, vetoTestTokenFile(t), pg)
	out, err := c.PassK(context.Background(), &VetoPassKInput{
		SuiteID: "ut-veto-passk", Records: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`), json.RawMessage(`{}`)},
	})
	if err != nil || !out.Passed || out.K != 3 || out.PassPowK == nil || *out.PassPowK != 1.0 {
		t.Fatalf("pass^k 全过应通过: %+v err=%v", out, err)
	}
	var passed bool
	if err := pg.QueryRow(`SELECT passed FROM veto_runs WHERE suite_id='ut-veto-passk'`).Scan(&passed); err != nil || !passed {
		t.Fatalf("pass_k 台账应 passed=true: %v %v", passed, err)
	}
	// 全排除：pass_at_k=null ⇒ Passed=false（fail-closed，不给含糊结论）。
	stub2 := vetoTestStub(t, func(path string) (int, string) {
		return 200, `{"k":2,"n_tasks":0,"excluded_ungraded":3,"pass_at_k":null,"pass_pow_k":null}`
	})
	defer stub2.Close()
	c = newVetoTestClient(stub2.URL, vetoTestTokenFile(t), pg)
	if out, err = c.PassK(context.Background(), &VetoPassKInput{
		SuiteID: "ut-veto-passk2", Records: []json.RawMessage{json.RawMessage(`{}`), json.RawMessage(`{}`)},
	}); err != nil || out.Passed {
		t.Fatalf("无合格任务应 fail-closed: %+v err=%v", out, err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'ut-veto-passk%'`) })
}

// TestVetoPromoScopeWiring 知识晋级门端到端（接入点 b）：promo:<scope> 评估
// 记录 → amberVetoVerifiedFn（I-05 槽位，包级装配 vetoVerifiedForScope）→
// generalize 晋升判定。最近一次评估说了算；他 scope 不串。
func TestVetoPromoScopeWiring(t *testing.T) {
	_, pg := taskHallTestServer(t)
	scope := fmt.Sprintf("reartex:generalize:ut-%d", time.Now().UnixNano())
	if amberVetoVerifiedFn == nil {
		t.Fatal("I-06 应已包级装配 amberVetoVerifiedFn（wired）")
	}
	if amberVetoVerified(pg, scope) {
		t.Fatal("无评估记录不得 verified（不虚构）")
	}
	if _, err := pg.RecordVetoRun(&db.VetoRun{
		SuiteID: db.VetoPromoSuitePrefix + scope, TaskIDs: []int64{1},
		Passed: true, Evaluators: json.RawMessage(`{}`), RecomputeVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	if !amberVetoVerified(pg, scope) {
		t.Fatal("passed+recompute_verified 应 verified=true")
	}
	// 最近一次说了算：新一次评估 failed ⇒ verified 翻假。
	if _, err := pg.RecordVetoRun(&db.VetoRun{
		SuiteID: db.VetoPromoSuitePrefix + scope, TaskIDs: []int64{1},
		Passed: false, Evaluators: json.RawMessage(`{}`), RecomputeVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	if amberVetoVerified(pg, scope) {
		t.Fatal("最近一次 failed 应 verified=false（不是历史最优）")
	}
	// 他 scope 不串（同套件不同 scope 前缀）。
	if amberVetoVerified(pg, scope+"-other") {
		t.Fatal("不同 scope 的台账不得串门")
	}
	// 只 passed 但未重算验证 = 不 verified（全量重算门是必要条件）。
	scope2 := scope + "-norecompute"
	if _, err := pg.RecordVetoRun(&db.VetoRun{
		SuiteID: db.VetoPromoSuitePrefix + scope2, Passed: true, Evaluators: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if amberVetoVerified(pg, scope2) {
		t.Fatal("recompute_verified=false 不得 verified")
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'promo:reartex:generalize:ut-%'`) })
}

// TestVetoReleaseGateVerdict 发布门判定（接入点 c）：无记录=挡、未重算验证=挡、
// 不通过=挡、全过=放行。
func TestVetoReleaseGateVerdict(t *testing.T) {
	_, pg := taskHallTestServer(t)
	suite := fmt.Sprintf("ut-golden-%d", time.Now().UnixNano())
	if allowed, _ := VetoReleaseGateVerdict(pg, suite); allowed {
		t.Fatal("无评估记录必须挡（fail-closed）")
	}
	if allowed, _ := VetoReleaseGateVerdict(pg, ""); allowed {
		t.Fatal("空 suite_id 必须挡")
	}
	rec := func(passed, verified bool) {
		if _, err := pg.RecordVetoRun(&db.VetoRun{
			SuiteID: suite, Passed: passed, Evaluators: json.RawMessage(`{}`), RecomputeVerified: verified,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rec(true, false)
	if allowed, reason := VetoReleaseGateVerdict(pg, suite); allowed || !strings.Contains(reason, "重算") {
		t.Fatalf("未重算验证必须挡: allowed=%v reason=%s", allowed, reason)
	}
	rec(false, true)
	if allowed, reason := VetoReleaseGateVerdict(pg, suite); allowed || !strings.Contains(reason, "不通过") {
		t.Fatalf("评估不通过必须挡: allowed=%v reason=%s", allowed, reason)
	}
	rec(true, true)
	if allowed, reason := VetoReleaseGateVerdict(pg, suite); !allowed {
		t.Fatalf("全过应放行: reason=%s", reason)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'ut-golden-%'`) })
}

// TestVetoLiveDeployedProbe 部署版 Veto 服务探针（可选）：配置了
// ARTEX_VETO_BASE_URL + ARTEX_VETO_TOKEN_FILE 时，走真实服务的
// score→score→compare（require_recompute=true）全链——非 2026 优雅降级，
// 未配置即跳过（契约矩阵已由 httptest 用例覆盖）。2026-12-05 实测
// loopback:8001（veto-eval 0.5.0，VETO_PORT 默认端口）：non_inferior +
// release_eligible + recompute_verified + signature_verified 全过。
func TestVetoLiveDeployedProbe(t *testing.T) {
	base := os.Getenv("ARTEX_VETO_BASE_URL")
	tokenFile := os.Getenv("ARTEX_VETO_TOKEN_FILE")
	if base == "" || tokenFile == "" {
		t.Skipf("未配置 ARTEX_VETO_BASE_URL/ARTEX_VETO_TOKEN_FILE——跳过部署版服务探针")
	}
	_, pg := taskHallTestServer(t)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'ut-veto-live%'`) })
	c := newVetoTestClient(base, tokenFile, pg)
	// REST 形态：suite 是 dict 信封（ScoreReq.suite: dict），tasks 在信封内是
	// 数组（evaluate 的 _unique 只收列表形态，任务 id 在各任务的 "id" 字段）。
	suite := map[string]any{
		"tasks": []any{
			map[string]any{"id": "t-1", "kind": "exact_text", "prompt": "基线任务一：输出 yes", "expected": "yes"},
			map[string]any{"id": "t-2", "kind": "exact_text", "prompt": "基线任务二：输出 no", "expected": "no"},
		},
	}
	responses := []any{
		map[string]any{"id": "t-1", "response": "yes"},
		map[string]any{"id": "t-2", "response": "no"},
	}
	identity := map[string]any{"model": "reartex-worker-probe", "harness": "reartex",
		"stack": map[string]any{"harness": "reartex"}}
	ctx := context.Background()
	baseRec, err := c.Score(ctx, "ut-veto-live", []int64{0}, suite, responses, identity)
	if err != nil {
		t.Fatalf("live score 失败: %v", err)
	}
	candRec, err := c.Score(ctx, "ut-veto-live", []int64{0}, suite, responses, identity)
	if err != nil {
		t.Fatalf("live score 失败: %v", err)
	}
	suiteJSON, _ := json.Marshal(suite)
	respJSON, _ := json.Marshal(responses)
	res, err := c.Compare(ctx, &VetoCompareInput{
		SuiteID: "ut-veto-live", TaskIDs: []int64{0},
		BaselineRecord: baseRec, CandidateRecord: candRec,
		Suite: suiteJSON, BaselineResponses: respJSON, CandidateResponses: respJSON,
	})
	if err != nil {
		t.Fatalf("live compare 失败: %v", err)
	}
	if !res.Passed || res.Decision != "non_inferior" || !res.RecomputeVerified {
		t.Fatalf("live compare 应 non_inferior 全过: %+v", res)
	}
	if res.N01 != 0 || res.N10 != 0 {
		t.Fatalf("live 配对计数应 0/0: n01=%d n10=%d", res.N01, res.N10)
	}
	var rows int
	if err := pg.QueryRow(`SELECT count(*) FROM veto_runs WHERE suite_id='ut-veto-live'`).Scan(&rows); err != nil || rows < 3 {
		t.Fatalf("live 探针应落 3 行台账: %d %v", rows, err)
	}
}

// TestVetoAPIRoutes 人工评估面：POST /api/veto/eval（JWT）走完整 Handler 栈、
// veto 不可达 ⇒ 502 带 fail-closed 结论；GET runs/release-gate 可读。
func TestVetoAPIRoutes(t *testing.T) {
	s, pg := taskHallTestServer(t)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	suite := fmt.Sprintf("ut-veto-api-%d", time.Now().UnixNano())
	// veto 服务不可达（未配 token 文件 ⇒ 客户端未配置）⇒ 502，结论 Passed=false。
	body := fmt.Sprintf(`{"suite_id":"%s","task_ids":[1],"baseline":{},"candidate":{}}`, suite)
	req := httptest.NewRequest("POST", "/api/veto/eval", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 502 {
		t.Fatalf("veto 不可用应 502 fail-closed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Result *VetoResult `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Result == nil || out.Result.Passed {
		t.Fatalf("502 体应带 Passed=false 结论: %+v", out.Result)
	}
	// 台账（落了 failed 行）。
	req = httptest.NewRequest("GET", "/api/veto/runs?suite_id="+suite, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), suite) {
		t.Fatalf("runs 应列出 fail-closed 行: %d %s", rec.Code, rec.Body.String())
	}
	// 发布门：该套件无通过记录 ⇒ 412。
	req = httptest.NewRequest("GET", "/api/veto/release-gate?suite_id="+suite, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 412 {
		t.Fatalf("无通过记录发布门应 412: %d %s", rec.Code, rec.Body.String())
	}
	// 落一条全过记录 ⇒ 412 翻 200（最近一次说了算）。
	if _, err := pg.RecordVetoRun(&db.VetoRun{
		SuiteID: suite, Passed: true, Evaluators: json.RawMessage(`{}`), RecomputeVerified: true,
	}); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("GET", "/api/veto/release-gate?suite_id="+suite, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("全过记录后发布门应放行: %d %s", rec.Code, rec.Body.String())
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'ut-veto-api-%'`) })
}
