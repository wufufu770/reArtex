package server

// I-06（0.15.216）Veto 确定性评估器 —— 薄客户端 + trusted_record 跨语言签名原语
// + veto_runs 落账 + 知识晋级门接线 + 人工评估面。
//
// 卡面要求与仓库现状的对接（现状核对 2026-12-05）：
//   - 导出器已在位（server/veto_export.go，0.15.32）：任务终态导出
//     reartex_pentest_v1 responses.json + identity.json。卡面骨架里的
//     VetoExport{SuiteID,TaskIDs,Responses} 结构体不再另起——本客户端按
//     record/responses 驱动（与 0.15.165 rsi_gate 的 REST 形态同构），套件
//     聚合是 I-08 黄金基线的职责。
//   - Tier-1 改进门已在位（server/rsi_gate.go，0.15.165）：四条件纯函数 +
//     paired_exact REST 客户端。本文件补齐的是通用评估面（score/compare/
//     pass-k）、评估台账（db/veto_runs）与知识晋级门（Amber curator 的
//     Veto 输入位装配——I-05 留的 amberVetoVerifiedFn 槽）。
//   - 发布门（接入点 c）：判定函数在本文件（VetoReleaseGateVerdict，
//     fail-closed——无评估记录=挡）；release.yml 的流水线步骤依赖 I-08 的
//     黄金任务集（尚不存在），登记为 I-08 的接线项，不在本卡伪造。
//
// fail-closed 契约（卡面）：Veto 不可用 / 超时 / 返回不可解析 ⇒ 调用方拿到
// Passed=false + error，绝不放行、绝不「跳过评估」。默认超时 15 秒（卡面口径；
// rsi_gate 的 10s 随本卡一并上调对齐）。
//
// 全量重算门：请求显式带 require_recompute=true + stat_method=paired_exact
// （不依赖服务端默认）；suite + 双侧 responses 提供时 Veto 做影子重算比对，
// recompute_verified 才可能为 true。
//
// 跨语言签名（trusted_record.go 语义，与部署版 veto-eval 0.5.0 逐字节对齐）：
// canonical JSON（sort_keys + 紧凑分隔符 + 非 ASCII 原样 + 拒 NaN）上的
// HMAC-SHA256，签名覆盖整个 record 除自身 signature 字段；向量钉死在
// server/veto_fixture_test.go（部署版 Python 模块生成的同一组向量，双方 CI
// 都跑）。密钥只从环境变量 EVAL_TRUST_KEY 读（与 Veto 服务同名同源），永不
// 入库、入日志、入 record。

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// ── trusted_record 原语（Go 侧实现；Python 侧在外置测评器仓 veto-eval 的 veto/trusted_record.py）──

const (
	vetoSignaturePrefix = "hmac-sha256:"
	vetoTrustKeyEnv     = "EVAL_TRUST_KEY" // 与 Python 侧同名同源：一份 env 配置两侧
)

// vetoCanonicalJSON 是 Python trusted_record.canonical 的 Go 实现：
//   - sort_keys=True：encoding/json 对 map 键按字节序排序，与 Python 码点序一致
//     （UTF-8 字节序即码点序）；
//   - separators=(',',':')：Encoder 紧凑输出（剥掉尾部换行）；
//   - ensure_ascii=False：SetEscapeHTML(false) ⇒ <>& 原样、非 ASCII 原样；
//   - allow_nan=False：Go 对 NaN/Inf 直接返回 error（同 Python 的 ValueError）。
//
// 已知的有意限定（登记差异，夹具亦刻意规避）：Python 把 1.0 写成 "1.0"、Go 写成
// "1"——整值浮点两侧 canonical 不一致。本仓库签名面只涉及 int/bool/string/
// 嵌套结构（reartex_pentest_v1 六字段全是这个形态）；浮点一律经 json.Number
// 原样透传（vetoDecodeNumberPreserving）。
func vetoCanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// vetoDigest 是 trusted_record.digest：canonical 形态的 sha256（64 位小写 hex）。
// 构造不出 canonical（NaN 等）返回 ""——调用方视同未签名面。
func vetoDigest(v any) string {
	b, err := vetoCanonicalJSON(v)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// vetoSignRecord 是 trusted_record.sign：剥掉 signature 字段后对 canonical 全体
// HMAC-SHA256。key 为空返回 ""（Python 抛 ValueError；Go 以空串表达同一拒绝，
// 调用方不得把 "" 挂上 record）。
func vetoSignRecord(record map[string]any, key []byte) string {
	if len(key) == 0 {
		return ""
	}
	payload := make(map[string]any, len(record))
	for k, v := range record {
		if k != "signature" {
			payload[k] = v
		}
	}
	b, err := vetoCanonicalJSON(payload)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(b)
	return vetoSignaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// vetoVerifyRecord 是 trusted_record.verify：校验 record 自带的 signature 字段。
// 缺失/变形/不匹配 ⇒ false，永不抛错（与 Python 同语义）。
func vetoVerifyRecord(record map[string]any, key []byte) bool {
	sig, _ := record["signature"].(string)
	if !strings.HasPrefix(sig, vetoSignaturePrefix) || len(key) == 0 {
		return false
	}
	expected := vetoSignRecord(record, key)
	if expected == "" {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(expected))
}

// vetoKeyID 是 trusted_record.key_id：sha256(key) 的前 8 个 hex 字符（密钥本身
// 永不进 record）。
func vetoKeyID(key []byte) string {
	if len(key) == 0 {
		return ""
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:8]
}

// vetoTrustKey 从环境读签名密钥（EVAL_TRUST_KEY；未配置 = 不签名不校验——
// 与 Veto 服务同一行为语义）。
func vetoTrustKey() []byte {
	raw := strings.TrimSpace(os.Getenv(vetoTrustKeyEnv))
	if raw == "" {
		return nil
	}
	return []byte(raw)
}

// vetoDecodeNumberPreserving 用 json.Number 解码（浮点字面量原样保留），供
// 签名/重签名路径使用——decode→re-canonical 的往返必须逐字节可复现。
func vetoDecodeNumberPreserving(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// ── 薄客户端（fail-closed） ───────────────────────────────────────────────────

const (
	vetoDefaultURL = "http://127.0.0.1:8001"
	vetoDefaultTTL = 15 * time.Second // 卡面口径（Tier B adjudicator 同档）；rsi_gate 的 10s 已对齐
	vetoTokenEnv   = "ARTEX_VETO_TOKEN_FILE"
	vetoBaseURLEnv = "ARTEX_VETO_BASE_URL"
)

// VetoClient 是 Veto REST 客户端（loopback 部署 + Bearer 鉴权）。
// pg 非 nil 时每次评估落 veto_runs + 审计链（只记结论元数据，不记 record 体）。
type VetoClient struct {
	BaseURL   string
	TokenFile string
	HTTP      *http.Client
	pg        *db.DB
}

// NewVetoClientFromEnv 从 env 装配（token 文件缺失 = 客户端不可用 ⇒ 调用
// fail-closed；与 rsi_gate 同一套部署约定）。
func NewVetoClientFromEnv(pg *db.DB) *VetoClient {
	return &VetoClient{
		BaseURL:   envOr(vetoBaseURLEnv, vetoDefaultURL),
		TokenFile: os.Getenv(vetoTokenEnv),
		HTTP:      &http.Client{Timeout: vetoDefaultTTL},
		pg:        pg,
	}
}

// VetoResult 是卡面骨架的评估结论（附加 Decision/Reason/N01/N10 作诊断面）。
//
// 卡 CRSI-17（6.2 I-06 保留 Veto 但重新定位）调整③：增加 run/model/harness/
// suite/contract 标识——「不能只保存 Passed 与布尔 evaluator map」，证据必须
// 可追溯到具体演化 run、策略模型、harness、评测套件与合同版本。全部 omitempty
// =对既有 JSON 消费者与 HMAC 规范面零破坏（加法兼容；角色语义见调整①⑤：
// Veto 只返回评测证据不发布 harness；失败只阻止 candidate 晋升）。
type VetoResult struct {
	Passed            bool
	Evaluators        map[string]bool
	PairedExactWin    bool
	HoeffdingBound    float64
	PassK             int
	Recomputed        bool
	RecomputeVerified bool
	Decision          string // non_inferior / regression / inconclusive / error
	Reason            string
	N01               int // paired_exact 配对计数（limitations 解析；-1=未解析到）
	N10               int

	RunID           string `json:"run_id,omitempty"`           // 演化 run（CRSI-16 七值生命周期）
	PolicyModel     string `json:"policy_model,omitempty"`     // 评测时策略模型
	HarnessSHA      string `json:"harness_sha,omitempty"`      // 被评 harness SHA
	SuiteID         string `json:"suite_id,omitempty"`         // 评测套件
	ContractVersion string `json:"contract_version,omitempty"` // tool contract 版本
}

// VetoCompareInput 是一次成对评估的输入。Suite + 双侧 Responses 提供 ⇒ Veto
// 做影子重算（全量重算门的回算依据）；缺省时 recompute 只校验摘要一致性。
type VetoCompareInput struct {
	SuiteID            string
	TaskIDs            []int64
	BaselineRecord     json.RawMessage
	CandidateRecord    json.RawMessage
	Suite              json.RawMessage
	BaselineResponses  json.RawMessage
	CandidateResponses json.RawMessage
}

// vetoCompareOut 是 /api/eval/compare 响应的 Go 投影（veto-eval 0.5.0 eval_core
// 契约，2026-12-05 源码核对）。
type vetoCompareOut struct {
	ReleaseEligible   bool            `json:"release_eligible"`
	RecomputeVerified bool            `json:"recompute_verified"`
	Decision          string          `json:"decision"`
	Reason            string          `json:"reason"`
	Method            string          `json:"method"`
	NPairs            *int            `json:"n_pairs"`
	Delta             *float64        `json:"delta_candidate_minus_baseline"`
	Interval          []float64       `json:"interval"`
	Limitations       []string        `json:"limitations"`
	RecomputeChecked  map[string]bool `json:"recompute_checked"`
}

// nPairsRe 从 limitations 文本解析配对计数（Veto paired_exact 口径：
// "paired_exact: n_01=X, n_10=Y, ..."——与 rsi_gate.go 同一正则口径）。
var vetoNPairsRe = regexp.MustCompile(`paired_exact:\s+n_01=(\d+),\s+n_10=(\d+)`)

// Compare 跑一次成对评估并落账。fail-closed：未配置 / 不可达 / 超时 / 非 200 /
// 不可解析 ⇒ (&VetoResult{Passed:false}, err)——调用方无论看 err 还是看 Passed
// 都是「不通过」，不存在「跳过评估」的路径。
func (c *VetoClient) Compare(ctx context.Context, in *VetoCompareInput) (*VetoResult, error) {
	// fail-closed 也落账（卡面「veto_runs 有每次评估的完整记录」——不可用本身就是
	// 一条 passed=false 的评估事实，进台账进审计，不静默）。
	fail := func(err error) (*VetoResult, error) {
		res := &VetoResult{Passed: false, Evaluators: map[string]bool{}, Decision: "unavailable", Reason: err.Error()}
		if in != nil {
			c.recordRun("compare", in.SuiteID, in.TaskIDs, res)
		}
		return res, err
	}
	if c == nil || c.BaseURL == "" || c.TokenFile == "" {
		return fail(fmt.Errorf("veto 客户端未配置（token 文件缺失）——fail-closed 不通过"))
	}
	if in == nil || len(in.BaselineRecord) == 0 || len(in.CandidateRecord) == 0 {
		return fail(fmt.Errorf("compare 输入缺 baseline/candidate record——fail-closed 不通过"))
	}
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return fail(fmt.Errorf("读 veto token 文件失败: %w", err))
	}
	reqBody := map[string]any{
		"baseline":           in.BaselineRecord,
		"candidate":          in.CandidateRecord,
		"margin":             0.05,
		"alpha":              0.05,
		"assume_independent": true,
		"require_recompute":  true, // 显式对齐（服务端默认同值，不依赖默认）
		"stat_method":        "paired_exact",
	}
	if len(in.Suite) > 0 {
		reqBody["suite"] = in.Suite
		reqBody["baseline_responses"] = orNull(in.BaselineResponses)
		reqBody["candidate_responses"] = orNull(in.CandidateResponses)
	}
	body, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/eval/compare", bytes.NewReader(body))
	if err != nil {
		return fail(fmt.Errorf("构造 veto 请求失败: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fail(fmt.Errorf("veto 不可达（fail-closed）: %w", err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fail(fmt.Errorf("读 veto 响应失败: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("veto 返回 %d（fail-closed）: %.120s", resp.StatusCode, string(raw)))
	}
	var out vetoCompareOut
	if err := json.Unmarshal(raw, &out); err != nil {
		return fail(fmt.Errorf("解析 veto 响应失败（fail-closed）: %w", err))
	}
	if out.Decision == "" {
		return fail(fmt.Errorf("veto 响应缺 decision——数据面不完整（fail-closed）"))
	}
	res := &VetoResult{
		Passed:            out.ReleaseEligible, // 已含 non_inferior + recompute + 签名三重条件
		PairedExactWin:    out.Decision == "non_inferior",
		RecomputeVerified: out.RecomputeVerified,
		Recomputed:        out.RecomputeChecked["baseline"] && out.RecomputeChecked["candidate"],
		Decision:          out.Decision,
		Reason:            out.Reason,
		N01:               -1,
		N10:               -1,
		Evaluators: map[string]bool{
			"paired_exact": out.Decision == "non_inferior",
			"recompute":    out.RecomputeVerified,
			"release":      out.ReleaseEligible,
		},
	}
	// Hoeffding 界：method 走 Hoeffding 档时 interval=[lo,hi]，半径即界。
	if strings.Contains(out.Method, "Hoeffding") && len(out.Interval) == 2 {
		res.HoeffdingBound = (out.Interval[1] - out.Interval[0]) / 2
	}
	// n_01/n_10 只在 paired_exact 的 limitations 文本里；解析得到 ⇒ 带回诊断。
	for _, s := range out.Limitations {
		if m := vetoNPairsRe.FindStringSubmatch(s); m != nil {
			res.N01, _ = strconv.Atoi(m[1])
			res.N10, _ = strconv.Atoi(m[2])
		}
	}
	c.recordRun("compare", in.SuiteID, in.TaskIDs, res)
	return res, nil
}

// VetoPassKInput 是一次 pass^k 评估的输入（同一套件 k 次评估 records）。
type VetoPassKInput struct {
	SuiteID string
	TaskIDs []int64
	Records []json.RawMessage
}

// Score 用服务端对一套 responses 出证（POST /api/eval/score）：Veto 评分并
// （配了 EVAL_TRUST_KEY 时）签名返回 record。这是 compare 的上游出证调用，
// 也是 live 探针的自包含路径；结论同样落 veto_runs（passed=全量 graded 且
// 全过——覆盖门）。
func (c *VetoClient) Score(ctx context.Context, suiteID string, taskIDs []int64, suite, responses, identity any) (json.RawMessage, error) {
	fail := func(err error) (json.RawMessage, error) {
		if suiteID != "" {
			c.recordRun("score", suiteID, taskIDs, &VetoResult{Passed: false, Decision: "unavailable", Reason: err.Error()})
		}
		return nil, err
	}
	if c == nil || c.BaseURL == "" || c.TokenFile == "" {
		return fail(fmt.Errorf("veto 客户端未配置（token 文件缺失）——fail-closed"))
	}
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return fail(fmt.Errorf("读 veto token 文件失败: %w", err))
	}
	body, _ := json.Marshal(map[string]any{"suite": suite, "responses": responses, "identity": identity})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/eval/score", bytes.NewReader(body))
	if err != nil {
		return fail(fmt.Errorf("构造 veto 请求失败: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fail(fmt.Errorf("veto 不可达（fail-closed）: %w", err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fail(fmt.Errorf("读 veto 响应失败: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("veto 返回 %d（fail-closed）: %.120s", resp.StatusCode, string(raw)))
	}
	var out struct {
		Record json.RawMessage `json:"record"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Record) == 0 {
		return fail(fmt.Errorf("解析 veto record 失败（fail-closed）: %v", err))
	}
	// 覆盖门投影：record.summary 全量 graded 且全过 ⇒ passed。
	var rec struct {
		Summary struct {
			Total   int `json:"total"`
			Graded  int `json:"graded"`
			PassedN int `json:"passed"`
		} `json:"summary"`
	}
	allPass := false
	if json.Unmarshal(out.Record, &rec) == nil {
		allPass = rec.Summary.Total > 0 && rec.Summary.Graded == rec.Summary.Total && rec.Summary.PassedN == rec.Summary.Total
	}
	c.recordRun("score", suiteID, taskIDs, &VetoResult{
		Passed: allPass, Decision: "score",
		Evaluators: map[string]bool{"coverage_all_graded": allPass},
	})
	return out.Record, nil
}

// VetoPassKResult 是 /api/eval/pass-k 的结论（veto-eval 0.5.0 evaluate_pass_k）。
type VetoPassKResult struct {
	K                int      `json:"k"`
	NTasks           int      `json:"n_tasks"`
	ExcludedUngraded int      `json:"excluded_ungraded"`
	PassAtK          *float64 `json:"pass_at_k"`
	PassPowK         *float64 `json:"pass_pow_k"`
	Passed           bool     // 门语义：全量任务在全部 k 次都过（pass_pow_k==1）；无合格任务=fail-closed
}

// PassK 跑 pass^k 评估并落账（同一 fail-closed 契约）。
func (c *VetoClient) PassK(ctx context.Context, in *VetoPassKInput) (*VetoPassKResult, error) {
	fail := func(err error) (*VetoPassKResult, error) {
		if in != nil {
			c.recordRun("pass_k", in.SuiteID, in.TaskIDs, &VetoResult{Passed: false, Decision: "unavailable", Reason: err.Error()})
		}
		return &VetoPassKResult{Passed: false}, err
	}
	if c == nil || c.BaseURL == "" || c.TokenFile == "" {
		return fail(fmt.Errorf("veto 客户端未配置（token 文件缺失）——fail-closed 不通过"))
	}
	if in == nil || len(in.Records) == 0 {
		return fail(fmt.Errorf("pass-k 输入缺 records——fail-closed 不通过"))
	}
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return fail(fmt.Errorf("读 veto token 文件失败: %w", err))
	}
	body, _ := json.Marshal(map[string]any{"records": in.Records})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/eval/pass-k", bytes.NewReader(body))
	if err != nil {
		return fail(fmt.Errorf("构造 veto 请求失败: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fail(fmt.Errorf("veto 不可达（fail-closed）: %w", err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fail(fmt.Errorf("读 veto 响应失败: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		return fail(fmt.Errorf("veto 返回 %d（fail-closed）: %.120s", resp.StatusCode, string(raw)))
	}
	var out VetoPassKResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return fail(fmt.Errorf("解析 veto 响应失败（fail-closed）: %w", err))
	}
	out.Passed = out.PassPowK != nil && *out.PassPowK >= 1.0
	c.recordRun("pass_k", in.SuiteID, in.TaskIDs, &VetoResult{
		Passed: out.Passed, PassK: out.K,
		Evaluators: map[string]bool{"pass_at_k": out.PassAtK != nil && *out.PassAtK >= 1.0, "pass_pow_k": out.Passed},
	})
	return &out, nil
}

// recordRun 把评估结论落 veto_runs + 审计链（best-effort：台账失败不改调用方
// 拿到的结论——结论已在手，落账是追责面不是闸门面）。payload 只含结论元数据。
func (c *VetoClient) recordRun(kind, suiteID string, taskIDs []int64, res *VetoResult) {
	if c == nil || c.pg == nil || res == nil {
		return
	}
	evals, _ := json.Marshal(res.Evaluators)
	run := &db.VetoRun{
		SuiteID: suiteID, TaskIDs: taskIDs, Passed: res.Passed,
		Evaluators: evals, Recomputed: res.Recomputed, RecomputeVerified: res.RecomputeVerified,
	}
	id, err := c.pg.RecordVetoRun(run)
	if err != nil {
		fmt.Printf("[veto] veto_runs 落账失败（suite=%s kind=%s）: %v\n", suiteID, kind, err)
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"run_id": id, "suite_id": suiteID, "kind": kind,
		"task_count": len(taskIDs), "decision": res.Decision, "passed": res.Passed,
		"recompute_verified": res.RecomputeVerified,
	})
	if _, err := c.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "veto", ToolName: "veto_eval", Action: kind, Reason: res.Reason,
		Payload: payload, Source: "veto",
	}); err != nil {
		fmt.Printf("[veto] 评估审计落账失败（run=%d）: %v\n", id, err)
	}
}

func orNull(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// ── 接入点装配 ────────────────────────────────────────────────────────────────

// vetoVerifiedForScope 是 I-05 留的 Veto 输入位（amberVetoVerifiedFn）的装配实现：
// 知识晋级门读 veto_runs 的 promo:<scope> 套件最近一次评估。查不到行 / 表不
// 在 = false（不虚构 verified——I-05 落位时的显式契约）。
func vetoVerifiedForScope(pg *db.DB, scope string) bool {
	if pg == nil || scope == "" {
		return false
	}
	return pg.VetoVerifiedForScope(scope)
}

// 包级装配（init 语义）：位从「slot_pending_i06」切到「wired」。
// amber_semantics_test.go 的槽位空退化路径改为显式置 nil 模拟（位面语义的
// 回归锚不丢）。
var _ = func() bool {
	amberVetoVerifiedFn = vetoVerifiedForScope
	return true
}()

// VetoReleaseGateVerdict 是发布门判定（接入点 c）：黄金套件最近一次评估
// passed 且全量重算通过才放行。无记录 / 读账失败 = 挡（fail-closed：
// 「没跑过评估」与「评估没过」同罪，不存在跳过评估继续发布的路径）。
// release.yml 流水线步骤依赖 I-08 的黄金任务集（登记为 I-08 接线项）。
func VetoReleaseGateVerdict(pg *db.DB, suiteID string) (bool, string) {
	if pg == nil || suiteID == "" {
		return false, "发布门未配置（pg/suite_id 缺失）：挡"
	}
	run, err := pg.LatestVetoRun(suiteID)
	if err != nil {
		return false, "veto 台账读取失败：挡（" + err.Error() + "）"
	}
	if run == nil {
		return false, "黄金套件尚无 Veto 评估记录：挡（fail-closed）"
	}
	if !run.RecomputeVerified {
		return false, "全量重算未通过：挡"
	}
	if !run.Passed {
		return false, "评估结论为不通过：挡"
	}
	return true, "评估通过且重算已验证：放行"
}

// ── 人工评估面（REST；requireAuth 全 mux 包裹 ⇒ JWT=人工） ────────────────────

// registerVetoRoutes 注册 Veto 评估面（I-06）：
//   - POST /api/veto/eval：成对评估（operator/重放工具的驱动入口；结论落
//     veto_runs + 审计，套件 id 约定 promo:<scope> 者即为知识晋级门的输入）；
//   - GET /api/veto/runs：评估台账（按 suite_id 过滤）；
//   - GET /api/veto/release-gate：发布门判定（流水线/运维自查用）。
func (s *Server) registerVetoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/veto/eval", s.vetoEvalPost)
	mux.HandleFunc("GET /api/veto/runs", s.vetoRunsGet)
	mux.HandleFunc("GET /api/veto/release-gate", s.vetoReleaseGateGet)
}

// vetoEvalReq 是 POST /api/veto/eval 的请求体（record/responses 原样透传）。
type vetoEvalReq struct {
	SuiteID            string          `json:"suite_id"`
	TaskIDs            []int64         `json:"task_ids"`
	BaselineRecord     json.RawMessage `json:"baseline"`
	CandidateRecord    json.RawMessage `json:"candidate"`
	Suite              json.RawMessage `json:"suite"`
	BaselineResponses  json.RawMessage `json:"baseline_responses"`
	CandidateResponses json.RawMessage `json:"candidate_responses"`
}

func (s *Server) vetoEvalPost(w http.ResponseWriter, r *http.Request) {
	var req vetoEvalReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体解析失败: "+err.Error())
		return
	}
	if strings.TrimSpace(req.SuiteID) == "" {
		writeErr(w, 400, "suite_id 必填")
		return
	}
	client := NewVetoClientFromEnv(s.m.pg)
	res, err := client.Compare(r.Context(), &VetoCompareInput{
		SuiteID: req.SuiteID, TaskIDs: req.TaskIDs,
		BaselineRecord: req.BaselineRecord, CandidateRecord: req.CandidateRecord,
		Suite: req.Suite, BaselineResponses: req.BaselineResponses, CandidateResponses: req.CandidateResponses,
	})
	if err != nil {
		// fail-closed 也落账（recordRun 已记 passed=false 行）；响应带结论与原因。
		writeJSON(w, 502, map[string]any{"ok": false, "error": err.Error(), "result": res})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "result": res})
}

func (s *Server) vetoRunsGet(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	runs, err := s.m.pg.ListVetoRuns(strings.TrimSpace(r.URL.Query().Get("suite_id")), limit)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"runs": runs})
}

func (s *Server) vetoReleaseGateGet(w http.ResponseWriter, r *http.Request) {
	suiteID := strings.TrimSpace(r.URL.Query().Get("suite_id"))
	allowed, reason := VetoReleaseGateVerdict(s.m.pg, suiteID)
	code := 200
	if !allowed {
		code = 412 // 门槛语义： precondition failed（流水线按非 2xx 即挡）
	}
	writeJSON(w, code, map[string]any{"suite_id": suiteID, "allowed": allowed, "reason": reason})
}
