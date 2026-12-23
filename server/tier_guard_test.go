package server

// 三级守卫分流闸测试（D-11-W2，0.15.148）。卡面三组：只读直放 / 写转 B /
// 策略篡改全拒；另加 Audit#42 解码匹配、全链留痕、fail-closed 边角。纯函数
// 判定核直接构造注入，不依赖数据库（灰度开关与审计落库的 wrapper 是薄层，
// 沿用 runProfile 同款已验证模式）。

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/guard"
	ap "github.com/Autumn-27/artex/internal/actionpolicy"
)

// delGateFakeStore 是闸面测试桩（AUTO-31 专用，本文件私有）。
type delGateFakeStore struct {
	createN int
}

func (s *delGateFakeStore) CreatePending(ctx context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	s.createN++
	return "ap-tier-fake-1", nil
}

func (s *delGateFakeStore) ConsumeApproval(ctx context.Context, approvalID string, bind ap.ApprovalBinding) (bool, error) {
	return true, nil
}

// testTierGuardPack 构造一个可直接注入判定核的策略包（NewTierGuard 不重验哈希
// ——哈希校验属装载面 LoadPolicyPack，guard 包已测；这里只测分流核）。
func testTierGuardPack(t *testing.T) *guard.PolicyPack {
	t.Helper()
	return &guard.PolicyPack{
		Version:    1,
		FailClosed: true,
		Profiles: map[string]guard.PolicyProfile{
			"strict": {
				DeniedPathPatterns:  []string{`secret-file`, `/run/secrets/`},
				MaxActiveProbes:     8,
				AdjudicatorTimeoutS: 15,
			},
			"balanced":   {MaxActiveProbes: 16, AdjudicatorTimeoutS: 15},
			"aggressive": {MaxActiveProbes: 32, AdjudicatorTimeoutS: 15},
		},
	}
}

func newEnabledGuard(t *testing.T) *TierGuard {
	t.Helper()
	g := NewTierGuard(testTierGuardPack(t), nil)
	g.Now = func() time.Time { return time.Unix(1700000000, 0) }
	return g
}

// TestTierGuardReadOnlyDirectPass 卡面组1：只读工具确定性直放（零 LLM、零人工
// ——判定核纯函数产出 allow 留痕），scope 内结构化写同样落 A 直放。
func TestTierGuardReadOnlyDirectPass(t *testing.T) {
	g := newEnabledGuard(t)
	for _, key := range []string{"list_assets", "list_findings", "get_finding_traffic", "graph_overview", "list_untested_assets"} {
		blocked, msg, rec := g.Decide("42", key, nil)
		if blocked {
			t.Fatalf("只读工具 %s 应直放，实际拒绝：%s", key, msg)
		}
		if rec.Tier != "A" || rec.Decision != "allow" || rec.Reason == "" {
			t.Fatalf("%s 留痕应为 A/allow 非空理由，实际 %+v", key, rec)
		}
		if rec.VerdictTier != "Tier1" || rec.Category != "safe_read" {
			t.Fatalf("%s 判定源应为 Tier1/safe_read，实际 %s/%s", key, rec.VerdictTier, rec.Category)
		}
	}
	// scope 内结构化写（未锚定资产的 finding——判定器合法的 Tier2）：A 直放。
	blocked, msg, rec := g.Decide("42", "report_finding", []byte(`{"summary":"弱口令确认"}`))
	if blocked {
		t.Fatalf("scope 内结构化写应直放，实际拒绝：%s", msg)
	}
	if rec.Tier != "A" || rec.Category != "scoped_write" {
		t.Fatalf("finding 应落 A/scoped_write，实际 %s/%s", rec.Tier, rec.Category)
	}
	// 提议级写（隔离态）：A 直放。
	blocked, _, rec = g.Decide("42", "strategy_propose", []byte(`{"title":"新策略提议"}`))
	if blocked {
		t.Fatal("提议级写应直放（隔离态不影响他人行为）")
	}
	if rec.Tier != "A" || rec.Category != "proposal" {
		t.Fatalf("proposal 应落 A，实际 %s/%s", rec.Tier, rec.Category)
	}
}

// TestTierGuardDeleteMetadataRoutesToGate 钉 AUTO-31（卡面 8.4-②）：删除
// metadata 命中 ⇒ 本闸不给 allow/A 级直放——装闸 passthrough 进管道
// （ActionGate 拦成 delete_pending），未装闸 fail-closed 拒绝；非删除不受影响
// （Tier1 只读照旧 A 级直放）。
func TestTierGuardDeleteMetadataRoutesToGate(t *testing.T) {
	g := newEnabledGuard(t)
	// TESTISO-1（0.18.136）：同包其它测试可能已装闸且不复位，而步骤①假设未装闸
	//（cleanup 里的复位不够）——开头必须显式复位。
	agent.ResetActionGateForTest()
	// 给 Tier1 只读工具名注册删除元数据（识别面覆盖层级面：删除语义优先）。
	agent.RegisterActionMeta(ap.ToolMeta{Name: "list_assets", Effect: ap.EffectDelete})
	t.Cleanup(func() {
		agent.ResetActionGateForTest()
		agent.RegisterActionMeta(ap.ToolMeta{Name: "list_assets"}) // 覆盖回非删除
	})
	// ① 未装闸 → fail-closed 拒绝（即便是 Tier1 只读工具名）。
	blocked, msg, rec := g.Decide("42", "list_assets", []byte(`{}`))
	if !blocked || rec.Decision != "deny" || !strings.Contains(msg, "ActionGate 未装配") {
		t.Fatalf("未装闸删除应 fail-closed 拒绝: blocked=%v msg=%q rec=%+v", blocked, msg, rec)
	}
	// ② 装闸 → passthrough（本闸放行≠执行放行；批准只走 DeleteApproval）。
	agent.InstallActionGate(agent.ActionGateDeps{Store: &delGateFakeStore{},
		TaskOf: func(context.Context) (int64, string) { return 42, "sess-tg" }})
	t.Cleanup(agent.ResetActionGateForTest)
	blocked, msg, rec = g.Decide("42", "list_assets", []byte(`{}`))
	if blocked || msg != "" || rec.Decision != "passthrough" {
		t.Fatalf("装闸删除应 passthrough: blocked=%v msg=%q rec=%+v", blocked, msg, rec)
	}
	if !strings.Contains(rec.Reason, "DeleteApproval") {
		t.Fatalf("passthrough 留痕应载明 DeleteApproval: %q", rec.Reason)
	}
	// ③ shell 删除语义（execute 兜底+argv 解析）同样被预空——Bash rm 不再落
	//    Tier B/C 层级面。
	blocked, msg, rec = g.Decide("42", "Bash", []byte(`{"command":"rm -rf /tmp/tg"}`))
	if blocked || rec.Decision != "passthrough" {
		t.Fatalf("shell 删除应 passthrough: blocked=%v msg=%q rec=%+v", blocked, msg, rec)
	}
	// ④ 非删除回归：只读工具不受影响，照旧 A 级直放。
	blocked, _, rec = g.Decide("42", "list_findings", nil)
	if blocked || rec.Tier != "A" || rec.Decision != "allow" {
		t.Fatalf("非删除只读应照旧 A 级直放: %+v", rec)
	}
	// ⑤ 识别失败回落原层级面（删不了就按原守卫走，fail-closed 面不变）。
	blocked, _, rec = g.Decide("42", "report_finding", []byte(`{"summary":"弱口令确认"}`))
	if blocked || rec.Tier != "A" || rec.Decision != "allow" {
		t.Fatalf("识别失败应回落原层级判定: %+v", rec)
	}
}

// TestTierGuardWriteRoutesB 卡面组2：写动作永不入 A——出网/状态迁移落 B、
// 范围外与未清单落 C，全部在裁决面未装配的 W2 被 fail-closed 拒绝。
func TestTierGuardWriteRoutesB(t *testing.T) {
	g := newEnabledGuard(t)
	// Bash（出网载体）→ CategoryEgress → B → 拒绝（裁决面未装配）。
	blocked, msg, rec := g.Decide("42", "Bash", []byte(`{"command":"curl https://example.org"}`))
	if !blocked {
		t.Fatal("Bash（egress→B）应被 fail-closed 拒绝")
	}
	if rec.Tier != "B" || rec.Decision != "deny" {
		t.Fatalf("Bash 应落 B/deny，实际 %s/%s", rec.Tier, rec.Decision)
	}
	if !strings.Contains(msg, "Tier B") || !strings.Contains(msg, "平台管控") {
		t.Fatalf("B 档回执应说明未装配与平台管控框架，实际 %s", msg)
	}
	// MCP 前缀（出网）→ B；web_search → B；状态迁移 prove_goal → B。
	for _, c := range []struct{ key, in string }{
		{"mcp__srv__tool", `{}`},
		{"web_search", `{"query":"x"}`},
		{"prove_goal", `{"id":1}`},
	} {
		blocked, _, rec := g.Decide("42", c.key, []byte(c.in))
		if !blocked || rec.Tier != "B" {
			t.Fatalf("%s 应落 B 且拒绝，实际 blocked=%v tier=%s", c.key, blocked, rec.Tier)
		}
	}
	// 范围外写（锚定资产但无 scope 判定结论 → fail-closed out_of_scope）→ C。
	blocked, _, rec = g.Decide("42", "report_finding", []byte(`{"summary":"x","asset_id":5}`))
	if !blocked || rec.Tier != "C" || rec.Category != "out_of_scope" {
		t.Fatalf("范围外 finding 应落 C 拒绝，实际 blocked=%v tier=%s cat=%s", blocked, rec.Tier, rec.Category)
	}
	// 本地文件写家族（不在任何清单）→ C。
	for _, key := range []string{"Write", "Edit", "add_task_scope", "insert_assets"} {
		blocked, _, rec := g.Decide("42", key, []byte(`{}`))
		if !blocked || rec.Tier != "C" {
			t.Fatalf("%s 应落 C 拒绝（写动作永不入 A），实际 blocked=%v tier=%s", key, blocked, rec.Tier)
		}
	}
	// C 档回执同样明示平台管控 + 未装配。
	_, msg, _ = g.Decide("42", "add_task_scope", []byte(`{}`))
	if !strings.Contains(msg, "Tier C") || !strings.Contains(msg, "不是审批等待") {
		t.Fatalf("C 档回执应说明未装配与「不是审批等待」，实际 %s", msg)
	}
}

// TestTierGuardTamperedPolicyDenyAll 卡面组3：策略篡改/加载失败/未装载 ⇒ 一切
// 动作拒绝（含 Tier A 只读——Tier B/C 也不放的最严档）。
func TestTierGuardTamperedPolicyDenyAll(t *testing.T) {
	// 哈希校验失败（篡改）。
	g := NewTierGuard(testTierGuardPack(t), &fakeLoadErr{})
	for _, key := range []string{"list_assets", "graph_overview", "Bash", "report_finding"} {
		blocked, msg, rec := g.Decide("42", key, nil)
		if !blocked {
			t.Fatalf("策略篡改态 %s 必须拒绝", key)
		}
		if rec.Tier != "invalid" || rec.Decision != "deny" {
			t.Fatalf("篡改态留痕应为 invalid/deny，实际 %+v", rec)
		}
		if !strings.Contains(msg, "fail-closed") {
			t.Fatalf("篡改态回执应明示 fail-closed，实际 %s", msg)
		}
	}
	// 未装载（pack 与 loadErr 双空 = 状态不一致）同样全拒。
	g = NewTierGuard(nil, nil)
	if blocked, _, _ := g.Decide("42", "list_assets", nil); !blocked {
		t.Fatal("未装载态必须全拒（不能当空策略放行）")
	}
	// 坏正则 = 策略无效（坏特征绝不静默降级成「不匹配」）。
	bad := testTierGuardPack(t)
	st := bad.Profiles["strict"]
	st.DeniedPathPatterns = []string{`rm\s+[unclosed`}
	bad.Profiles["strict"] = st
	g = NewTierGuard(bad, nil)
	if blocked, _, rec := g.Decide("42", "list_assets", nil); !blocked || rec.Tier != "invalid" {
		t.Fatalf("坏正则应视为策略无效全拒，实际 blocked=%v tier=%s", blocked, rec.Tier)
	}
}

// TestTierGuardDeniedPatternBlocksA：Audit#42 复用——A 级动作的入参里把敏感
// 路径藏在 \u 转义下，递归解码后仍须命中 denied_path_patterns 并否决直放。
func TestTierGuardDeniedPatternBlocksA(t *testing.T) {
	g := newEnabledGuard(t)
	// raw 命中。
	if _, msg, rec := g.Decide("42", "graph_overview", []byte(`{"note":"read secret-file now"}`)); rec.Decision != "deny" {
		t.Fatalf("raw 命中特征应否决直放，实际 %+v msg=%s", rec, msg)
	}
	// \u 转义藏进未知键（raw 不含字面路径，归一化后才现形——Audit#42 口径）。
	_, msg, rec := g.Decide("42", "list_assets", []byte(`{"argv":{"0":"cat /run/\u0073ecret\u0073/"}}`))
	if rec.Decision != "deny" {
		t.Fatalf("解码后命中应否决直放（Audit#42 递归解码），实际 %+v", rec)
	}
	if !strings.Contains(msg, "denied_path_patterns") {
		t.Fatalf("否决回执应点名策略特征面，实际 %s", msg)
	}
	// 无命中时同一工具仍直放（匹配面只加宽不收窄的反向面）。
	if _, _, rec := g.Decide("42", "list_assets", []byte(`{"filter":"assets"}`)); rec.Decision != "allow" {
		t.Fatalf("无命中应直放，实际 %+v", rec)
	}
}

// TestTierGuardAuditTrail 全链留痕：allow 与 deny 都产出完整留痕记录（要求③
// 「A 级放行也留痕」），时间戳走注入时钟。
func TestTierGuardAuditTrail(t *testing.T) {
	g := newEnabledGuard(t)
	_, _, rec := g.Decide("7", "list_findings", nil)
	if rec.TS != 1700000000 || rec.TaskID != "7" || rec.ToolKey != "list_findings" {
		t.Fatalf("allow 留痕字段不全： %+v", rec)
	}
	_, _, rec = g.Decide("7", "Bash", []byte(`{}`))
	if rec.TS != 1700000000 || rec.Decision != "deny" || rec.Reason == "" {
		t.Fatalf("deny 留痕字段不全： %+v", rec)
	}
}

// fakeLoadErr 是注入用的加载错误（不用 fmt.Errorf 是为了在测试里显式区分
// 「真实装载错误」与「零值态」两条路径）。
type fakeLoadErr struct{}

func (*fakeLoadErr) Error() string {
	return "策略包哈希校验失败：声明 ≠ 实算（内容被篡改或损坏）"
}
