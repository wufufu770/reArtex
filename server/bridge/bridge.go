// Package bridge 是零端口升级桥接（D-14-W1，0.15.160）。
//
// 通道定位铁律（写死，不因任何需求放松）：桥接只做「人工收通知、对某次升级/
// 异常点批准或拒绝」——不是反向 shell、不是命令执行通道、不是通用转发。任何
// 入站指令只能落到 Dispatch 这一个出口；Dispatch 只认 approve/reject 两个语义
// 动词并必须绑定有效升级单（escalation_id = cannot_judge_safely 异常 id），
// 其余语义内容一律丢弃+审计，绝不产生命令执行痕迹。
//
// 零端口纪律：本机主动向外建连（WebSocket/IMAP 长轮询，W2/W3 落地），不监听
// 不开洞。凭据只从 env/secret 文件读（人工决策 #4），无凭据时通道 Connect 返回
// ErrNoCredentials 并保持禁用。
//
// Dispatch 唯一出口的处理序（卡面）：验签（allowlist 发件人）→升级 ID 有效性
// →原子先响应锁（D-11-W4 RespondTierCEscalation 的 DB CAS，含 ExceptionCenter
// 终态落库）→任一步失败即丢弃+审计。先响应锁本体在 server 包由
// TestTierCDoubleRespondSingleEffect 钉死；本包用注入函数消费它，并在锁竞争
// 失败（已终态）时丢弃+审计，绝无第二条执行路径。
//
// server → bridge 通过注入函数解耦（避免 import 环）：Respond 即
// Engine.RespondTierCEscalation，Audit 落 pg.AppendAuditEvent。

package bridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrNoCredentials 是通道无凭据时 Connect 的明确错误（W1 骨架：各通道实现
// W2/W3 再接；无凭据通道必须保持禁用，绝不静默重试）。
var ErrNoCredentials = errors.New("bridge: 通道凭据未配置（env/secret 文件），通道保持禁用")

// MaxReconnectBackoff 是断线重连退避的硬上限（卡面⑤：5 分钟）。
const MaxReconnectBackoff = 5 * time.Minute

// Bridge 是一条入站/出站通道的最小接口（卡面：Name/Connect/Poll/Send）。
// 实现铁律：Connect 由本机主动向外建连；Poll 只拉取消息，绝不在通道层解析
// 出「动作」以外的语义（解析出的必须是 InboundCommand，交 Dispatch 裁决）。
type Bridge interface {
	Name() string
	// Connect 建立出站长连（无凭据返回 ErrNoCredentials）。
	Connect(ctx context.Context) error
	// Poll 拉取一批入站原始指令（只拉不裁决；裁决唯一出口是 Dispatch）。
	Poll(ctx context.Context) ([]InboundCommand, error)
	// Send 外发通知/卡片（W2/W3 起优先复用 notify/ 既有通道，凭据掩码回显）。
	Send(ctx context.Context, msg OutboundMessage) error
}

// InboundCommand 是入站指令的白名单语义形态：只有这五个字段，通道解析层
// 不得把其他内容（自由文本/shell 语句）带进来。
type InboundCommand struct {
	Channel      string // 通道名（feishu_ws/wecom/email_intake…，须在注册表内）
	Sender       string // 发件人标识（allowlist 校验对象）
	EscalationID int64  // 升级单 id（cannot_judge_safely 异常 id；<=0 一律丢弃）
	Action       string // 只接受 approve / reject 二值
	Actor        string // 响应人（审计留人；空一律丢弃）
}

// OutboundMessage 是外发消息的最小形态（内容走 notify/ 既有渲染与掩码）。
type OutboundMessage struct {
	EscalationID int64
	Subject      string
	Body         string
}

// DispatchResult 是一次 Dispatch 的裁决回执（丢弃也留原因，可回放）。
type DispatchResult struct {
	Delivered bool
	Reason    string
}

// Dispatcher 是入站指令的唯一裁决出口。字段全部注入（server 侧装配），
// 本包不 import server（防 import 环）。
type Dispatcher struct {
	// Channels 是通道名 → 发件人 allowlist。通道不在表内 = 未启用。
	Channels map[string][]string
	// Respond 即 D-11-W4 的 Engine.RespondTierCEscalation（原子先响应锁 +
	// ExceptionCenter 终态落库 + approve 授权/恢复 / deny 保持暂停）。
	// 锁竞争失败返回含「终态」的错误。
	Respond func(escalationID int64, approve bool, responder string) error
	// Audit 是审计汇（server 侧落 pg.AppendAuditEvent）。event 为
	// bridge.dispatched / bridge.rejected；reason 为拒绝原因；cmd 只带白名单
	// 语义字段（绝不携带原始自由文本——shell 语句等不入审计）。
	Audit func(event, reason string, cmd InboundCommand)
}

// Dispatch 是唯一出口：验签→动作白名单→升级 ID 有效性→原子先响应锁。
// 任一步失败即丢弃+审计，返回回执；绝不执行任何其他动作。
func (d *Dispatcher) Dispatch(cmd InboundCommand) DispatchResult {
	allow, ok := d.Channels[cmd.Channel]
	if !ok {
		return d.reject(cmd, "channel_not_allowed")
	}
	if !senderAllowed(allow, cmd.Sender) {
		// 拒绝路径①：非 allowlist 发件人。
		return d.reject(cmd, "sender_not_allowed")
	}
	// 拒绝路径②：action 只接受 approve/reject 二值——任意 shell 命令内容在
	// 这里就被白名单挡下，绝无执行面。
	if cmd.Action != "approve" && cmd.Action != "reject" {
		return d.reject(cmd, "action_not_allowed")
	}
	// 拒绝路径③：无有效 escalation_id。
	if cmd.EscalationID <= 0 {
		return d.reject(cmd, "missing_escalation_id")
	}
	if cmd.Actor == "" {
		return d.reject(cmd, "missing_actor")
	}
	if d.Respond == nil {
		return d.reject(cmd, "respond_unwired")
	}
	if err := d.Respond(cmd.EscalationID, cmd.Action == "approve", cmd.Actor); err != nil {
		// 先响应锁竞争失败（已终态）或 DB 故障：丢弃+审计，不重试、无旁路。
		return d.reject(cmd, "respond_failed: "+err.Error())
	}
	if d.Audit != nil {
		d.Audit("bridge.dispatched", "", cmd)
	}
	return DispatchResult{Delivered: true}
}

func (d *Dispatcher) reject(cmd InboundCommand, reason string) DispatchResult {
	if d.Audit != nil {
		d.Audit("bridge.rejected", reason, cmd)
	}
	return DispatchResult{Delivered: false, Reason: reason}
}

func senderAllowed(allow []string, sender string) bool {
	for _, s := range allow {
		if s == sender && sender != "" {
			return true
		}
	}
	return false
}

// Backoff 是断线重连的指数退避（卡面⑤骨架）：base 起、每次翻倍、硬上限
// MaxReconnectBackoff（5 分钟）；连接成功后 Reset 归零。
type Backoff struct {
	mu   sync.Mutex
	base time.Duration
	max  time.Duration
	n    int
}

// NewBackoff 构造退避器；max 超过硬上限时按硬上限收口。
func NewBackoff(base, max time.Duration) *Backoff {
	if base <= 0 {
		base = time.Second
	}
	if max <= 0 || max > MaxReconnectBackoff {
		max = MaxReconnectBackoff
	}
	return &Backoff{base: base, max: max}
}

// Next 返回下一次重连等待并推进指数。
func (b *Backoff) Next() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.base << uint(b.n)
	if d > b.max || d <= 0 {
		d = b.max
	}
	b.n++
	return d
}

// Reset 连接成功后归零。
func (b *Backoff) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n = 0
}

// CredentialError 生成带通道名的无凭据错误（错误信息不含凭据本身）。
func CredentialError(channel string) error {
	return fmt.Errorf("%w: channel=%s", ErrNoCredentials, channel)
}
