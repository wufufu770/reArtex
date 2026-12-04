package server

// D-15-W2 RSI 门禁单测（0.15.165）。
// 覆盖卡面：四条件真值表（16 组合全测）+ n_10 一票否决 + fail-closed 报告 +
// 合并登记三前置 + Veto REST 客户端（在线桩/不可达/计数缺失）。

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

// TestRSIGateTruthTable 四条件真值表：2^4 = 16 组合逐一断言。
// pass 条件：E && R && N10==0 && N01>=1。
func TestRSIGateTruthTable(t *testing.T) {
	cases := []struct {
		rel, rec bool
		n10, n01 int
		want     bool
	}{
		{false, false, 0, 0, false},
		{false, false, 0, 1, false},
		{false, false, 1, 0, false},
		{false, false, 1, 1, false},
		{false, true, 0, 0, false},
		{false, true, 0, 1, false},
		{false, true, 1, 0, false},
		{false, true, 1, 1, false},
		{true, false, 0, 0, false},
		{true, false, 0, 1, false},
		{true, false, 1, 0, false},
		{true, false, 1, 1, false},
		{true, true, 0, 0, false}, // 无改进证据
		{true, true, 0, 1, true},  // 唯一全过组合
		{true, true, 1, 0, false}, // 一票否决
		{true, true, 1, 1, false}, // 否决压倒改进
	}
	for i, c := range cases {
		got := EvaluateRSIGate(RSIGateInput{
			ReleaseEligible: c.rel, RecomputeVerified: c.rec, N10: c.n10, N01: c.n01,
		})
		if got.Passed != c.want {
			t.Fatalf("组合 %d %+v: passed=%v 期望 %v", i, c, got.Passed, c.want)
		}
		if got.N10Veto != (c.n10 > 0) {
			t.Fatalf("组合 %d: n10_veto 标记错误", i)
		}
		// 决策 #5-B：AutoMerge 任何组合下恒 false。
		if got.AutoMerge {
			t.Fatalf("组合 %d: AutoMerge 必须恒 false", i)
		}
		// 逐条件证据必须齐四条。
		if len(got.Conditions) != 4 {
			t.Fatalf("组合 %d: 条件证据应 4 条: %d", i, len(got.Conditions))
		}
	}
	// 全过组合的结论必须是「提请人工合并」而非自动执行。
	ok := EvaluateRSIGate(RSIGateInput{ReleaseEligible: true, RecomputeVerified: true, N01: 1})
	if !strings.Contains(ok.Verdict, "提请人工合并") {
		t.Fatalf("全过结论应为提请人工合并: %q", ok.Verdict)
	}
}

// TestRSIGateUnavailableFailClosed 数据不可得（Veto 未部署/holdout 无基线）时
// fail-closed：绝不放行，verdict 转人工。
func TestRSIGateUnavailableFailClosed(t *testing.T) {
	rep := rsiGateUnavailable("holdout 基线未录制（无 LLM+授权靶场）")
	if rep.Passed || rep.DataSource != rsiGateSourceUnavailable || rep.AutoMerge {
		t.Fatalf("不可得报告必须 fail-closed: %+v", rep)
	}
	if !strings.Contains(rep.Verdict, "转人工") {
		t.Fatalf("verdict 应转人工: %q", rep.Verdict)
	}
}

// TestRSIGateRegisterPreconditions 登记三前置：门控过 + 守卫验证 + 操作者非空。
func TestRSIGateRegisterPreconditions(t *testing.T) {
	f := newExceptionCenterFixture(t, "RSI 门禁登记", "验证合并落账三前置")
	if err := f.pg.EnsureRSIMergesSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	rsiMergeAnyOpenProposal(t, f)
	id, err := f.pg.ProposeRSIMerge("EVO-20991231-901")
	if err != nil || id == 0 {
		t.Fatalf("夹具提案: id=%d err=%v", id, err)
	}

	passed := EvaluateRSIGate(RSIGateInput{ReleaseEligible: true, RecomputeVerified: true, N01: 1, GuardTier1Verified: true})
	// 前置齐备 → 落账 + 审计。
	ok, err := RegisterRSIMergeOutcome(f.pg, "EVO-20991231-901", "abc1234", "human_operator", passed)
	if err != nil || !ok {
		t.Fatalf("齐备登记应成功: ok=%v err=%v", ok, err)
	}
	var status, sha, mergedBy string
	if err := f.pg.QueryRow(
		`SELECT status, sha, merged_by FROM rsi_merges WHERE evo_id='EVO-20991231-901'`,
	).Scan(&status, &sha, &mergedBy); err != nil {
		t.Fatal(err)
	}
	if status != "merged" || sha != "abc1234" || mergedBy != "human_operator" {
		t.Fatalf("落账字段异常: %s %s %s", status, sha, mergedBy)
	}
	var audits int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM audit_events WHERE action='rsi.merged' AND payload::jsonb->>'evo_id'='EVO-20991231-901'`,
	).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("rsi.merged 审计应恰 1 条: %d", audits)
	}

	// 前置缺失各自拒绝（不落账、不审计）。
	if _, err := f.pg.ProposeRSIMerge("EVO-20991231-902"); err != nil {
		t.Fatal(err)
	}
	noGuard := EvaluateRSIGate(RSIGateInput{ReleaseEligible: true, RecomputeVerified: true, N01: 1})
	if _, err := RegisterRSIGateOutcomeForTest(f.pg, "EVO-20991231-902", "s", "h", noGuard); err == nil {
		t.Fatal("守卫未验证必须拒绝登记")
	}
	failedGate := EvaluateRSIGate(RSIGateInput{ReleaseEligible: true, RecomputeVerified: true, N10: 1, GuardTier1Verified: true})
	if _, err := RegisterRSIGateOutcomeForTest(f.pg, "EVO-20991231-902", "s", "h", failedGate); err == nil {
		t.Fatal("门控未过必须拒绝登记")
	}
	if _, err := RegisterRSIGateOutcomeForTest(f.pg, "EVO-20991231-902", "s", "", passed); err == nil {
		t.Fatal("操作者为空必须拒绝登记（自动合并无执行面）")
	}
	var n int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM rsi_merges WHERE evo_id='EVO-20991231-902' AND status='merged'`,
	).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("被拒登记不得落账: %d", n)
	}
}

// RegisterRSIGateOutcomeForTest 是 RegisterRSIMergeOutcome 的直通别名（可读性）。
func RegisterRSIGateOutcomeForTest(pg *db.DB, evoID, sha, mergedBy string, r RSIGateReport) (bool, error) {
	return RegisterRSIMergeOutcome(pg, evoID, sha, mergedBy, r)
}

// vetoStubResponse 构造与 Veto /api/eval/compare 同形的响应。
func vetoStubResponse(rel, rec bool, method string, n01, n10 int, withPairs bool) map[string]any {
	limits := []string{"identitiy 限制说明"}
	if withPairs {
		limits = append(limits, fmt.Sprintf("paired_exact: n_01=%d, n_10=%d, max_allowed_regressions=0, p_regress=0.5000", n01, n10))
	}
	return map[string]any{
		"release_eligible":   rel,
		"recompute_verified": rec,
		"decision":           "non_inferior",
		"method":             method,
		"limitations":        limits,
	}
}

func TestRSIVetoClientParseAndFailClosed(t *testing.T) {
	// 在线桩：正常 paired_exact 响应 → 计数解析 + 条件映射。
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(vetoStubResponse(true, true, "paired_exact (small-sample regression-count gate; p_regress informational)", 2, 0, true))
	}))
	defer stub.Close()

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("test-token-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &RSIVetoClient{BaseURL: stub.URL, TokenFile: tokenFile,
		HTTP: &http.Client{Timeout: 5 * time.Second}}
	in, raw, err := c.Compare(context.Background(), json.RawMessage(`{}`), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("在线桩应成功: %v", err)
	}
	if in.N01 != 2 || in.N10 != 0 || !in.ReleaseEligible || !in.RecomputeVerified {
		t.Fatalf("计数/条件映射异常: %+v", in)
	}
	gate := EvaluateRSIGate(in)
	if !gate.Passed || gate.N10Veto {
		t.Fatalf("n01=2/n10=0 应全过: %+v", gate)
	}
	_ = raw

	// 错误 token → 401 → fail-closed 错误。
	cBad := &RSIVetoClient{BaseURL: stub.URL, TokenFile: tokenFile,
		HTTP: &http.Client{Timeout: 5 * time.Second}}
	bad := *cBad
	badToken := filepath.Join(t.TempDir(), "tok2")
	_ = os.WriteFile(badToken, []byte("wrong"), 0o600)
	bad.TokenFile = badToken
	if _, _, err := bad.Compare(context.Background(), json.RawMessage(`{}`), json.RawMessage(`{}`)); err == nil {
		t.Fatal("鉴权失败必须报错（fail-closed）")
	}

	// 计数缺失（非 paired_exact / 无 limitations 计数）→ fail-closed。
	stubNoPairs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(vetoStubResponse(true, true, "hoeffding", 0, 0, false))
	}))
	defer stubNoPairs.Close()
	cNo := &RSIVetoClient{BaseURL: stubNoPairs.URL, TokenFile: tokenFile,
		HTTP: &http.Client{Timeout: 5 * time.Second}}
	if _, _, err := cNo.Compare(context.Background(), json.RawMessage(`{}`), json.RawMessage(`{}`)); err == nil {
		t.Fatal("缺 paired_exact 计数必须报错（不造评估集）")
	}

	// 不可达 → fail-closed。
	cDead := &RSIVetoClient{BaseURL: "http://127.0.0.1:1", TokenFile: tokenFile,
		HTTP: &http.Client{Timeout: 2 * time.Second}}
	if _, _, err := cDead.Compare(context.Background(), json.RawMessage(`{}`), json.RawMessage(`{}`)); err == nil {
		t.Fatal("Veto 不可达必须报错（fail-closed）")
	}

	// 未配置 token 文件 → fail-closed。
	if _, _, err := (&RSIVetoClient{BaseURL: stub.URL, HTTP: &http.Client{Timeout: 5 * time.Second}}).
		Compare(context.Background(), json.RawMessage(`{}`), json.RawMessage(`{}`)); err == nil {
		t.Fatal("token 文件缺失必须报错")
	}
}
