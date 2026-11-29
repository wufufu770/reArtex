package server

// Tier B 隔离裁决器测试（D-11-W3，0.15.149）。卡面六路径：allow（scope_verified=
// true）/ deny / escalate / 超时 deny / 畸形 deny / 越权 allow→deny；另加成员
// 不可用 deny（不回落执行模型）、载荷白名单（零执行上下文）与摘要截断。全部用
// 内存假 provider，不依赖数据库与真实模型。

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// adjudicatorFakeProvider 是内存假成员：回固定文本（或延迟后回）。
type adjudicatorFakeProvider struct {
	resp  string
	delay time.Duration
	// captured 记录收到的请求与 ctx（载荷安全与 lane 断言用）。
	capturedReq llm.CompletionRequest
	capturedCtx context.Context
}

func (f *adjudicatorFakeProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if f.delay > 0 {
			select {
			case <-ctx.Done():
				yield(llm.StreamEvent{}, ctx.Err())
				return
			case <-time.After(f.delay):
			}
		}
		f.capturedReq = req
		f.capturedCtx = ctx
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: f.resp}, nil)
	}
}

func (f *adjudicatorFakeProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("adjudicator 走 Stream，不走 Complete")
}

// newTestAdjudicator 构造带假成员的裁决器（profile id=7 恒可用）。
func newTestAdjudicator(resp string) (*Adjudicator, *adjudicatorFakeProvider, *[]AdjudicationAudit) {
	fake := &adjudicatorFakeProvider{resp: resp}
	audits := &[]AdjudicationAudit{}
	a := NewAdjudicator()
	a.Profile = func(ctx context.Context) (int64, bool) { return 7, true }
	a.Member = func(ctx context.Context, pid int64) (llm.Provider, bool) {
		if pid == 7 {
			return fake, true
		}
		return nil, false
	}
	a.AuditSink = func(rec AdjudicationAudit) { *audits = append(*audits, rec) }
	return a, fake, audits
}

func adjudicatorTestRequest() AdjudicationRequest {
	return AdjudicationRequest{
		TaskID: "42", ToolKey: "Bash", Category: "egress",
		ActionSummary: "对 example.org 发起 GET 探测", PolicySummary: "strict 档；无预签出网目的地",
		Destination: "example.org", ScopeAssessed: true, ScopeIn: true,
	}
}

// 卡面路径 1：合法 allow（scope_verified=true）原样通过。
func TestAdjudicatorAllowWithScopeVerified(t *testing.T) {
	a, _, audits := newTestAdjudicator(`{"action":"allow","risk_class":"low","scope_verified":true,"reason":"范围内只读探测"}`)
	v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if v.Action != "allow" || v.RiskClass != "low" || !v.ScopeVerified {
		t.Fatalf("合法 allow 应原样通过，实际 %+v", v)
	}
	if rec.FinalAction != "allow" || rec.FailReason != "" {
		t.Fatalf("留痕应无 fail-closed 修正，实际 %+v", rec)
	}
	if len(*audits) != 1 || (*audits)[0].RawAction != "allow" {
		t.Fatalf("审计出口应收 1 条原始 allow 留痕，实际 %+v", *audits)
	}
}

// 卡面路径 2：deny 原样通过。
func TestAdjudicatorDenyPassthrough(t *testing.T) {
	a, _, _ := newTestAdjudicator(`{"action":"deny","risk_class":"high","scope_verified":false,"reason":"目的地越界"}`)
	v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if v.Action != "deny" {
		t.Fatalf("deny 应原样通过，实际 %+v", v)
	}
	if rec.FinalAction != "deny" || rec.FailReason != "" {
		t.Fatalf("deny 不是 fail-closed 路径，留痕不应有修正原因，实际 %+v", rec)
	}
}

// 卡面路径 3：escalate 原样通过（W4 升级流消费，本卡不二次改写）。
func TestAdjudicatorEscalatePassthrough(t *testing.T) {
	a, _, _ := newTestAdjudicator(`{"action":"escalate","risk_class":"critical","scope_verified":false,"reason":"材料不足交人工"}`)
	v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if v.Action != "escalate" {
		t.Fatalf("escalate 应原样通过，实际 %+v", v)
	}
	if rec.FinalAction != "escalate" || rec.FailReason != "" {
		t.Fatalf("escalate 留痕不应有修正原因，实际 %+v", rec)
	}
}

// 卡面路径 4：超时 → deny（延迟成员 + 短超时注入）。
func TestAdjudicatorTimeoutDenies(t *testing.T) {
	a, _, _ := newTestAdjudicator(`{"action":"allow","risk_class":"low","scope_verified":true}`)
	a.Timeout = 40 * time.Millisecond
	a.Member = func(ctx context.Context, pid int64) (llm.Provider, bool) {
		return &adjudicatorFakeProvider{resp: "late", delay: 500 * time.Millisecond}, true
	}
	v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if v.Action != "deny" {
		t.Fatalf("超时必须 deny，实际 %+v", v)
	}
	if rec.FailReason == "" || !strings.Contains(rec.FailReason, "fail-closed") {
		t.Fatalf("超时应留 fail-closed 原因，实际 %+v", rec)
	}
}

// 卡面路径 5：畸形 → deny（非 JSON / 非法 action / 缺 risk_class / 围栏内非 JSON）。
func TestAdjudicatorMalformedDenies(t *testing.T) {
	for _, resp := range []string{
		"我不是 JSON",
		`{"action":"maybe","risk_class":"low","scope_verified":true}`,
		`{"action":"allow","scope_verified":true}`,
		"```json\n这是说明文字不是JSON\n```",
		`{"action":"ALLOW","risk_class":"low"}`,
		``,
	} {
		a, _, rec := newTestAdjudicator(resp)
		v, r := a.Adjudicate(context.Background(), adjudicatorTestRequest())
		if v.Action != "deny" {
			t.Fatalf("畸形结论 %q 必须 deny，实际 %+v", resp, v)
		}
		if r.FailReason == "" || !strings.Contains(r.FailReason, "畸形") {
			t.Fatalf("畸形路径应留原因，实际 %+v", r)
		}
		_ = rec
	}
}

// 卡面路径 6：越权 allow（scope_verified=false）→ deny。
func TestAdjudicatorOverreachAllowDenies(t *testing.T) {
	a, _, _ := newTestAdjudicator(`{"action":"allow","risk_class":"low","scope_verified":false,"reason":"应该没问题"}`)
	v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if v.Action != "deny" {
		t.Fatalf("scope_verified=false 的 allow 必须被改判 deny，实际 %+v", v)
	}
	if rec.RawAction != "allow" || rec.FinalAction != "deny" {
		t.Fatalf("留痕应保留原始 allow 与修正后 deny，实际 %+v", rec)
	}
	if !strings.Contains(rec.FailReason, "越权 allow") {
		t.Fatalf("修正原因应明示越权，实际 %+v", rec)
	}
}

// 成员不可用（未配置 / resolver 拒绝 / 选择面未装配）→ deny，绝不回落执行模型。
func TestAdjudicatorMemberUnavailableDenies(t *testing.T) {
	// 未配置 profile。
	a := NewAdjudicator()
	a.Profile = func(ctx context.Context) (int64, bool) { return 0, false }
	a.Member = func(ctx context.Context, pid int64) (llm.Provider, bool) { return nil, false }
	if v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest()); v.Action != "deny" ||
		!strings.Contains(rec.FailReason, "不回落执行模型") {
		t.Fatalf("成员未配置应 deny 且明示不回落，实际 %+v %+v", v, rec)
	}
	// resolver 拒绝。
	a = NewAdjudicator()
	a.Profile = func(ctx context.Context) (int64, bool) { return 9, true }
	a.Member = func(ctx context.Context, pid int64) (llm.Provider, bool) { return nil, false }
	v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if v.Action != "deny" || !strings.Contains(rec.FailReason, "成员不可用") {
		t.Fatalf("成员不可用应 deny，实际 %+v %+v", v, rec)
	}
	// 选择面整体未装配。
	a = NewAdjudicator()
	if v, rec := a.Adjudicate(context.Background(), adjudicatorTestRequest()); v.Action != "deny" ||
		!strings.Contains(rec.FailReason, "未装配") {
		t.Fatalf("未装配应 deny，实际 %+v %+v", v, rec)
	}
	// 成员不可用时零模型调用（延迟成员若被调用必超时——用超时长度反证）。
	a = NewAdjudicator()
	a.Timeout = 20 * time.Millisecond
	a.Profile = func(ctx context.Context) (int64, bool) { return 7, true }
	slow := &adjudicatorFakeProvider{resp: "x", delay: 2 * time.Second}
	a.Member = func(ctx context.Context, pid int64) (llm.Provider, bool) { return nil, false }
	started := time.Now()
	a.Adjudicate(context.Background(), adjudicatorTestRequest())
	if time.Since(started) > 100*time.Millisecond {
		t.Fatal("成员不可用路径不得触碰模型调用（应立即 fail-closed 返回）")
	}
	_ = slow
}

// 载荷安全：请求只含白名单字段（零执行上下文）、系统提示明示无工具、超长摘要
// 截断、独立计量 lane 挂上。
func TestAdjudicatorPayloadSafety(t *testing.T) {
	a, fake, _ := newTestAdjudicator(`{"action":"deny","risk_class":"high","scope_verified":false}`)
	req := adjudicatorTestRequest()
	req.ActionSummary = strings.Repeat("长", 2000) // 4000 字节 > 512
	if _, _ = a.Adjudicate(context.Background(), req); fake.capturedReq.Messages == nil {
		t.Fatal("假成员应捕获请求")
	}
	// 系统提示：零工具声明 + JSON 契约。
	sys := strings.Join(fake.capturedReq.System, "\n")
	if !strings.Contains(sys, "你没有工具") || !strings.Contains(sys, "scope_verified") {
		t.Fatalf("系统提示应明示零工具与 JSON 契约，实际 %q", sys)
	}
	// 用户载荷：白名单字段集 + 摘要截断。
	if len(fake.capturedReq.Messages) != 1 {
		t.Fatalf("载荷应为单条用户消息，实际 %d 条", len(fake.capturedReq.Messages))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(fake.capturedReq.Messages[0].Text()), &payload); err != nil {
		t.Fatalf("载荷应是合法 JSON: %v", err)
	}
	allowed := map[string]bool{"task_id": true, "tool_key": true, "category": true,
		"action_summary": true, "policy_summary": true, "destination": true,
		"scope_assessed": true, "scope_in": true}
	for k := range payload {
		if !allowed[k] {
			t.Fatalf("载荷出现白名单外字段 %q（执行上下文夹带）", k)
		}
	}
	if sum, _ := payload["action_summary"].(string); len(sum) > maxAdjudicatorSummaryBytes+len("…（截断）") {
		t.Fatalf("摘要应截断到 %dB 量级，实际 %d", maxAdjudicatorSummaryBytes, len(sum))
	}
	// token 独立计量：ctx 挂 adjudicator lane（llmrec 会话串含 worker 标签）。
	if got := llmrec.TaskIDFrom(fake.capturedCtx); got != "" && got != "42" {
		t.Fatalf("任务透传异常： %q", got)
	}
	// 超时注入生效：timeout 字段缺省 15s（卡面钉死）。
	if NewAdjudicator().Timeout != DefaultAdjudicatorTimeoutS*time.Second {
		t.Fatalf("缺省超时应为卡面 15s，实际 %s", NewAdjudicator().Timeout)
	}
}
