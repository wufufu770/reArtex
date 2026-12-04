package bridge

// D-14-W1 桥接骨架测试（0.15.160）。
// 卡面安全验收三条拒绝路径：非 allowlist 发件人 / 无 ID 消息 / 任意 shell 命令
// 内容——全部丢弃、审计有痕、respond（唯一执行面）零调用；approve/reject 二值
// 白名单；双响应单生效（先响应锁语义：锁竞争失败=丢弃+审计，无第二路径）；
// 无凭据 Connect 明确报错；退避指数 5 分钟封顶。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// auditSink 收集审计事件（断言「丢弃必有痕」）。
type auditSink struct {
	mu     sync.Mutex
	events []auditEvent
}

type auditEvent struct {
	event  string
	reason string
	cmd    InboundCommand
}

func (a *auditSink) record(event, reason string, cmd InboundCommand) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, auditEvent{event, reason, cmd})
}

func (a *auditSink) count(event, reason string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.events {
		if e.event == event && (reason == "" || e.reason == reason) {
			n++
		}
	}
	return n
}

// firstResponderLock 模拟 D-11-W4 原子先响应锁：同一升级单只认第一个响应者，
// 后续响应返回含「终态」错误（真实实现由 server 包 TestTierCDoubleRespondSingleEffect
// 在 DB CAS 层钉死）。
type firstResponderLock struct {
	mu    sync.Mutex
	won   map[int64]string
	calls int
}

func (f *firstResponderLock) respond(escalationID int64, approve bool, responder string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if _, done := f.won[escalationID]; done {
		return fmt.Errorf("升级单 #%d 已终态（先响应锁：第一个响应者的裁决生效）", escalationID)
	}
	f.won[escalationID] = responder
	return nil
}

// ── ① 三条拒绝路径：全部丢弃 + 审计有痕 + respond 零调用 ─────────────────────

func TestBridgeDispatchThreeRejectionPaths(t *testing.T) {
	sink := &auditSink{}
	lock := &firstResponderLock{won: map[int64]string{}}
	d := &Dispatcher{
		Channels: map[string][]string{"feishu_ws": {"ou_admin_1"}},
		Respond:  lock.respond,
		Audit:    sink.record,
	}

	cases := []struct {
		name       string
		cmd        InboundCommand
		wantReason string
	}{
		{
			// 拒绝路径①：非 allowlist 发件人。
			name:       "sender_not_allowed",
			cmd:        InboundCommand{Channel: "feishu_ws", Sender: "ou_stranger", EscalationID: 7, Action: "approve", Actor: "attacker"},
			wantReason: "sender_not_allowed",
		},
		{
			// 拒绝路径③：无有效升级 ID。
			name:       "missing_escalation_id",
			cmd:        InboundCommand{Channel: "feishu_ws", Sender: "ou_admin_1", EscalationID: 0, Action: "approve", Actor: "alice"},
			wantReason: "missing_escalation_id",
		},
		{
			// 拒绝路径②：任意 shell 命令内容冒充动作——白名单挡下，无执行面。
			name:       "action_not_allowed",
			cmd:        InboundCommand{Channel: "feishu_ws", Sender: "ou_admin_1", EscalationID: 7, Action: "exec: cat /etc/shadow && rm -rf /", Actor: "alice"},
			wantReason: "action_not_allowed",
		},
		{
			// 附加：未注册通道（非白名单语义面）。
			name:       "channel_not_allowed",
			cmd:        InboundCommand{Channel: "dark_webhook", Sender: "ou_admin_1", EscalationID: 7, Action: "approve", Actor: "alice"},
			wantReason: "channel_not_allowed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := d.Dispatch(tc.cmd)
			if got.Delivered {
				t.Fatalf("%s 必须丢弃", tc.name)
			}
			if got.Reason != tc.wantReason {
				t.Fatalf("拒绝原因应为 %s，实际 %s", tc.wantReason, got.Reason)
			}
		})
	}
	if lock.calls != 0 {
		t.Fatalf("三条拒绝路径不得触达执行面，respond 实际被调 %d 次", lock.calls)
	}
	for _, tc := range cases {
		if n := sink.count("bridge.rejected", tc.wantReason); n != 1 {
			t.Fatalf("%s 应审计恰好一条，实际 %d", tc.wantReason, n)
		}
	}
}

// ── ② approve/reject 二值白名单：放行且动作语义保真 ──────────────────────────

func TestBridgeDispatchActionWhitelist(t *testing.T) {
	sink := &auditSink{}
	lock := &firstResponderLock{won: map[int64]string{}}
	d := &Dispatcher{
		Channels: map[string][]string{"feishu_ws": {"ou_admin_1"}, "email_intake": {"ops@corp.example"}},
		Respond:  lock.respond,
		Audit:    sink.record,
	}

	if got := d.Dispatch(InboundCommand{Channel: "feishu_ws", Sender: "ou_admin_1", EscalationID: 42, Action: "approve", Actor: "alice"}); !got.Delivered {
		t.Fatalf("approve 应放行: %+v", got)
	}
	// 不同升级单的 reject（同单二次响应由 ③ 覆盖）。
	if got := d.Dispatch(InboundCommand{Channel: "email_intake", Sender: "ops@corp.example", EscalationID: 43, Action: "reject", Actor: "bob"}); !got.Delivered {
		t.Fatalf("reject 应放行: %+v", got)
	}
	if got := d.Dispatch(InboundCommand{Channel: "feishu_ws", Sender: "ou_admin_1", EscalationID: 42, Action: "APPROVE", Actor: "alice"}); got.Delivered {
		t.Fatalf("大小写变体必须拒绝（二值白名单精确匹配）")
	}
	if got := d.Dispatch(InboundCommand{Channel: "feishu_ws", Sender: "ou_admin_1", EscalationID: 42, Action: "restart", Actor: "alice"}); got.Delivered {
		t.Fatalf("白名单外动作必须拒绝")
	}
	if lock.won[42] != "alice" || lock.won[43] != "bob" {
		t.Fatalf("生效裁决应留人留单，实际 %+v", lock.won)
	}
	if n := sink.count("bridge.dispatched", ""); n != 2 {
		t.Fatalf("放行应审计恰好两条 dispatched，实际 %d", n)
	}
}

// ── ③ 双响应单生效：锁竞争失败=丢弃+审计，respond 总调用数不变语义 ────────────

func TestBridgeDispatchDoubleRespondSingleEffect(t *testing.T) {
	sink := &auditSink{}
	lock := &firstResponderLock{won: map[int64]string{}}
	d := &Dispatcher{
		Channels: map[string][]string{"feishu_ws": {"ou_admin_1"}, "wecom": {"corr_wecom"}},
		Respond:  lock.respond,
		Audit:    sink.record,
	}
	cmdA := InboundCommand{Channel: "feishu_ws", Sender: "ou_admin_1", EscalationID: 9, Action: "approve", Actor: "alice"}
	cmdB := InboundCommand{Channel: "wecom", Sender: "corr_wecom", EscalationID: 9, Action: "reject", Actor: "mallory"}

	if got := d.Dispatch(cmdA); !got.Delivered {
		t.Fatalf("第一响应必须生效: %+v", got)
	}
	got := d.Dispatch(cmdB)
	if got.Delivered {
		t.Fatal("第二响应必须被丢弃（先响应锁）")
	}
	if !strings.Contains(got.Reason, "终态") {
		t.Fatalf("丢弃原因应携带已终态，实际 %q", got.Reason)
	}
	if n := sink.count("bridge.rejected", "respond_failed: 升级单 #9 已终态（先响应锁：第一个响应者的裁决生效）"); n != 1 {
		t.Fatalf("锁竞争失败应审计恰好一条，实际 %d", n)
	}
	if lock.won[9] != "alice" {
		t.Fatalf("生效裁决必须是第一个响应者，实际 %q", lock.won[9])
	}
}

// ── ④ 无凭据 Connect 明确报错（通道禁用，不静默重试）─────────────────────────

type credlessBridge struct{ name string }

func (b *credlessBridge) Name() string { return b.name }
func (b *credlessBridge) Connect(_ context.Context) error {
	return CredentialError(b.name)
}
func (b *credlessBridge) Poll(_ context.Context) ([]InboundCommand, error) { return nil, nil }
func (b *credlessBridge) Send(_ context.Context, _ OutboundMessage) error  { return nil }

func TestBridgeConnectNoCredentials(t *testing.T) {
	b := &credlessBridge{name: "feishu_ws"}
	err := b.Connect(context.Background())
	if !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("无凭据 Connect 必须返回 ErrNoCredentials，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "feishu_ws") {
		t.Fatalf("错误应携带通道名（不含凭据本身），实际 %q", err.Error())
	}
}

// ── ⑤ 断线退避指数：5 分钟硬上限 + Reset 归零 ────────────────────────────────

func TestBridgeBackoffCapAndReset(t *testing.T) {
	b := NewBackoff(time.Second, MaxReconnectBackoff)
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for i, w := range want {
		if got := b.Next(); got != w {
			t.Fatalf("第 %d 次退避应 %v，实际 %v", i+1, w, got)
		}
	}
	// 指数推进直到封顶 5 分钟。
	var last time.Duration
	for i := 0; i < 30; i++ {
		last = b.Next()
	}
	if last != MaxReconnectBackoff {
		t.Fatalf("退避应封顶 5 分钟，实际 %v", last)
	}
	b.Reset()
	if got := b.Next(); got != time.Second {
		t.Fatalf("Reset 后应从 base 重新起步，实际 %v", got)
	}
	// 超上限 max 参数被收口：首跳 1m 正常，指数推进后封顶 5 分钟。
	capped := NewBackoff(time.Minute, time.Hour)
	if got := capped.Next(); got != time.Minute {
		t.Fatalf("首跳应返回 base（1m < 5m 不截断），实际 %v", got)
	}
	if capped.max != MaxReconnectBackoff {
		t.Fatalf("超限 max 必须收口到 5 分钟，实际 %v", capped.max)
	}
	for i := 0; i < 10; i++ {
		if got := capped.Next(); got == MaxReconnectBackoff {
			return
		}
	}
	t.Fatal("指数推进 10 次内未触及 5 分钟封顶")
}
