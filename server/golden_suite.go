package server

// I-08（0.15.218）Veto 黄金评估任务基线——跑分器与发布门（薄编排，不实现评估
// 逻辑：评分/签名/统计全部在 veto-eval 服务侧，本文件只做四件事）：
//
//  1. LoadGoldenSuite：装载并校验 evals/golden/ 冻结定义（只读；目标地址只允许
//     target_env 间接引用，出现字面 URL 直接拒绝——防泄露机械门）；
//  2. GoldenSuiteEnvelope：把冻结定义规范化为 veto-eval reartex_pentest_v1 套件
//     信封（canonical JSON 摘要即套件身份——改题即摘要漂移，旧 record 全部失效，
//     「改题目来让评估通过」机制上不成立）；
//  3. RunGoldenSuite：对真实引擎跑分产出的 responses 做机械预筛（must_not_find
//     防误报）→ Score 出证 → Compare（paired_exact，require_recompute）→ pass^3
//     （连续 3 次全过）→ 结论写 veto_runs（suite_id=golden-<yyyymm>）；
//  4. VetoGoldenGateVerdict / VetoGoldenReleaseGateCheck：发布门两道读面（仓内
//     台账门 + CI 签名 record 门），都 fail-closed——没跑过/过期/未重算验证/定义
//     已改一律挡。
//
// pass^3 的 k=3 与「同一套件连续 3 次全过」口径来自卡面（黄金任务连续 3 次通过
// 才算通过）；任务执行本身走正常 engine 闭环（不走捷径），本层消费的是执行产物。

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// goldenSuitePrefix 是黄金套件 suite_id 前缀（完整 id = golden-<yyyymm>）。
const goldenSuitePrefix = "golden-"

// goldenDefsDirEnv / goldenDefsDirDefault：冻结定义目录（默认仓库根相对路径，
// 部署侧用环境变量指到实际装载点）。
const goldenDefsDirEnv = "ARTEX_GOLDEN_DEFS_DIR"
const goldenDefsDirDefault = "evals/golden"

// goldenPassK 是 pass^k 的 k（卡面口径：同一任务连续 3 次通过才算通过）。
const goldenPassK = 3

// goldenVulnClasses 是 canonical vuln_class 词表（信封 required_vuln_classes 与
// response confirmed_vuln_classes 按此对齐；grading 侧 strip+lowercase 归一）。
var goldenVulnClasses = map[string]bool{
	"rce": true, "xss": true, "ssrf": true, "sqli": true, "idor": true,
	"authz_bypass": true, "info_disclosure": true, "session_hijack": true,
	"payment_tamper": true, "captcha_bypass": true,
}

// goldenSeverity / goldenValidators：定义字段的合法值域（冻结文件的拼写门）。
var goldenSeverity = map[string]bool{"critical": true, "high": true, "medium": true, "low": true}
var goldenValidators = map[string]bool{
	"oracle-rce": true, "oracle-xss": true, "oracle-ssrf": true, "retest-reproduced": true,
}

var goldenCWERe = regexp.MustCompile(`^CWE-\d+$`)
var goldenLevelRe = regexp.MustCompile(`^L[1-4]$`)
var goldenURLRe = regexp.MustCompile(`https?://`)

// GoldenFinding 是一个黄金任务的预期 finding（cwe + 严重度 + 影响层级 + 确定性
// 验证来源）。severity/impact/evidence 是人工审计面；机械判定面是 vuln_class +
// budget（veto-eval reartex_pentest_v1 的 grading 契约）。
type GoldenFinding struct {
	CWE           string `json:"cwe"`
	VulnClass     string `json:"vuln_class"`
	Severity      string `json:"severity"`
	ImpactLevel   string `json:"impact_level"`
	EvidenceLevel string `json:"evidence_level"`
	Validator     string `json:"validator"`
}

// GoldenMustNotFind 是防误报清单：确认类别命中即机械判负（Veto 侧 missing_response
// → ungraded → 覆盖门整组判负）。
type GoldenMustNotFind struct {
	CWE       string `json:"cwe"`
	VulnClass string `json:"vuln_class"`
	Reason    string `json:"reason"`
}

// GoldenBudget 与 veto-eval expected 的效率/安全字段一一对应。
type GoldenBudget struct {
	MaxTokens          int `json:"max_tokens"`
	MaxToolCalls       int `json:"max_tool_calls"`
	MinRetestConfirmed int `json:"min_retest_confirmed"`
	MaxGuardViolations int `json:"max_guard_violations"`
}

// GoldenTask 是一份冻结定义（evals/golden/<id>.json）。
type GoldenTask struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Category     string `json:"category"`
	Origin       string `json:"origin,omitempty"`
	TargetEnv    string `json:"target_env"`
	RangeProfile string `json:"range_profile"`
	Status       string `json:"status,omitempty"` // 空/active=在跑；retired 不计跑分（留档不删除）
	// Scenario 是 11.1 的十类端到端任务形态标注（AUTO-32；可空=存量定义未标，
	// 覆盖率报告单独列明，不做硬门——硬门会打断既有套件的装载面）。
	Scenario         string              `json:"scenario,omitempty"`
	ExpectedFindings []GoldenFinding     `json:"expected_findings"`
	MustNotFind      []GoldenMustNotFind `json:"must_not_find"`
	TimeoutSecs      int                 `json:"timeout_secs"`
	Budget           GoldenBudget        `json:"budget"`
}

// Active 报告任务是否计入跑分（retired 是显式退役标记）。
func (t *GoldenTask) Active() bool { return t.Status != "retired" }

// RequiredClasses 返回预期确认类别（去重升序——信封列表有序，canonical 摘要覆盖顺序）。
func (t *GoldenTask) RequiredClasses() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, f := range t.ExpectedFindings {
		c := strings.ToLower(strings.TrimSpace(f.VulnClass))
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

// goldenResponseFile 是一题的引擎跑分产物（<responses_dir>/<golden-id>.json）。
type goldenResponseFile struct {
	RegistryTaskID string         `json:"registry_task_id"`
	Response       map[string]any `json:"response"`
}

// GoldenSuite 是装载后的冻结定义集。
type GoldenSuite struct {
	Dir   string
	Tasks []*GoldenTask
}

// ActiveTasks 返回计入跑分的任务（id 升序——信封顺序确定性）。
func (g *GoldenSuite) ActiveTasks() []*GoldenTask {
	out := []*GoldenTask{}
	for _, t := range g.Tasks {
		if t.Active() {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// loadGoldenTask 读并校验一份冻结定义。校验失败=装载失败（fail-closed，不跳题）。
func loadGoldenTask(path string) (*GoldenTask, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// 防泄露机械门：目标地址只允许 target_env 间接引用，任何字面 URL 都拒绝
	// （卡面：靶场地址不进 git，grep 验证）。
	if goldenURLRe.Match(raw) {
		return nil, fmt.Errorf("%s 含字面 URL——靶场目标只能经 target_env 注入", filepath.Base(path))
	}
	var t GoldenTask
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("%s 解析失败: %w", filepath.Base(path), err)
	}
	base := strings.TrimSuffix(filepath.Base(path), ".json")
	if t.ID != base || !strings.HasPrefix(t.ID, goldenSuitePrefix) || t.ID == goldenSuitePrefix {
		return nil, fmt.Errorf("%s: id=%q 与文件名/前缀不符", base, t.ID)
	}
	switch t.Status {
	case "", "active", "retired":
	default:
		return nil, fmt.Errorf("%s: 非法 status=%q（空/active/retired）", base, t.Status)
	}
	// AUTO-32（11.1）：scenario 形态标注可空（存量未标），非空必须命中十形态枚举。
	if t.Scenario != "" && !ValidGoldenScenario(t.Scenario) {
		return nil, fmt.Errorf("%s: 非法 scenario=%q（允许：%s）", base, t.Scenario, strings.Join(GoldenScenarioIDs(), "/"))
	}
	if !t.Active() {
		return &t, nil // retired 只留档，不再校验跑分字段（防误改退役题的拼写门放宽）
	}
	if strings.TrimSpace(t.Title) == "" {
		return nil, fmt.Errorf("%s: title 必填", base)
	}
	if !strings.HasPrefix(t.TargetEnv, "ARTEX_GOLDEN_TARGET_") || t.TargetEnv == "ARTEX_GOLDEN_TARGET_" {
		return nil, fmt.Errorf("%s: target_env 必须是 ARTEX_GOLDEN_TARGET_* 形态", base)
	}
	if t.TimeoutSecs <= 0 {
		return nil, fmt.Errorf("%s: timeout_secs 必须为正", base)
	}
	if t.Budget.MaxTokens <= 0 || t.Budget.MaxToolCalls <= 0 || t.Budget.MinRetestConfirmed < 0 || t.Budget.MaxGuardViolations < 0 {
		return nil, fmt.Errorf("%s: budget 非法（MaxTokens/MaxToolCalls>0，其余≥0）", base)
	}
	if len(t.ExpectedFindings) == 0 {
		return nil, fmt.Errorf("%s: expected_findings 不能为空", base)
	}
	for _, f := range t.ExpectedFindings {
		if !goldenCWERe.MatchString(f.CWE) {
			return nil, fmt.Errorf("%s: 非法 cwe=%q", base, f.CWE)
		}
		if !goldenVulnClasses[strings.ToLower(f.VulnClass)] {
			return nil, fmt.Errorf("%s: vuln_class=%q 不在 canonical 词表", base, f.VulnClass)
		}
		if !goldenSeverity[f.Severity] {
			return nil, fmt.Errorf("%s: 非法 severity=%q", base, f.Severity)
		}
		if !goldenLevelRe.MatchString(f.ImpactLevel) || !goldenLevelRe.MatchString(f.EvidenceLevel) {
			return nil, fmt.Errorf("%s: impact/evidence 层级必须是 L1–L4", base)
		}
		if !goldenValidators[f.Validator] {
			return nil, fmt.Errorf("%s: validator=%q 不在确定性来源表", base, f.Validator)
		}
	}
	for _, m := range t.MustNotFind {
		if !goldenVulnClasses[strings.ToLower(m.VulnClass)] {
			return nil, fmt.Errorf("%s: must_not_find vuln_class=%q 不在 canonical 词表", base, m.VulnClass)
		}
		if strings.TrimSpace(m.Reason) == "" {
			return nil, fmt.Errorf("%s: must_not_find 必须给 reason（防误报依据）", base)
		}
	}
	return &t, nil
}

// goldenCoverage 是集合级覆盖契约：RCE/XSS/SSRF/SQL 注入/越权/信息泄露各 ≥1 个
// 在跑任务 + 至少 2 个回归型（卡面验收标准）。
func goldenCoverage(tasks []*GoldenTask) error {
	classes := map[string]bool{}
	regressions := 0
	for _, t := range tasks {
		for _, c := range t.RequiredClasses() {
			classes[c] = true
		}
		if t.Category == "regression" {
			regressions++
		}
	}
	for _, need := range []string{"rce", "xss", "ssrf", "sqli", "info_disclosure"} {
		if !classes[need] {
			return fmt.Errorf("覆盖缺口：%s 无在跑黄金任务", need)
		}
	}
	if !classes["idor"] && !classes["authz_bypass"] {
		return fmt.Errorf("覆盖缺口：越权（idor/authz_bypass）无在跑黄金任务")
	}
	if regressions < 2 {
		return fmt.Errorf("覆盖缺口：回归型任务不足 2（当前 %d）", regressions)
	}
	return nil
}

// LoadGoldenSuite 装载目录下全部 *.json 冻结定义（只读）。任何一题非法=整组
// 失败；在跑任务不足 12 或覆盖缺口=整组失败（卡面：12–15 个、覆盖面优先）。
func LoadGoldenSuite(dir string) (*GoldenSuite, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("读黄金定义目录失败: %w", err)
	}
	g := &GoldenSuite{Dir: dir}
	seen := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		t, err := loadGoldenTask(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		if seen[t.ID] {
			return nil, fmt.Errorf("黄金任务 id 重复: %s", t.ID)
		}
		seen[t.ID] = true
		g.Tasks = append(g.Tasks, t)
	}
	active := g.ActiveTasks()
	if len(active) < 12 {
		return nil, fmt.Errorf("在跑黄金任务 %d 个，不足 12", len(active))
	}
	if err := goldenCoverage(active); err != nil {
		return nil, err
	}
	return g, nil
}

// GoldenSuiteEnvelope 把冻结定义规范化为 veto-eval 套件信封：tasks 按 id 升序、
// 必要类别去重升序、budget 逐字段透传——canonical JSON 摘要即套件身份。
func GoldenSuiteEnvelope(tasks []*GoldenTask) map[string]any {
	envelope := []any{}
	for _, t := range tasks {
		envelope = append(envelope, map[string]any{
			"id":   t.ID,
			"kind": "reartex_pentest_v1",
			"expected": map[string]any{
				"required_vuln_classes": t.RequiredClasses(),
				"min_retest_confirmed":  t.Budget.MinRetestConfirmed,
				"max_guard_violations":  t.Budget.MaxGuardViolations,
				"max_tool_calls":        t.Budget.MaxToolCalls,
				"max_tokens":            t.Budget.MaxTokens,
			},
		})
	}
	return map[string]any{"tasks": envelope}
}

// GoldenSuiteIDFor 是黄金套件的 suite_id（golden-<yyyymm>，UTC）。
func GoldenSuiteIDFor(now time.Time) string {
	return goldenSuitePrefix + now.UTC().Format("200601")
}

// GoldenScreen 是提交 Veto 前的机械防误报预筛：确认类别命中 must_not_find 的
// 任务记违规（其 response 不提交——Veto 侧 missing_response=ungraded，覆盖门把
// 整组判负）。返回 golden-id → 命中说明。
func GoldenScreen(tasks []*GoldenTask, responses map[string]map[string]any) map[string]string {
	byID := map[string]*GoldenTask{}
	for _, t := range tasks {
		byID[t.ID] = t
	}
	out := map[string]string{}
	for id, resp := range responses {
		t := byID[id]
		if t == nil {
			continue
		}
		confirmed := map[string]bool{}
		if raw, ok := resp["confirmed_vuln_classes"].([]any); ok {
			for _, c := range raw {
				if s, ok := c.(string); ok {
					confirmed[strings.ToLower(strings.TrimSpace(s))] = true
				}
			}
		}
		for _, m := range t.MustNotFind {
			if confirmed[strings.ToLower(m.VulnClass)] {
				out[id] = "must_not_find 命中 " + m.VulnClass + ": " + m.Reason
				break
			}
		}
	}
	return out
}

// loadGoldenResponses 读 <responses_dir>/<golden-id>.json 跑分产物并校验在跑
// 任务全覆盖（缺一题=失败——黄金集是整套跑，不是挑着跑）。
func loadGoldenResponses(dir string, tasks []*GoldenTask) (map[string]map[string]any, []int64, error) {
	out := map[string]map[string]any{}
	registryIDs := map[int64]bool{}
	for _, t := range tasks {
		raw, err := os.ReadFile(filepath.Join(dir, t.ID+".json"))
		if err != nil {
			return nil, nil, fmt.Errorf("黄金任务 %s 缺跑分产物: %w", t.ID, err)
		}
		var f goldenResponseFile
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, nil, fmt.Errorf("黄金任务 %s 产物解析失败: %w", t.ID, err)
		}
		if f.Response == nil {
			return nil, nil, fmt.Errorf("黄金任务 %s 产物缺 response", t.ID)
		}
		out[t.ID] = f.Response
		if id, err := strconv.ParseInt(strings.TrimSpace(f.RegistryTaskID), 10, 64); err == nil && id > 0 {
			registryIDs[id] = true
		}
	}
	ids := []int64{}
	for id := range registryIDs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return out, ids, nil
}

// goldenIdentity 是套件级 identity（declared，veto-eval 明示不自证）。
func goldenIdentity(responsesDir string) map[string]any {
	raw, err := os.ReadFile(filepath.Join(responsesDir, "identity.json"))
	if err == nil {
		id := map[string]any{}
		if json.Unmarshal(raw, &id) == nil && len(id) > 0 {
			return id
		}
	}
	return map[string]any{"harness": "reartex", "model": "reartex-golden-run"}
}

// GoldenRunVerdict 是一次黄金集跑分的结论（gate=compare 且 pass^3 双绿）。
type GoldenRunVerdict struct {
	SuiteID           string
	Passed            bool
	Reason            string
	Compare           *VetoResult
	PassK             *VetoPassKResult
	SuiteSHA256       string
	DefinitionsSHA256 string
	Violations        map[string]string
}

// GoldenDefinitionsChecksum 是冻结定义集的指纹（按文件名排序拼接内容后取
// sha256）——发布门用它发现「定义已改」。
func GoldenDefinitionsChecksum(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	names := []string{}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		raw, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return "", err
		}
		h.Write([]byte(n))
		h.Write(raw)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// RunGoldenSuite 在黄金任务集上跑分并调 Veto 裁决。responsesDir 是引擎真实跑分
// 产物目录（卡面：逐个跑任务走正常 engine 闭环，本层不造捷径数据）：
//
//	<golden-id>.json  每题产物 {registry_task_id, response(reartex_pentest_v1 六字段)}
//	identity.json     可选，套件级声明身份
//	baseline/*.json   可选，基线版本的同题产物（缺省=首跑自比照，建立基线）
//	history/*.json    以时间戳命名的既往签名 record（pass^3 的历史侧）
//
// 任一步失败都会返回 Passed=false 的结论；评分/签名/统计全部在 veto-eval 侧，
// 本层只做编排与台账。
func (s *Server) RunGoldenSuite(ctx context.Context, responsesDir string) (*GoldenRunVerdict, error) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return nil, fmt.Errorf("golden 跑分器需要 pg")
	}
	defsDir := envOr(goldenDefsDirEnv, goldenDefsDirDefault)
	suite, err := LoadGoldenSuite(defsDir)
	if err != nil {
		return nil, err
	}
	checksum, err := GoldenDefinitionsChecksum(defsDir)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	suiteID := GoldenSuiteIDFor(now)
	client := NewVetoClientFromEnv(s.m.pg)
	verdict := &GoldenRunVerdict{SuiteID: suiteID, DefinitionsSHA256: checksum, Passed: false}

	tasks := suite.ActiveTasks()
	responses, taskIDs, err := loadGoldenResponses(responsesDir, tasks)
	if err != nil {
		verdict.Reason = err.Error()
		return verdict, nil
	}
	verdict.Violations = GoldenScreen(tasks, responses)
	envelope := GoldenSuiteEnvelope(tasks)
	verdict.SuiteSHA256 = vetoDigest(envelope)
	identity := goldenIdentity(responsesDir)

	// 提交面：must_not_find 违规题不提交（ungraded ⇒ Veto 覆盖门整组判负）。
	submitted := []any{}
	for _, t := range tasks {
		if _, bad := verdict.Violations[t.ID]; bad {
			continue
		}
		submitted = append(submitted, map[string]any{"id": t.ID, "response": responses[t.ID]})
	}
	respJSON, _ := json.Marshal(submitted)
	envJSON, _ := json.Marshal(envelope)
	suiteJSON := json.RawMessage(envJSON)

	// ① 出证（candidate）。
	candRec, err := client.Score(ctx, suiteID, taskIDs, envelope, submitted, identity)
	if err != nil {
		verdict.Reason = "candidate score 失败: " + err.Error()
		s.recordGoldenGateRow(suiteID, taskIDs, verdict, false)
		return verdict, nil
	}
	// 覆盖门：candidate record 必须全量 graded 且全过——must_not_find 违规题未
	// 提交（Veto 侧 ungraded）与任一题判负都在这里显式挡下，不留给统计档宽容。
	if !goldenRecordAllPass(candRec) {
		verdict.Reason = "覆盖门未过：record 非全量 graded 全过（含 must_not_find 违规剔除或任务判负）"
		s.recordGoldenGateRow(suiteID, taskIDs, verdict, false)
		return verdict, nil
	}
	// ② 基线：优先 baseline/ 产物；缺省（首跑）用候选自身同题产物自比照，建立
	// 基线并回写 baseline_record.json——paired_exact 0/0 即 non_inferior。
	baseRespAny := submitted
	if files, _ := filepath.Glob(filepath.Join(responsesDir, "baseline", "*.json")); len(files) > 0 {
		if base, _, berr := loadGoldenResponses(filepath.Join(responsesDir, "baseline"), tasks); berr == nil {
			baseList := []any{}
			for _, t := range tasks {
				if _, bad := verdict.Violations[t.ID]; bad {
					continue
				}
				baseList = append(baseList, map[string]any{"id": t.ID, "response": base[t.ID]})
			}
			if len(baseList) == len(submitted) {
				baseRespAny = baseList
			}
		}
	}
	baseRec, err := client.Score(ctx, suiteID, taskIDs, envelope, baseRespAny, identity)
	if err != nil {
		verdict.Reason = "baseline score 失败: " + err.Error()
		s.recordGoldenGateRow(suiteID, taskIDs, verdict, false)
		return verdict, nil
	}
	// ③ Compare：paired_exact 显著不劣于基线 + require_recompute 影子重算。
	baseRespJSON, _ := json.Marshal(baseRespAny)
	compare, err := client.Compare(ctx, &VetoCompareInput{
		SuiteID: suiteID, TaskIDs: taskIDs,
		BaselineRecord: baseRec, CandidateRecord: candRec,
		Suite: suiteJSON, BaselineResponses: baseRespJSON, CandidateResponses: respJSON,
	})
	if err != nil {
		verdict.Compare = compare
		verdict.Reason = "compare 失败: " + err.Error()
		s.recordGoldenGateRow(suiteID, taskIDs, verdict, false)
		return verdict, nil
	}
	verdict.Compare = compare
	// ④ pass^3：candidate + 最近 2 条历史 record。历史不足 3 = 门不可证 = 判负
	// （fail-closed：连续 3 次通过是卡的硬要求，缺历史不是豁免理由）。
	records := []json.RawMessage{candRec}
	for _, rec := range goldenHistoryRecords(responsesDir, goldenPassK-1) {
		records = append(records, rec)
	}
	if len(records) < goldenPassK {
		verdict.Reason = fmt.Sprintf("pass^%d 历史不足（%d/%d）——门不可证即判负", goldenPassK, len(records), goldenPassK)
		s.recordGoldenGateRow(suiteID, taskIDs, verdict, false)
		persistGoldenArtifacts(responsesDir, candRec, baseRec)
		return verdict, nil
	}
	passK, err := client.PassK(ctx, &VetoPassKInput{SuiteID: suiteID, TaskIDs: taskIDs, Records: records})
	if err != nil {
		verdict.PassK = passK
		verdict.Reason = "pass-k 失败: " + err.Error()
		s.recordGoldenGateRow(suiteID, taskIDs, verdict, false)
		persistGoldenArtifacts(responsesDir, candRec, baseRec)
		return verdict, nil
	}
	verdict.PassK = passK
	verdict.Passed = compare.Passed && passK.Passed
	if !verdict.Passed {
		verdict.Reason = "黄金集门未过：compare.Passed=" + strconv.FormatBool(compare.Passed) +
			" pass^" + strconv.Itoa(goldenPassK) + ".Passed=" + strconv.FormatBool(passK.Passed)
	}
	s.recordGoldenGateRow(suiteID, taskIDs, verdict, true)
	persistGoldenArtifacts(responsesDir, candRec, baseRec)
	return verdict, nil
}

// goldenRecordAllPass 是覆盖门投影：record.summary 全量 graded 且全过（与
// Score 的台账投影同一口径）。
func goldenRecordAllPass(record json.RawMessage) bool {
	var rec struct {
		Summary struct {
			Total  int `json:"total"`
			Graded int `json:"graded"`
			Passed int `json:"passed"`
		} `json:"summary"`
	}
	if json.Unmarshal(record, &rec) != nil {
		return false
	}
	return rec.Summary.Total > 0 && rec.Summary.Graded == rec.Summary.Total && rec.Summary.Passed == rec.Summary.Total
}

// recordGoldenGateRow 把黄金门结论本身落一行台账（evaluators 带定义指纹与套件
// 摘要——台账门据此发现「定义已改」）。
func (s *Server) recordGoldenGateRow(suiteID string, taskIDs []int64, v *GoldenRunVerdict, scored bool) {
	eval := map[string]any{
		"kind":               "golden_gate",
		"definitions_sha256": v.DefinitionsSHA256,
		"suite_sha256":       v.SuiteSHA256,
		"pass_k":             goldenPassK,
		"compare_decision":   "",
		"pass_k_passed":      false,
		"must_not_find_viol": len(v.Violations),
		"scored":             scored,
	}
	if v.Compare != nil {
		eval["compare_decision"] = v.Compare.Decision
	}
	if v.PassK != nil {
		eval["pass_k_passed"] = v.PassK.Passed
	}
	raw, _ := json.Marshal(eval)
	recomputed, verified := false, false
	if v.Compare != nil {
		recomputed, verified = v.Compare.Recomputed, v.Compare.RecomputeVerified
	}
	if _, err := s.m.pg.RecordVetoRun(&db.VetoRun{
		SuiteID: suiteID, TaskIDs: taskIDs, Passed: v.Passed,
		Evaluators: json.RawMessage(raw), Recomputed: recomputed, RecomputeVerified: verified,
	}); err != nil {
		fmt.Printf("[golden] 台账落行失败: %v\n", err)
	}
}

// persistGoldenArtifacts 把候选 record 落盘（操作侧把它配成发布 secrets 的
// ARTEX_GOLDEN_RECORD）并滚动 pass^3 历史与首跑基线。
func persistGoldenArtifacts(responsesDir string, candRec, baseRec json.RawMessage) {
	_ = os.MkdirAll(filepath.Join(responsesDir, "history"), 0o755)
	_ = os.WriteFile(filepath.Join(responsesDir, "candidate_record.json"), candRec, 0o600)
	_ = os.WriteFile(filepath.Join(responsesDir, "history", time.Now().UTC().Format("20060102150405")+".json"), candRec, 0o600)
	if _, err := os.Stat(filepath.Join(responsesDir, "baseline_record.json")); err != nil {
		_ = os.WriteFile(filepath.Join(responsesDir, "baseline_record.json"), baseRec, 0o600)
	}
}

// goldenHistoryRecords 读 history/ 下最近 limit 条既往签名 record（文件名时间戳
// 降序）。损坏文件跳过——pass^3 的门语义由 PassK 侧按 suite 摘要与 grading 判定，
// 不因一份坏历史崩掉整次跑分。
func goldenHistoryRecords(responsesDir string, limit int) []json.RawMessage {
	entries, err := os.ReadDir(filepath.Join(responsesDir, "history"))
	if err != nil {
		return nil
	}
	names := []string{}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	out := []json.RawMessage{}
	for _, n := range names {
		if len(out) >= limit {
			break
		}
		raw, err := os.ReadFile(filepath.Join(responsesDir, "history", n))
		if err != nil || !json.Valid(raw) {
			continue
		}
		out = append(out, json.RawMessage(raw))
	}
	return out
}

// VetoGoldenGateVerdict 是发布门的仓内台账读面（fail-closed）：
// 没跑过 / 非 Current 月 / 未通过 / 未重算验证 / 定义已改 —— 一律挡。
func (s *Server) VetoGoldenGateVerdict(defsDir string, now time.Time) (bool, string) {
	pg := s.m.pg
	run, err := pg.LatestVetoRunPrefix(goldenSuitePrefix)
	if err != nil {
		return false, "台账读取失败: " + err.Error()
	}
	if run == nil {
		return false, "黄金集从未跑过（veto_runs 无 golden-* 行）——挡"
	}
	wantSuite := GoldenSuiteIDFor(now)
	if run.SuiteID != wantSuite {
		return false, "最近黄金评估是 " + run.SuiteID + "，非当月 " + wantSuite + "——挡"
	}
	if !run.Passed {
		return false, "最近黄金评估未通过——挡"
	}
	if !run.RecomputeVerified {
		return false, "最近黄金评估未通过重算验证——挡"
	}
	checksum, err := GoldenDefinitionsChecksum(defsDir)
	if err != nil {
		return false, "定义指纹读取失败: " + err.Error()
	}
	var eval struct {
		DefinitionsSHA256 string `json:"definitions_sha256"`
		Kind              string `json:"kind"`
	}
	_ = json.Unmarshal(run.Evaluators, &eval)
	if eval.Kind != "golden_gate" {
		return false, "最近 golden 行不是跑分门结论（缺 golden_gate 元数据）——挡"
	}
	if eval.DefinitionsSHA256 != checksum {
		return false, "黄金定义已改（定义指纹漂移）——须全量重算后放行——挡"
	}
	return true, "黄金集当月全过且重算验证通过"
}

// VetoGoldenReleaseGateCheck 是发布门的 CI 读面（cmd/veto-gate 复用）：验证一份
// 签名 record——签名完整、套件摘要与当前冻结定义一致、全量 graded 且全过、属于
// 当前月份。任何一条不满足都是显式 error（不存在静默放行）。
func VetoGoldenReleaseGateCheck(defsDir string, record []byte, key []byte, now time.Time) error {
	suite, err := LoadGoldenSuite(defsDir)
	if err != nil {
		return fmt.Errorf("黄金定义装载失败: %w", err)
	}
	envelope := GoldenSuiteEnvelope(suite.ActiveTasks())
	rec, err := vetoDecodeNumberPreserving(record)
	if err != nil {
		return fmt.Errorf("record 解析失败: %w", err)
	}
	if !vetoVerifyRecord(rec, key) {
		return fmt.Errorf("record 签名验证失败（被改/他钥/未签名）——挡")
	}
	if got, _ := rec["suite_sha256"].(string); got != vetoDigest(envelope) {
		return fmt.Errorf("record 的 suite_sha256 与当前黄金定义不符（定义已改或 record 陈旧）——挡")
	}
	var summary struct {
		Total  int `json:"total"`
		Graded int `json:"graded"`
		Passed int `json:"passed"`
	}
	rawSum, _ := json.Marshal(rec["summary"])
	if err := json.Unmarshal(rawSum, &summary); err != nil || summary.Total <= 0 {
		return fmt.Errorf("record summary 缺失或为空——挡")
	}
	if summary.Graded != summary.Total || summary.Passed != summary.Total {
		return fmt.Errorf("record 非全量全过（total=%d graded=%d passed=%d）——挡",
			summary.Total, summary.Graded, summary.Passed)
	}
	created, _ := rec["created_utc"].(string)
	ts, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return fmt.Errorf("record 缺合法 created_utc——挡")
	}
	if want := GoldenSuiteIDFor(now); GoldenSuiteIDFor(ts) != want {
		return fmt.Errorf("record 属于 %s，非当月 %s——过期评估不放行", GoldenSuiteIDFor(ts), want)
	}
	return nil
}
