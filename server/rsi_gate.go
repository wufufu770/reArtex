package server

// RSI 发布门禁（D-15-W2，0.15.165）——Veto paired_exact 四条件的确定性 Go 封装。
//
// 卡面要求：
//   - 四条件逐条判定（纯函数可测，16 组合真值表）：release_eligible /
//     recompute_verified / n_10==0（一票否决）/ n_01>=1；
//   - 门控报告含逐条件证据；
//   - 自动合并分支**默认关闭**（决策 #5-B）：AutoMerge 恒 false，仓库内不存在
//     任何消费 AutoMerge 的执行路径——合并必须经人工（RegisterRSIMergeOutcome
//     要求非空操作者 + 门控通过 + Tier-1 守卫已验证三前置）；
//   - 合并对象只允许 Tier-1 文件域：守卫校验（rsi_guard --tier 1 --enforce）在
//     合并工作流内执行（W0 设计 §6），其结论经 GuardTier1Verified 进入本文件，
//     未验证一律拒绝登记；
//   - fail-closed：Veto 未部署 / REST 不可达 / 数据缺失（holdout 基线未录制，
//     W0 设计 §4 如实缺口）一律输出「转人工」报告，绝不放行、不造评估集。
//
// Veto 契约（v0.5.0 /api/eval/compare，2026-12-04 实测源码核对）：请求显式带
// stat_method=paired_exact + require_recompute=true（不依赖服务端默认）；
// n_01/n_10 在 limitations 文本（paired_exact: n_01=X, n_10=Y, ...）中解析。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
)

// RSIGateInput 是门禁四条件的输入（调用方从 Veto compare 响应或人工提供）。
type RSIGateInput struct {
	ReleaseEligible    bool // Veto decision=non_inferior 且 recompute 与签名均过
	RecomputeVerified  bool // 候选是重跑 holdout 的新录制（digest 校验通过）
	N10                int  // 基线过→候选败 的配对数（回归数，>0 一票否决）
	N01                int  // 基线败→候选过 的配对数（需 ≥1 作为改进证据）
	GuardTier1Verified bool // rsi_guard --tier 1 --enforce 已在流程内通过（登记前置，非四条件）
}

// RSIGateCondition 是单条件判定证据。
type RSIGateCondition struct {
	Key    string `json:"key"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// RSIGateReport 是门控报告（逐条件证据 + 结论）。
type RSIGateReport struct {
	Passed     bool               `json:"passed"`
	N10Veto    bool               `json:"n10_veto"`   // n_10>0 一票否决标记
	AutoMerge  bool               `json:"auto_merge"` // 恒 false（决策 #5-B，无执行路径消费）
	GuardOK    bool               `json:"guard_tier1_verified"`
	DataSource string             `json:"data_source"` // veto_rest / manual / unavailable
	Conditions []RSIGateCondition `json:"conditions"`
	Verdict    string             `json:"verdict"` // 提请人工合并 / 转人工（含原因）
}

// 门禁条件键与结论文案。
const (
	rsiCondRelease     = "release_eligible"
	rsiCondRecompute   = "recompute_verified"
	rsiCondNoRegress   = "no_regression_n10_zero"
	rsiCondImprovement = "improvement_n01_positive"

	rsiVerdictHumanMerge  = "门控通过：提请人工合并（自动合并默认关闭，决策 #5-B）"
	rsiVerdictRejected    = "门控未过：拒绝发布，报告转人工"
	rsiVerdictUnavailable = "门控数据不可得：fail-closed 转人工（不造评估集）"
)

// EvaluateRSIGate 四条件逐条判定（纯函数）：全过才 passed；n_10>0 一票否决
// （即便其余条件成立——回归证据优先于一切聚合结论）。
func EvaluateRSIGate(in RSIGateInput) RSIGateReport {
	conds := []RSIGateCondition{
		{
			Key:    rsiCondRelease,
			Passed: in.ReleaseEligible,
			Detail: fmt.Sprintf("Veto release_eligible=%v（decision=non_inferior 且 recompute/签名校验通过才为 true）", in.ReleaseEligible),
		},
		{
			Key:    rsiCondRecompute,
			Passed: in.RecomputeVerified,
			Detail: fmt.Sprintf("候选 responses 为重跑 holdout 的新录制且 digest 校验通过: %v", in.RecomputeVerified),
		},
		{
			Key:    rsiCondNoRegress,
			Passed: in.N10 == 0,
			Detail: fmt.Sprintf("n_10（基线过→候选败配对数）=%d，一票否决线：必须为 0", in.N10),
		},
		{
			Key:    rsiCondImprovement,
			Passed: in.N01 >= 1,
			Detail: fmt.Sprintf("n_01（基线败→候选过配对数）=%d，要求 ≥1 作改进证据", in.N01),
		},
	}
	passed := true
	for _, c := range conds {
		if !c.Passed {
			passed = false
		}
	}
	report := RSIGateReport{
		Passed:     passed,
		N10Veto:    in.N10 > 0,
		AutoMerge:  false, // 恒 false：自动合并分支默认关闭（决策 #5-B），无执行路径消费本字段
		GuardOK:    in.GuardTier1Verified,
		DataSource: rsiGateSourceManual,
		Conditions: conds,
	}
	if passed {
		report.Verdict = rsiVerdictHumanMerge
	} else {
		report.Verdict = rsiVerdictRejected
	}
	return report
}

// rsiGateUnavailable 构造 fail-closed 报告：数据不可得时四条件全部记未过，
// 绝不因「查不到数据」而放行（不造评估集，卡面停止条件口径）。
func rsiGateUnavailable(reason string) RSIGateReport {
	return RSIGateReport{
		Passed:     false,
		AutoMerge:  false,
		DataSource: rsiGateSourceUnavailable,
		Conditions: []RSIGateCondition{{
			Key:    "data_available",
			Passed: false,
			Detail: reason,
		}},
		Verdict: rsiVerdictUnavailable + "：" + reason,
	}
}

// ── Veto REST 客户端（fail-closed） ────────────────────────────────────────────

const (
	rsiGateSourceUnavailable = "unavailable"
	rsiGateSourceVetoRest    = "veto_rest"
	rsiGateSourceManual      = "manual"

	rsiVetoDefaultURL = "http://127.0.0.1:8001"
	// 15s：I-06（0.15.216）卡面口径（与 Plan 1 的 Tier B adjudicator 同档）。
	// 此前 0.15.165 落的 10s 随本卡一并上调对齐（两客户端同指一个 Veto 服务）。
	rsiVetoDefaultTTL = 15 * time.Second
	rsiVetoTokenEnv   = "ARTEX_VETO_TOKEN_FILE" // Bearer token secret 文件（绝不内联进代码/日志）
	rsiVetoBaseURLEnv = "ARTEX_VETO_BASE_URL"
)

// RSIVetoClient 是 Veto REST 客户端（loopback 绑定 + Bearer 鉴权的本机部署）。
type RSIVetoClient struct {
	BaseURL   string
	TokenFile string
	HTTP      *http.Client
}

// NewRSIVetoClientFromEnv 从 env 装配（未配置 token 文件 = 客户端不可用 → fail-closed）。
func NewRSIVetoClientFromEnv() *RSIVetoClient {
	return &RSIVetoClient{
		BaseURL:   envOr(rsiVetoBaseURLEnv, rsiVetoDefaultURL),
		TokenFile: os.Getenv(rsiVetoTokenEnv),
		HTTP:      &http.Client{Timeout: rsiVetoDefaultTTL},
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// vetoCompareResponse 是 /api/eval/compare 响应的 Go 侧投影（只取门禁需要面）。
type vetoCompareResponse struct {
	ReleaseEligible   bool     `json:"release_eligible"`
	RecomputeVerified bool     `json:"recompute_verified"`
	Decision          string   `json:"decision"`
	Method            string   `json:"method"`
	Limitations       []string `json:"limitations"`
}

// nPairsRe 从 limitations 文本解析配对计数（Veto paired_exact 口径：
// "paired_exact: n_01=X, n_10=Y, ..."）。
var nPairsRe = regexp.MustCompile(`paired_exact:\s+n_01=(\d+),\s+n_10=(\d+)`)

// Compare 调 Veto compare 并映射为 RSIGateInput。任何失败（网络/鉴权/解析/
// 非 paired_exact 方法/计数缺失）返回 error——调用方 fail-closed 转人工。
// baselineRecord / candidateRecord 是两侧 record JSON（eval/README 录制流程产物）。
func (c *RSIVetoClient) Compare(ctx context.Context, baselineRecord, candidateRecord json.RawMessage) (RSIGateInput, []byte, error) {
	if c == nil || c.BaseURL == "" || c.TokenFile == "" {
		return RSIGateInput{}, nil, fmt.Errorf("veto 客户端未配置（token 文件缺失）")
	}
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return RSIGateInput{}, nil, fmt.Errorf("读 veto token 文件失败: %w", err)
	}
	body, _ := json.Marshal(map[string]any{
		"baseline":           json.RawMessage(baselineRecord),
		"candidate":          json.RawMessage(candidateRecord),
		"margin":             0.05,
		"alpha":              0.05,
		"assume_independent": true,
		"require_recompute":  true, // 显式对齐（服务端默认同值，不依赖默认）
		"stat_method":        "paired_exact",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/eval/compare", bytes.NewReader(body))
	if err != nil {
		return RSIGateInput{}, nil, fmt.Errorf("构造 veto 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return RSIGateInput{}, nil, fmt.Errorf("veto 不可达（fail-closed）: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return RSIGateInput{}, nil, fmt.Errorf("读 veto 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return RSIGateInput{}, raw, fmt.Errorf("veto 返回 %d（fail-closed）", resp.StatusCode)
	}
	var out vetoCompareResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return RSIGateInput{}, raw, fmt.Errorf("解析 veto 响应失败: %w", err)
	}
	in := RSIGateInput{
		ReleaseEligible:   out.ReleaseEligible,
		RecomputeVerified: out.RecomputeVerified,
	}
	// n_01/n_10 只在 paired_exact 的 limitations 文本中——缺失即数据面不完整。
	found := false
	for _, s := range out.Limitations {
		if m := nPairsRe.FindStringSubmatch(s); m != nil {
			in.N01, _ = strconv.Atoi(m[1])
			in.N10, _ = strconv.Atoi(m[2])
			found = true
		}
	}
	if out.Method == "" || !found {
		// method 缺失或计数未解析——按数据不可得处理（fail-closed）。
		return RSIGateInput{}, raw, fmt.Errorf("veto 响应缺 paired_exact 计数（数据面不完整）")
	}
	if in.N01 == 0 && in.N10 == 0 && !in.ReleaseEligible {
		// 全零计数 + 结论否定：无法区分「真零改进」与「解析缺失」→ 转人工。
		return RSIGateInput{}, raw, fmt.Errorf("veto 计数解析为全零且结论否定——转人工复核")
	}
	return in, raw, nil
}

// ── 合并登记（人工合并工作流的落账面） ─────────────────────────────────────────

// RegisterRSIMergeOutcome 把「门控通过 + 人工合并」落 rsi_merges 台账 + 审计。
// 三前置缺一不可：门控全过、Tier-1 守卫已验证、操作者非空（人工事实）。
// 返回 false = 前置不满足或 CAS 落空（重放防御），调用方不得重试覆盖。
func RegisterRSIMergeOutcome(pg *db.DB, evoID, sha, mergedBy string, report RSIGateReport) (bool, error) {
	if pg == nil {
		return false, fmt.Errorf("db 为空")
	}
	if !report.Passed {
		return false, fmt.Errorf("门控未过不得登记合并")
	}
	if !report.GuardOK {
		return false, fmt.Errorf("Tier-1 守卫未验证（rsi_guard --tier 1 --enforce）不得登记合并")
	}
	if mergedBy == "" {
		return false, fmt.Errorf("操作者必填（合并是人工事实，自动合并分支默认关闭）")
	}
	ok, err := pg.MarkRSIMergeMerged(evoID, sha, mergedBy, mustJSONValue(report))
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	payload, _ := json.Marshal(map[string]any{
		"evo_id": evoID, "sha": sha, "merged_by": mergedBy, "gate": report,
	})
	if _, err := pg.AppendAuditEvent(db.AuditEvent{
		Action: "rsi.merged", Actor: mergedBy, Source: "rsi_gate", Payload: payload,
	}); err != nil {
		return true, fmt.Errorf("登记成功但审计写入失败: %w", err)
	}
	return true, nil
}
