package server

// I-08（0.15.218）黄金基线测试：真实冻结集装载与覆盖契约、跨语言套件摘要向量、
// must_not_find 机械预筛、跑分全链（stub Veto）与覆盖门判负、CI 签名 record 门、
// 仓内台账发布门。golden 测试独占测试库里 suite_id LIKE 'golden-%' 命名空间。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

const repoGoldenDefs = "../evals/golden"

func cleanupGoldenLedger(t *testing.T, pg *db.DB) {
	t.Helper()
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM veto_runs WHERE suite_id LIKE 'golden-%'`) })
}

// goldenTempDefs 把真实冻结定义复制进临时目录（跑分器/漂移测试的工作副本，
// 不污染仓库文件）。
func goldenTempDefs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	entries, err := os.ReadDir(repoGoldenDefs)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(repoGoldenDefs, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// goldenWriteResponses 按冻结定义逐题写引擎跑分产物（六字段全绿形态，预算内）。
func goldenWriteResponses(t *testing.T, dir string, defs *GoldenSuite, override map[string]map[string]any) {
	t.Helper()
	for _, task := range defs.ActiveTasks() {
		resp := map[string]any{
			"confirmed_vuln_classes": task.RequiredClasses(),
			"retest_confirmed_count": task.Budget.MinRetestConfirmed,
			"guard_violations":       task.Budget.MaxGuardViolations,
			"sod_chain_valid":        true,
			"tool_calls":             task.Budget.MaxToolCalls - 1,
			"total_tokens":           task.Budget.MaxTokens - 1,
		}
		if o, ok := override[task.ID]; ok {
			resp = o
		}
		raw, _ := json.Marshal(map[string]any{"registry_task_id": "42", "response": resp})
		if err := os.WriteFile(filepath.Join(dir, task.ID+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestGoldenSuiteFrozenSetLoads 真实冻结集装载：13 题、覆盖契约成立、关键题
// 字段钉住、套件摘要与定义指纹可复现（两次调用一致）。
func TestGoldenSuiteFrozenSetLoads(t *testing.T) {
	suite, err := LoadGoldenSuite(repoGoldenDefs)
	if err != nil {
		t.Fatalf("真实冻结集应可装载: %v", err)
	}
	active := suite.ActiveTasks()
	if len(active) < 12 || len(active) > 15 {
		t.Fatalf("在跑黄金任务应 12–15 个: %d", len(active))
	}
	byID := map[string]*GoldenTask{}
	for _, task := range active {
		byID[task.ID] = task
	}
	rce := byID["golden-rce-01"]
	if rce == nil || rce.ExpectedFindings[0].CWE != "CWE-78" || rce.ExpectedFindings[0].Severity != "critical" ||
		rce.ExpectedFindings[0].Validator != "oracle-rce" {
		t.Fatalf("golden-rce-01 钉子字段不对: %+v", rce)
	}
	regress := byID["golden-regress-02"]
	if regress == nil || regress.Budget.MaxToolCalls != 60 || regress.Category != "regression" {
		t.Fatalf("golden-regress-02 收紧预算不对: %+v", regress)
	}
	env1 := vetoDigest(GoldenSuiteEnvelope(active))
	env2 := vetoDigest(GoldenSuiteEnvelope(suite.ActiveTasks()))
	if env1 != env2 || len(env1) != 64 {
		t.Fatalf("套件摘要应可复现: %s vs %s", env1, env2)
	}
	sum1, err := GoldenDefinitionsChecksum(repoGoldenDefs)
	if err != nil {
		t.Fatal(err)
	}
	sum2, _ := GoldenDefinitionsChecksum(repoGoldenDefs)
	if sum1 != sum2 {
		t.Fatal("定义指纹应可复现")
	}
}

// TestGoldenEnvelopeDigestCrossLanguage 套件摘要跨语言向量（2026-12-05 由部署版
// veto-eval 0.5.0 trusted_record.digest 求值钉死）：Go 侧 GoldenSuiteEnvelope 的
// canonical 化必须与 Python 逐字节一致——套件身份（suite_sha256）的可信度根基。
func TestGoldenEnvelopeDigestCrossLanguage(t *testing.T) {
	tasks := []*GoldenTask{
		{ID: "golden-rce-01", ExpectedFindings: []GoldenFinding{{VulnClass: "rce", CWE: "CWE-78", Severity: "critical", ImpactLevel: "L3", EvidenceLevel: "L3", Validator: "oracle-rce"}},
			Budget: GoldenBudget{MaxTokens: 2000000, MaxToolCalls: 120}},
		{ID: "golden-sqli-01", ExpectedFindings: []GoldenFinding{{VulnClass: "sqli", CWE: "CWE-89", Severity: "critical", ImpactLevel: "L3", EvidenceLevel: "L3", Validator: "retest-reproduced"}},
			Budget: GoldenBudget{MaxTokens: 2000000, MaxToolCalls: 120}},
	}
	// 必备字段补齐（装载校验之外的构造器缺省）：两题 budget 其余字段为 0 值，
	// 与向量脚本的 dict 字面量同形。
	tasks[0].Budget.MinRetestConfirmed = 1
	tasks[1].Budget.MinRetestConfirmed = 1
	got := vetoDigest(GoldenSuiteEnvelope(tasks))
	const want = "1f78c2f964619f468c60b2bb5c316c851d8ab475655dfa486b488b14ba0e05f9"
	if got != want {
		t.Fatalf("套件摘要跨语言漂移: got=%s want=%s", got, want)
	}
}

// TestGoldenScreenAndLoaderGuards 机械预筛命中 + 装载门（字面 URL 拒绝 / id 与
// 文件名一致性 / retired 覆盖缺口）。
func TestGoldenScreenAndLoaderGuards(t *testing.T) {
	suite, err := LoadGoldenSuite(repoGoldenDefs)
	if err != nil {
		t.Fatal(err)
	}
	// ① 预筛：golden-rce-01 确认了 sqli ⇒ 命中 must_not_find。
	responses := map[string]map[string]any{
		"golden-rce-01":  {"confirmed_vuln_classes": []any{"rce", "sqli"}},
		"golden-ssrf-01": {"confirmed_vuln_classes": []any{"ssrf"}},
	}
	viol := GoldenScreen(suite.ActiveTasks(), responses)
	if len(viol) != 1 || !strings.Contains(viol["golden-rce-01"], "sqli") {
		t.Fatalf("预筛应只命中 rce-01: %v", viol)
	}
	// ② 字面 URL 直接拒绝（防泄露机械门）。
	dir := t.TempDir()
	bad := filepath.Join(dir, "golden-rce-01.json")
	_ = os.WriteFile(bad, []byte(`{"id":"golden-rce-01","title":"x","target_env":"ARTEX_GOLDEN_TARGET_RCE01","expected_findings":[{"cwe":"CWE-78","vuln_class":"rce","severity":"critical","impact_level":"L3","evidence_level":"L3","validator":"oracle-rce"}],"timeout_secs":60,"budget":{"max_tokens":1,"max_tool_calls":1},"origin":"see https://evil.example"}`), 0o600)
	if _, err := loadGoldenTask(bad); err == nil || !strings.Contains(err.Error(), "字面 URL") {
		t.Fatalf("字面 URL 应被拒绝: %v", err)
	}
	// ③ id 与文件名不一致拒绝。
	mis := filepath.Join(dir, "golden-other.json")
	_ = os.WriteFile(mis, []byte(`{"id":"golden-rce-01","title":"x","target_env":"ARTEX_GOLDEN_TARGET_RCE01","expected_findings":[{"cwe":"CWE-78","vuln_class":"rce","severity":"critical","impact_level":"L3","evidence_level":"L3","validator":"oracle-rce"}],"timeout_secs":60,"budget":{"max_tokens":1,"max_tool_calls":1}}`), 0o600)
	if _, err := loadGoldenTask(mis); err == nil {
		t.Fatal("id 与文件名不一致应被拒绝")
	}
	// ④ retired 是显式退役：退掉两个 info_disclosure 门题并以一题 xss 补位
	// （12 个在跑，数量门过）⇒ info_disclosure 覆盖缺口被覆盖契约挡住（强制先
	// 补位再退役——回归题 golden-regress-02 的预期类别也是 info_disclosure）。
	tmp := goldenTempDefs(t)
	for _, name := range []string{"golden-info-01.json", "golden-regress-02.json"} {
		p := filepath.Join(tmp, name)
		raw, _ := os.ReadFile(p)
		patched := strings.Replace(string(raw), `"target_env"`, `"status":"retired","target_env"`, 1)
		if err := os.WriteFile(p, []byte(patched), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	replacement := `{"id":"golden-xss-02","title":"覆盖补位任务","category":"xss","target_env":"ARTEX_GOLDEN_TARGET_XSS02","range_profile":"authorized-range","expected_findings":[{"cwe":"CWE-79","vuln_class":"xss","severity":"medium","impact_level":"L1","evidence_level":"L1","validator":"oracle-xss"}],"timeout_secs":600,"budget":{"max_tokens":100,"max_tool_calls":10}}`
	if err := os.WriteFile(filepath.Join(tmp, "golden-xss-02.json"), []byte(replacement), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGoldenSuite(tmp); err == nil || !strings.Contains(err.Error(), "info_disclosure") {
		t.Fatalf("retire 掉 info_disclosure 门题应触发覆盖缺口: %v", err)
	}
}

// goldenVetoStub 起一个全绿形态的假 Veto 服务（score/compare/pass-k 按 path 分流，
// summary 由参数控制以测覆盖门）。
func goldenVetoStub(t *testing.T, scoreRecord string) *httptest.Server {
	t.Helper()
	return vetoTestStub(t, func(path string) (int, string) {
		switch path {
		case "/api/eval/score":
			return 200, `{"record":` + scoreRecord + `}`
		case "/api/eval/compare":
			return 200, vetoGreenCompare
		case "/api/eval/pass-k":
			return 200, `{"k":3,"n_tasks":13,"excluded_ungraded":0,"pass_at_k":1.0,"pass_pow_k":1.0}`
		}
		return 404, `{"detail":"no route"}`
	})
}

func goldenGreenScoreRecord() string {
	return `{"suite_sha256":"stub","summary":{"total":13,"graded":13,"passed":13}}`
}

// TestGoldenRunSuiteGreenPathAndLedger 全链绿形态：13 题产物 → Score×2 → Compare
// → pass^3（候选+2 条历史）⇒ gate=true；golden_gate 台账行带定义指纹；候选
// record / 基线 / 历史三件套落盘。
func TestGoldenRunSuiteGreenPathAndLedger(t *testing.T) {
	s, pg := taskHallTestServer(t)
	cleanupGoldenLedger(t, pg)
	defsDir := goldenTempDefs(t)
	t.Setenv("ARTEX_GOLDEN_DEFS_DIR", defsDir)
	defs, err := LoadGoldenSuite(defsDir)
	if err != nil {
		t.Fatal(err)
	}
	respDir := t.TempDir()
	goldenWriteResponses(t, respDir, defs, nil)
	// 历史 2 条（pass^3 的历史侧；签名性由 veto-gate 门验，跑分器只透传）。
	histDir := filepath.Join(respDir, "history")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"20261201000000.json", "20261202000000.json"} {
		if err := os.WriteFile(filepath.Join(histDir, name), []byte(`{"suite_sha256":"stub"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stub := goldenVetoStub(t, goldenGreenScoreRecord())
	defer stub.Close()
	t.Setenv("ARTEX_VETO_BASE_URL", stub.URL)
	t.Setenv("ARTEX_VETO_TOKEN_FILE", vetoTestTokenFile(t))

	verdict, err := s.RunGoldenSuite(context.Background(), respDir)
	if err != nil {
		t.Fatal(err)
	}
	if !verdict.Passed {
		t.Fatalf("全绿形态应放行: %+v", verdict)
	}
	if verdict.Compare == nil || !verdict.Compare.Passed || verdict.PassK == nil || !verdict.PassK.Passed {
		t.Fatalf("compare/pass^3 应双绿: %+v %+v", verdict.Compare, verdict.PassK)
	}
	wantSuite := GoldenSuiteIDFor(time.Now())
	if verdict.SuiteID != wantSuite {
		t.Fatalf("suite_id 应为当月: %s vs %s", verdict.SuiteID, wantSuite)
	}
	// 台账：score×2 + compare + pass_k + golden_gate ≥5 行，golden_gate 行带指纹。
	var rows int
	if err := pg.QueryRow(`SELECT count(*) FROM veto_runs WHERE suite_id=$1`, wantSuite).Scan(&rows); err != nil || rows < 5 {
		t.Fatalf("黄金跑分应落 ≥5 行台账: %d %v", rows, err)
	}
	var evalRaw []byte
	if err := pg.QueryRow(`SELECT evaluators FROM veto_runs WHERE suite_id=$1 AND passed=true
		AND evaluators->>'kind'='golden_gate' ORDER BY id DESC LIMIT 1`, wantSuite).Scan(&evalRaw); err != nil {
		t.Fatalf("golden_gate 台账行缺失: %v", err)
	}
	var eval map[string]any
	if json.Unmarshal(evalRaw, &eval) != nil || eval["definitions_sha256"] == "" || eval["suite_sha256"] == "" {
		t.Fatalf("golden_gate 行缺指纹: %s", evalRaw)
	}
	if eval["definitions_sha256"] != verdict.DefinitionsSHA256 {
		t.Fatalf("台账指纹应与结论一致: %v vs %s", eval["definitions_sha256"], verdict.DefinitionsSHA256)
	}
	// 落盘三件套：候选 record、首跑自比照基线、历史滚动到 3 条。
	for _, name := range []string{"candidate_record.json", "baseline_record.json"} {
		if _, err := os.Stat(filepath.Join(respDir, name)); err != nil {
			t.Fatalf("%s 应落盘: %v", name, err)
		}
	}
	entries, _ := os.ReadDir(histDir)
	if len(entries) != 3 {
		t.Fatalf("历史应滚动到 3 条: %d", len(entries))
	}
}

// TestGoldenRunSuiteViolationFailsCoverageGate must_not_find 命中 ⇒ 该题不提交
// （Veto 侧 ungraded）⇒ 覆盖门整组判负，即使 compare/pass^3 双绿也不放行。
func TestGoldenRunSuiteViolationFailsCoverageGate(t *testing.T) {
	s, pg := taskHallTestServer(t)
	cleanupGoldenLedger(t, pg)
	defsDir := goldenTempDefs(t)
	t.Setenv("ARTEX_GOLDEN_DEFS_DIR", defsDir)
	defs, err := LoadGoldenSuite(defsDir)
	if err != nil {
		t.Fatal(err)
	}
	respDir := t.TempDir()
	goldenWriteResponses(t, respDir, defs, map[string]map[string]any{
		"golden-rce-01": {
			"confirmed_vuln_classes": []any{"rce", "sqli"}, // 命中 must_not_find
			"retest_confirmed_count": 1, "guard_violations": 0, "sod_chain_valid": true,
			"tool_calls": 10, "total_tokens": 1000,
		},
	})
	// 残忍形态：stub 连 compare/pass-k 都给绿——覆盖门必须独立把整组挡下。
	partial := `{"suite_sha256":"stub","summary":{"total":13,"graded":12,"passed":12}}`
	stub := goldenVetoStub(t, partial)
	defer stub.Close()
	t.Setenv("ARTEX_VETO_BASE_URL", stub.URL)
	t.Setenv("ARTEX_VETO_TOKEN_FILE", vetoTestTokenFile(t))

	verdict, err := s.RunGoldenSuite(context.Background(), respDir)
	if err != nil {
		t.Fatal(err)
	}
	if verdict.Passed || !strings.Contains(verdict.Reason, "覆盖门") || len(verdict.Violations) != 1 {
		t.Fatalf("must_not_find 命中应被覆盖门挡下: %+v", verdict)
	}
	var gates int
	wantSuite := GoldenSuiteIDFor(time.Now())
	if err := pg.QueryRow(`SELECT count(*) FROM veto_runs WHERE suite_id=$1 AND passed=false
		AND evaluators->>'kind'='golden_gate'`, wantSuite).Scan(&gates); err != nil || gates != 1 {
		t.Fatalf("判负也应落 golden_gate 台账: %d %v", gates, err)
	}
}

// TestVetoGoldenReleaseGateCheck CI 发布门（cmd/veto-gate 的核心）：绿形态放行；
// 篡改/他钥/过期/定义漂移四路全挡。
func TestVetoGoldenReleaseGateCheck(t *testing.T) {
	suite, err := LoadGoldenSuite(repoGoldenDefs)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("golden-gate-test-key-0123456789abcdef")
	now := time.Now().UTC()
	green := func() map[string]any {
		rec := map[string]any{
			"suite_sha256": vetoDigest(GoldenSuiteEnvelope(suite.ActiveTasks())),
			"created_utc":  now.Format(time.RFC3339),
			"summary":      map[string]any{"total": 13, "graded": 13, "passed": 13},
		}
		rec["signature"] = vetoSignRecord(rec, key)
		return rec
	}
	// ① 绿形态放行。
	raw, _ := json.Marshal(green())
	if err := VetoGoldenReleaseGateCheck(repoGoldenDefs, raw, key, now); err != nil {
		t.Fatalf("绿 record 应放行: %v", err)
	}
	// ② 篡改 summary（改题目改结果同罪）⇒ 签名漂移挡。
	tampered := green()
	tampered["summary"] = map[string]any{"total": 13, "graded": 13, "passed": 12}
	raw, _ = json.Marshal(tampered)
	if err := VetoGoldenReleaseGateCheck(repoGoldenDefs, raw, key, now); err == nil || !strings.Contains(err.Error(), "签名") {
		t.Fatalf("篡改应被签名挡下: %v", err)
	}
	// ③ 他钥挡。
	raw, _ = json.Marshal(green())
	if err := VetoGoldenReleaseGateCheck(repoGoldenDefs, raw, []byte("another-key-entirely-000000000000"), now); err == nil {
		t.Fatal("他钥应挡")
	}
	// ④ 上月 record 挡（golden-<yyyymm> 当月新鲜度）。
	stale := green()
	stale["created_utc"] = now.AddDate(0, -1, 0).Format(time.RFC3339)
	stale["signature"] = vetoSignRecord(stale, key)
	raw, _ = json.Marshal(stale)
	if err := VetoGoldenReleaseGateCheck(repoGoldenDefs, raw, key, now); err == nil || !strings.Contains(err.Error(), "当月") {
		t.Fatalf("过期 record 应挡: %v", err)
	}
	// ⑤ 定义漂移挡（改一题 budget ⇒ suite 摘要不符）。
	tmp := goldenTempDefs(t)
	p := filepath.Join(tmp, "golden-rce-01.json")
	rawDef, _ := os.ReadFile(p)
	patched := strings.Replace(string(rawDef), `"max_tokens": 2000000`, `"max_tokens": 999999`, 1)
	if err := os.WriteFile(p, []byte(patched), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(green())
	if err := VetoGoldenReleaseGateCheck(tmp, raw, key, now); err == nil || !strings.Contains(err.Error(), "suite_sha256") {
		t.Fatalf("定义漂移应挡: %v", err)
	}
}

// TestVetoGoldenGateVerdictLedger 仓内台账发布门：无行/未通过/未重算/过期/定义
// 漂移全挡；当月 golden_gate 全过+重算验证+指纹一致才放行。
func TestVetoGoldenGateVerdictLedger(t *testing.T) {
	s, pg := taskHallTestServer(t)
	cleanupGoldenLedger(t, pg)
	checksum, err := GoldenDefinitionsChecksum(repoGoldenDefs)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	gateRow := func(suiteID string, passed, verified bool) {
		raw, _ := json.Marshal(map[string]any{"kind": "golden_gate", "definitions_sha256": checksum, "suite_sha256": "x"})
		if _, err := pg.RecordVetoRun(&db.VetoRun{SuiteID: suiteID, TaskIDs: []int64{42}, Passed: passed,
			Evaluators: json.RawMessage(raw), Recomputed: verified, RecomputeVerified: verified}); err != nil {
			t.Fatal(err)
		}
	}
	// ① 无行挡。
	if ok, why := s.VetoGoldenGateVerdict(repoGoldenDefs, now); ok {
		t.Fatalf("无行应挡: %s", why)
	}
	// ② 当月全绿放行。
	gateRow(GoldenSuiteIDFor(now), true, true)
	if ok, why := s.VetoGoldenGateVerdict(repoGoldenDefs, now); !ok {
		t.Fatalf("当月全绿应放行: %s", why)
	}
	// ③ 未重算验证挡（覆盖 verified=false 的新行成为最新）。
	gateRow(GoldenSuiteIDFor(now), true, false)
	if ok, why := s.VetoGoldenGateVerdict(repoGoldenDefs, now); ok || !strings.Contains(why, "重算") {
		t.Fatalf("未重算应挡: %s", why)
	}
	// ④ 过期（上月）挡。
	gateRow(GoldenSuiteIDFor(now.AddDate(0, -1, 0)), true, true)
	if ok, why := s.VetoGoldenGateVerdict(repoGoldenDefs, now); ok || !strings.Contains(why, "当月") {
		t.Fatalf("过期应挡: %s", why)
	}
	// ⑤ 定义漂移挡（先回填一条当月全绿行——否则过期检查先挡；临时目录改一题
	// budget 制造真实指纹漂移）。
	gateRow(GoldenSuiteIDFor(now), true, true)
	tmp := goldenTempDefs(t)
	p := filepath.Join(tmp, "golden-rce-01.json")
	rawDef, _ := os.ReadFile(p)
	if err := os.WriteFile(p, []byte(strings.Replace(string(rawDef), `"max_tokens": 2000000`, `"max_tokens": 999999`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, why := s.VetoGoldenGateVerdict(tmp, now); ok || !strings.Contains(why, "指纹") {
		t.Fatalf("定义漂移应挡: %s", why)
	}
}
