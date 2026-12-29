package server

// 外部通道广播（0.15.19 飞书 + 0.15.20 企业微信/邮箱）：审批要素出向钩子。
//
// 架构：外部侧是【独立侧车】——飞书桥（feishu-bridge/，纯 WS 长连接客户端 +
// 出向 REST，回环监听唯一广播端点）与邮箱摄取（email-intake/，IMAP 轮询侧车）。
// reArtex 只在 ask pending 行落库后把审批要素异步扇出到已配置的目标：
//   ① 飞书桥：POST feishu_bridge_url（JSON 要素；桥渲染审批卡，文本命令裁决）
//   ② 企微群：POST wecom_webhook_url（群机器人 markdown 卡；裁决在审批页/飞书）
// 两目标相互独立、各自开关（settings 空=关闭）；裁决回调统一走既有
//   POST /api/intercept/pending/{id}/decide  {decision: allowed|denied}
// ——审批决策面零新增权限面（与审批页/群聊卡同一入口，SoD 口径不变）。
//
// 配置（settings KV，SQL/运维通道；空=该目标关闭）：
//   feishu_bridge_url    桥的接收端点
//   feishu_bridge_secret 共享口令（X-Bridge-Secret 头；桥侧校验）
//   wecom_webhook_url    企微群机器人 webhook（notify 系统的 wecom 渠道亦复用此形态）
// 凭据（飞书 app_id/secret、IMAP 口令、allowlist）只在侧车环境变量里——不进
// reArtex 进程、不进库、不进日志。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/events"
)

const (
	settingFeishuBridgeURL    = "feishu_bridge_url"
	settingFeishuBridgeSecret = "feishu_bridge_secret"
	settingWeComWebhookURL    = "wecom_webhook_url"
	channelBroadcastTimeout   = 5 * time.Second
	// TI-06 外部通道消费者名（domain_event_consumers 幂等台账键，全局唯一）。
	consumerApprovalBroadcast = "external_channels.approval_broadcast"
	consumerTaskInheritance   = "external_channels.task_inheritance"
	consumerExternalWakeup    = "external_channels.wakeup"
	// weComMarkdownLimit：企微群机器人 markdown content 硬上限 4096 字节
	// （超长整条被拒——与 notify/wecom.go 同一口径），广播卡按 3600 收紧留余量。
	weComCardLimit = 3600
	// inputPreviewLimit 是广播载荷里工具入参的截断点（审批卡要看得见上下文，
	// 但不整段灌给外部通道）。
	inputPreviewLimit = 1024
	// 外部通道目标白名单（ARCH-3.3）：订阅表按目标通道逐项校验，
	// 新增通道必须显式登记，绝不凭载荷字段动态放大扇出面。
	channelFeishu = "feishu"
	channelWeCom  = "wecom"
)

// P1-15 消费者错误分类：events.Dispatcher 对非 nil 返回不记消费台账并退避，
// 故「非法/不可重试」与「可重试失败」必须明确区分，绝不再 best-effort 返回 nil。
var (
	// errExternalChannelSkipped 标记非法事件订阅/载荷（不可重试）：包装
	// events.ErrSkip，Dispatcher 记台账跳过该消费者，不退避重投、不入 dead。
	errExternalChannelSkipped = fmt.Errorf("外部通道事件跳过（不可重试）: %w", events.ErrSkip)
	// errExternalChannelRetryable 标记可重试失败：设置读失败、组包失败、目标
	// 不可达或非 2xx，向上返回触发 Dispatcher 退避重投。
	errExternalChannelRetryable = errors.New("外部通道广播失败（可重试）")
)

// externalChannelSettingReader 是 settings 读取单点；测试可注入读失败以钉死
// fail-closed 与可重试错误语义，生产默认直读 settings KV。
var externalChannelSettingReader = func(pg *db.DB, key string) (string, bool, error) {
	return pg.GetSetting(key)
}

// externalChannelSubscription 是一条已登记的事件订阅（consumer, event type, channel）。
// 审批裁决面零新增权限面：这里只约束广播/通知出向，绝不触达裁决入口
// POST /api/intercept/pending/{id}/decide。
type externalChannelSubscription struct {
	consumer  string
	eventType string
	channel   string
}

// externalChannelSubscriptions 是外部通道事件订阅的单一真相源：
// 消费者名 + 事件类型 + 目标通道三元组必须在此登记，重复/未知一律拒绝。
var externalChannelSubscriptions = []externalChannelSubscription{
	{consumerApprovalBroadcast, events.EventApprovalAskBroadcast, channelFeishu},
	{consumerApprovalBroadcast, events.EventApprovalAskBroadcast, channelWeCom},
	{consumerTaskInheritance, events.EventTaskInheritanceLinked, channelFeishu},
	{consumerTaskInheritance, events.EventTaskInheritanceLinked, channelWeCom},
	{consumerExternalWakeup, events.EventIntentStateChanged, channelFeishu},
	{consumerExternalWakeup, events.EventIntentStateChanged, channelWeCom},
	{consumerExternalWakeup, events.EventTaskCreated, channelFeishu},
	{consumerExternalWakeup, events.EventTaskCreated, channelWeCom},
	{consumerExternalWakeup, events.EventExternalChannelWakeup, channelFeishu},
	{consumerExternalWakeup, events.EventExternalChannelWakeup, channelWeCom},
}

// validateExternalChannelRegistry 校验订阅表自身（启动期一次性）：
// 空值、非法目标通道、重复三元组一律拒绝，避免把重复消费者或错配通道接进派发器。
func validateExternalChannelRegistry() error {
	seen := make(map[externalChannelSubscription]bool, len(externalChannelSubscriptions))
	for _, sub := range externalChannelSubscriptions {
		if sub.consumer == "" || sub.eventType == "" {
			return fmt.Errorf("外部通道订阅缺 consumer 或 event_type: %+v", sub)
		}
		if sub.channel != channelFeishu && sub.channel != channelWeCom {
			return fmt.Errorf("外部通道订阅含未授权目标通道 %q", sub.channel)
		}
		if seen[sub] {
			return fmt.Errorf("外部通道重复订阅 %s|%s|%s", sub.consumer, sub.eventType, sub.channel)
		}
		seen[sub] = true
	}
	return nil
}

// isRegisteredExternalSubscription 报告 (consumer, eventType, channel) 是否已登记。
func isRegisteredExternalSubscription(consumer, eventType, channel string) bool {
	for _, sub := range externalChannelSubscriptions {
		if sub.consumer == consumer && sub.eventType == eventType && sub.channel == channel {
			return true
		}
	}
	return false
}

// validateExternalEventDelivery 在派发给外部通道前校验事件订阅合法性：
//   - 事件 envelope（EventID/Type/SchemaVersion v1/payload）必须合法；
//   - (consumer, event_type) 必须在已登记订阅表内且至少有一个授权通道；
//   - 载荷携带的 channel/targets 只能落在授权通道内（未授权通道拒绝）；
//   - 载荷夹带 decision（审批裁决字段）一律拒绝——裁决面零新增权限面。
func validateExternalEventDelivery(consumer string, ev events.DomainEvent) (bool, string) {
	if err := events.ValidateEvent(ev); err != nil {
		return false, "事件契约非法：" + err.Error()
	}
	var allowed []string
	for _, ch := range []string{channelFeishu, channelWeCom} {
		if isRegisteredExternalSubscription(consumer, ev.Type, ch) {
			allowed = append(allowed, ch)
		}
	}
	if len(allowed) == 0 {
		return false, fmt.Sprintf("未登记的事件订阅 %s|%s", consumer, ev.Type)
	}
	var payload map[string]any
	if err := json.Unmarshal(ev.Payload, &payload); err != nil {
		return false, "载荷非 JSON 对象"
	}
	if _, hasDecision := payload["decision"]; hasDecision {
		return false, "载荷含审批裁决字段 decision（裁决必须走单一入口）"
	}
	permitted := map[string]bool{}
	for _, ch := range allowed {
		permitted[ch] = true
	}
	checkTarget := func(v any) bool {
		s, ok := v.(string)
		return ok && permitted[strings.TrimSpace(s)]
	}
	if raw, ok := payload["channel"]; ok && !checkTarget(raw) {
		return false, fmt.Sprintf("未授权的目标通道 %v", raw)
	}
	if raw, ok := payload["target"]; ok && !checkTarget(raw) {
		return false, fmt.Sprintf("未授权的目标通道 %v", raw)
	}
	if raw, ok := payload["channels"].([]any); ok {
		for _, v := range raw {
			if !checkTarget(v) {
				return false, fmt.Sprintf("未授权的目标通道 %v", v)
			}
		}
	}
	return true, ""
}

// askBroadcast 是一次审批广播的要素（多目标共享同一份）。
type askBroadcast struct {
	PendingID int64           `json:"pending_id"`
	ConvID    int64           `json:"conv_id"`
	TaskID    string          `json:"task_id"`
	Agent     string          `json:"agent"`
	Tool      string          `json:"tool"`
	Reason    string          `json:"reason"`
	Input     json.RawMessage `json:"input"`
}

// externalChannelListener 是 SetAskListener 的实现：组装要素后交给 TI-06 事件流
// 异步扇出到所有已配置目标。广播是增值面——直接通道失败只记日志（事件消费者则
// 向上返回错误由 Dispatcher 退避重投，P1-15），不影响审批主链。
// 测试环境（Dispatcher 不后台轮询）保留直接扇出，保证既有同步语义不变。
func (s *Server) externalChannelListener(pendingID int64, convID int64, taskID, agentName, toolName string, input []byte, reason string) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	b := askBroadcast{
		PendingID: pendingID, ConvID: convID, TaskID: taskID,
		Agent: agentName, Tool: toolName, Reason: reason, Input: safeInputPreview(input),
	}
	if s.eventDispatcher != nil && !testing.Testing() {
		if err := s.emitApprovalBroadcastEvent(b); err != nil {
			// outbox 写入失败只记日志并退回直接广播，绝不阻塞审批主链。
			log.Printf("[channels] 审批广播事件入队失败（退回直接广播）pending=%d: %v", pendingID, err)
			s.broadcastApproval(b)
		}
		return
	}
	s.broadcastApproval(b)
}

// emitApprovalBroadcastEvent 把审批广播要素以确定性 event_id 落入 outbox，由
// consumerApprovalBroadcast 经 Dispatcher 消费（EnqueueEvent 同走 enqueueEventTx
// 消毒门，生产方无法绕过）。
func (s *Server) emitApprovalBroadcastEvent(b askBroadcast) error {
	payload, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, _, err = s.m.pg.EnqueueEvent(&db.DomainEventRecord{
		EventID: fmt.Sprintf("approval:ask:%d", b.PendingID),
		Type:    events.EventApprovalAskBroadcast,
		Payload: payload,
	})
	return err
}

// broadcastApproval 是审批主链旁的同步直接广播：失败只记日志，绝不阻塞审批主链。
func (s *Server) broadcastApproval(b askBroadcast) {
	if err := s.broadcastApprovalErr(b); err != nil {
		log.Printf("[channels] 审批广播失败（直接通道 best-effort）pending=%d: %v", b.PendingID, err)
	}
}

// broadcastApprovalErr 扇出审批要素到所有已配置目标，任一目标失败都向上返回
// error 供事件消费者触发退避；设置读失败仍 fail-closed（按未配置跳过该目标），
// 重定向闸与凭据脱敏沿用 postExternalErr 既有实现。
func (s *Server) broadcastApprovalErr(b askBroadcast) error {
	pendingID := b.PendingID
	var errs []error
	// ① 飞书桥（JSON 要素；空 URL=关闭）。
	u, err := s.settingValueError(settingFeishuBridgeURL)
	if err != nil {
		errs = append(errs, err)
	} else if u = strings.TrimSpace(u); u != "" {
		secret, err := s.settingValueError(settingFeishuBridgeSecret)
		if err != nil {
			errs = append(errs, err)
		} else {
			body, err := json.Marshal(b)
			if err != nil {
				errs = append(errs, fmt.Errorf("飞书广播组包失败 pending=%d: %v", pendingID, err))
			} else if err := s.postExternalErr(u, secret, body, "feishu", pendingID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// ② 企微群机器人（markdown 卡；空 URL=关闭）。
	hook, err := s.settingValueError(settingWeComWebhookURL)
	if err != nil {
		errs = append(errs, err)
	} else if hook = strings.TrimSpace(hook); hook != "" {
		body, err := json.Marshal(map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"content": weComApprovalCard(b)},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("企微广播组包失败 pending=%d: %v", pendingID, err))
		} else if err := s.postExternalErr(hook, "", body, "wecom", pendingID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// safeInputPreview 把工具入参转成永远合法的 json.RawMessage。
// 短且本身是合法 JSON 时原样透传（保持桥侧的 JSON 对象展示形态）；超长或非法
// 入参按 UTF-8 rune 边界截断后由 json.Marshal 编码为 JSON 字符串，
// 绝不把半截字节切片塞进 RawMessage（否则 json.Marshal 失败导致两路广播静默全丢）。
func safeInputPreview(input []byte) json.RawMessage {
	if len(input) <= inputPreviewLimit && json.Valid(input) {
		return json.RawMessage(input)
	}
	encoded, err := json.Marshal(truncateUTF8Bytes(string(input), inputPreviewLimit))
	if err != nil {
		return json.RawMessage("null")
	}
	return encoded
}

// truncateUTF8Bytes 按 UTF-8 rune 边界把 s 截到不超过 limit 字节，避免中文/转义劈开。
func truncateUTF8Bytes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// weComApprovalCard 渲染企微 markdown 审批卡（4096 字节内收紧）。
func weComApprovalCard(b askBroadcast) string {
	preview := strings.TrimSpace(string(b.Input))
	if len(preview) > 600 {
		preview = truncateUTF8Bytes(preview, 600) + " …"
	}
	card := "**[reArtex 审批待决 #" + itoa64c(b.PendingID) + "]**\n" +
		"> 任务：`" + b.TaskID + "`　执行体：`" + b.Agent + "`\n" +
		"> 工具：`" + b.Tool + "`\n" +
		"> 原因：" + b.Reason + "\n" +
		"> 入参预览：\n> ```" + preview + "```\n" +
		"> 裁决请到平台「审批」页（或已配置的飞书命令通道）。"
	if len(card) > weComCardLimit {
		card = truncateUTF8Bytes(card, weComCardLimit)
	}
	return card
}

// itoa64c 是广播卡用的 int64→string。
func itoa64c(n int64) string {
	return strconv.FormatInt(n, 10)
}

// settingValueError 现取 settings（每条广播各取一次：键值少、热改即刻生效）。
// 读失败原样返回 error：调用方 fail-closed 不广播，事件消费者向上返回触发退避。
func (s *Server) settingValueError(key string) (string, error) {
	if s.m == nil || s.m.pg == nil {
		return "", nil
	}
	v, ok, err := externalChannelSettingReader(s.m.pg, key)
	if err != nil {
		return "", fmt.Errorf("读取设置 %s 失败: %s", key, redactExternalURLsInText(err.Error()))
	}
	if !ok {
		return "", nil
	}
	return v, nil
}

// settingValue 保留直接广播路径的 fail-closed 口径：读失败按「未配置」处理，
// 不向可能错配的目标广播，不破坏审批主链，但错误必须可观测。
func (s *Server) settingValue(key string) string {
	v, err := s.settingValueError(key)
	if err != nil {
		log.Printf("[channels] 读取设置 %s 失败（按未配置处理，跳过该目标广播）: %v", key, err)
		return ""
	}
	return v
}

// externalChannelClient 是外部通道广播专用客户端。http.DefaultClient 默认对任意
// 3xx 复制自定义头（含 X-Bridge-Secret），且不拦跨主机/https→http 降级，等于把
// 共享口令交给重定向目标。这里与 notify/http.go 同口径收紧：限跳数、仅同 host、
// 拒 https→非 https 降级，非 https 目标剥离凭据头。
// 飞书桥是回环侧车（127.0.0.1），故不挂阻断环回的拨号守卫，以免打断既有桥接功能。
var externalChannelClient = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("重定向次数过多")
		}
		if len(via) > 0 {
			first := via[0].URL
			if req.URL.Host != first.Host {
				return fmt.Errorf("拒绝跨主机重定向（%s → %s）", first.Host, req.URL.Host)
			}
			if strings.EqualFold(first.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("拒绝协议降级重定向（%s → %s，凭据不得降级到明文）", first.Scheme, req.URL.Scheme)
			}
			if !strings.EqualFold(req.URL.Scheme, "https") && req.Header != nil {
				req.Header.Del("X-Bridge-Secret")
				req.Header.Del("Authorization")
				req.Header.Del("Proxy-Authorization")
				req.Header.Del("X-API-Key")
			}
		}
		return nil
	},
}

// postExternal 直接通道出向：失败只记日志（增值面不为外部通道买单）。
func (s *Server) postExternal(target, secret string, body []byte, label string, pendingID int64) {
	if err := s.postExternalErr(target, secret, body, label, pendingID); err != nil {
		log.Printf("[channels] %v", err)
	}
}

// postExternalErr 统一出向：http(s) scheme 强制（防误配成非 http 面）、共享口令
// 可选、重定向闸、有界超时、凭据脱敏；失败向上返回供事件消费者触发退避。
// 所有错误文本在返回前脱敏，绝不把企微 ?key= 或飞书桥凭据写进 last_error。
func (s *Server) postExternalErr(target, secret string, body []byte, label string, pendingID int64) error {
	target = strings.TrimSpace(target)
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		return fmt.Errorf("[channels] %s 目标 URL 非法（必须是 http/https，当前 %s）", label, redactExternalURL(target))
	}
	ctx, cancel := context.WithTimeout(context.Background(), channelBroadcastTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		// url.Parse 错误文本会回显完整地址（含企微 ?key= 等凭据），必须脱敏。
		return fmt.Errorf("[channels] %s 广播请求构造失败 pending=%d: %s", label, pendingID, redactExternalTransportError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("X-Bridge-Secret", secret)
	}
	resp, err := externalChannelClient.Do(req)
	if err != nil {
		// 不吞掉错误本身，但绝不把 *url.Error 里的完整 URL（企微 key、飞书桥
		// URL 凭据）落进日志或 last_error；与 notify/http.go 同口径。
		return fmt.Errorf("[channels] %s 广播失败 pending=%d（侧车未启动/网络不可达）: %s", label, pendingID, redactExternalTransportError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("[channels] %s 广播被拒 pending=%d: http %d", label, pendingID, resp.StatusCode)
	}
	return nil
}

// redactExternalURL 把外部通道地址压成「scheme://host/…」，只保留 scheme 与 host。
// 与 notify/http.go 的 redactRequestTarget 同一粗暴口径：企微凭据在 query
// （?key=xxx）、飞书桥凭据可能在路径末段、URL 也可能带 userinfo，任何「只删 query」
// 的精细脱敏都会漏掉其中一家；不可解析时返回固定占位符，绝不回显原始串。
func redactExternalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "[REDACTED]"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// redactExternalTransportError 剥掉传输层错误中的完整地址后返回可记日志的文本。
// http.Client.Do 返回 *url.Error，其 Error() 形如 `Post "完整URL": 底层错误`；
// 这里显式拆出 Op/URL/Err，绕开 Error() 对原始 URL 的回显，并对非结构化错误
// 的正文兜底扫描 http(s) 地址，保证错误原因不丢、凭据不进日志。
func redactExternalTransportError(err error) string {
	if err == nil {
		return ""
	}
	var uerr *url.Error
	if errors.As(err, &uerr) {
		op := uerr.Op
		if op == "" {
			op = "请求失败"
		}
		target := "[REDACTED]"
		if uerr.URL != "" {
			target = redactExternalURL(uerr.URL)
		}
		cause := "[REDACTED]"
		if uerr.Err != nil {
			cause = redactExternalTransportError(uerr.Err)
		}
		return fmt.Sprintf("%s %s: %s", op, target, cause)
	}
	return redactExternalURLsInText(err.Error())
}

// redactExternalURLsInText 把错误文本里出现的 http(s) 地址替换成脱敏形态，
// 兜底第三方库自定义错误、重定向策略错误等拿不到结构化字段的场景。
func redactExternalURLsInText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		rest := s[i:]
		if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") {
			end := len(rest)
			if j := strings.IndexAny(rest, " \t\n\"'"); j >= 0 {
				end = j
			}
			b.WriteString(redactExternalURL(rest[:end]))
			i += end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// putExternalChannelURL 是 settings PUT 面的 URL 归一（http(s) 强制 + 去尾斜杠；
// 空串=显式关闭该目标）。供 server.go 的 settings 处理器与广播面共用同一校验。
func putExternalChannelURL(pg *db.DB, key, raw string) error {
	u := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if u != "" {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return fmt.Errorf("%s 需以 http:// 或 https:// 开头（或留空关闭）", key)
		}
		// AMBER-URL-GUARD-1：前缀合法不代表 URL 可解析（如 "http://[::1"），
		// 写入前用 url.ParseRequestURI + Host 拦住，避免下游 NewRequest 失败崩溃。
		parsed, err := url.ParseRequestURI(u)
		if err != nil || parsed.Host == "" {
			return fmt.Errorf("%s 不是合法的 http(s) URL（含主机）", key)
		}
	}
	return pg.SetSetting(key, u)
}

// consumeApprovalBroadcast 消费审批广播事件：仅做外部通道增值扇出，不触及裁决面
// （SoD 权限面零新增）。非法载荷返回跳过标记，广播失败返回可重试错误，绝不吞错。
func (s *Server) consumeApprovalBroadcast(_ context.Context, ev events.DomainEvent) error {
	if ok, reason := validateExternalEventDelivery(consumerApprovalBroadcast, ev); !ok {
		log.Printf("[channels] 拒绝非法事件订阅 %s: %s", ev.EventID, reason)
		return fmt.Errorf("%w: %s", errExternalChannelSkipped, reason)
	}
	var b askBroadcast
	if err := json.Unmarshal(ev.Payload, &b); err != nil {
		log.Printf("[events] 审批广播事件 %s 载荷非法（跳过，不记消费台账）: %v", ev.EventID, err)
		return fmt.Errorf("%w: 审批广播事件 %s 载荷非法: %v", errExternalChannelSkipped, ev.EventID, err)
	}
	if err := s.broadcastApprovalErr(b); err != nil {
		return fmt.Errorf("%w: %w", errExternalChannelRetryable, err)
	}
	return nil
}

// consumeTaskInheritance 消费任务继承事件（email-intake/外部通道的继承广播）。
func (s *Server) consumeTaskInheritance(_ context.Context, ev events.DomainEvent) error {
	if ok, reason := validateExternalEventDelivery(consumerTaskInheritance, ev); !ok {
		log.Printf("[channels] 拒绝非法事件订阅 %s: %s", ev.EventID, reason)
		return fmt.Errorf("%w: %s", errExternalChannelSkipped, reason)
	}
	var p struct {
		TaskID       int64 `json:"task_id"`
		SourceTaskID int64 `json:"source_task_id"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		log.Printf("[events] 任务继承事件 %s 载荷非法（跳过，不记消费台账）: %v", ev.EventID, err)
		return fmt.Errorf("%w: 任务继承事件 %s 载荷非法: %v", errExternalChannelSkipped, ev.EventID, err)
	}
	if err := s.broadcastChannelNoteErr("任务继承",
		"任务 #"+itoa64c(p.TaskID)+" 继承源任务 #"+itoa64c(p.SourceTaskID)); err != nil {
		return fmt.Errorf("%w: %w", errExternalChannelRetryable, err)
	}
	return nil
}

// consumeExternalWakeup 消费意图跃迁/建任务/外部通道唤醒事件，向外通道播报。
func (s *Server) consumeExternalWakeup(_ context.Context, ev events.DomainEvent) error {
	if ok, reason := validateExternalEventDelivery(consumerExternalWakeup, ev); !ok {
		log.Printf("[channels] 拒绝非法事件订阅 %s: %s", ev.EventID, reason)
		return fmt.Errorf("%w: %s", errExternalChannelSkipped, reason)
	}
	var p map[string]any
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		log.Printf("[events] 外部通道唤醒事件 %s 载荷非法（跳过，不记消费台账）: %v", ev.EventID, err)
		return fmt.Errorf("%w: 外部通道唤醒事件 %s 载荷非法: %v", errExternalChannelSkipped, ev.EventID, err)
	}
	detail := "事件 " + ev.Type + " / " + ev.EventID
	if v, ok := p["task_id"]; ok {
		detail += " / task=" + fmt.Sprint(v)
	}
	if from, ok := p["from"]; ok {
		detail += " / " + fmt.Sprint(from) + "→" + fmt.Sprint(p["to"])
	}
	if err := s.broadcastChannelNoteErr("外部通道唤醒", detail); err != nil {
		return fmt.Errorf("%w: %w", errExternalChannelRetryable, err)
	}
	return nil
}

// broadcastChannelNote 直接通道的轻量通知：失败只记日志。
func (s *Server) broadcastChannelNote(title, detail string) {
	if err := s.broadcastChannelNoteErr(title, detail); err != nil {
		log.Printf("[channels] 外部通道通知失败（直接通道 best-effort）: %v", err)
	}
}

// broadcastChannelNoteErr 向已配置外部通道发一条轻量通知，任一目标失败向上返回
// 供事件消费者触发退避。设置读失败按未配置处理（fail-closed），URL scheme /
// 重定向闸 / 错误文本脱敏全部复用 postExternalErr。
func (s *Server) broadcastChannelNoteErr(title, detail string) error {
	var errs []error
	if u, err := s.settingValueError(settingFeishuBridgeURL); err != nil {
		errs = append(errs, err)
	} else if u = strings.TrimSpace(u); u != "" {
		secret, err := s.settingValueError(settingFeishuBridgeSecret)
		if err != nil {
			errs = append(errs, err)
		} else {
			body, err := json.Marshal(map[string]any{
				"type": "note", "title": title, "detail": detail,
			})
			if err != nil {
				errs = append(errs, fmt.Errorf("飞书通知组包失败: %v", err))
			} else if err := s.postExternalErr(u, secret, body, "feishu-note", 0); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if hook, err := s.settingValueError(settingWeComWebhookURL); err != nil {
		errs = append(errs, err)
	} else if hook = strings.TrimSpace(hook); hook != "" {
		content := "**[" + title + "]**\n> " + detail
		if len(content) > weComCardLimit {
			content = truncateUTF8Bytes(content, weComCardLimit)
		}
		body, err := json.Marshal(map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"content": content},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("企微通知组包失败: %v", err))
		} else if err := s.postExternalErr(hook, "", body, "wecom-note", 0); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// wireExternalChannels 装配广播钩子与 TI-06 事件消费者（server 启动时调用一次）。
// task_id 只作展示要素透传；pending 行本体仍以 pending_id 为唯一句柄（裁决回调
// 解码用它）。审批裁决面零新增权限面；消费者失败返回 Dispatcher 触发退避（P1-15），
// 不阻塞审批主链。ARCH-3.3：订阅表先自检（重复/非法通道拒绝装配），
// sync.Once 防重复装配。
func (s *Server) wireExternalChannels() {
	s.channelsWireMu.Lock()
	defer s.channelsWireMu.Unlock()
	if s.channelsWired {
		return
	}
	if s.m == nil || s.m.interceptor == nil || s.m.pg == nil {
		return // 依赖未就绪：不置 wired，启动后续调用可重试装配
	}
	if err := validateExternalChannelRegistry(); err != nil {
		log.Printf("[channels] 外部通道订阅表校验失败，拒绝装配: %v", err)
		return
	}
	s.m.interceptor.SetAskListener(s.externalChannelListener)
	d := events.NewDispatcher(s.m.pg, events.DispatcherOptions{})
	register := func(name string, types []string, fn events.EventHandler) {
		// 只允许注册订阅表内已登记的事件类型，禁止通配（空 types = 全类型）。
		if len(types) == 0 {
			log.Printf("[channels] 拒绝通配订阅 %s（必须逐项登记事件类型）", name)
			return
		}
		for _, t := range types {
			if !isRegisteredExternalSubscription(name, t, channelFeishu) {
				log.Printf("[channels] 拒绝未登记的消费者订阅 %s|%s", name, t)
				return
			}
		}
		if err := d.RegisterConsumer(name, types, fn); err != nil {
			log.Printf("[events] 注册消费者 %s 失败: %v", name, err)
		}
	}
	register(consumerApprovalBroadcast, []string{events.EventApprovalAskBroadcast}, s.consumeApprovalBroadcast)
	register(consumerTaskInheritance, []string{events.EventTaskInheritanceLinked}, s.consumeTaskInheritance)
	register(consumerExternalWakeup, []string{
		events.EventIntentStateChanged, events.EventTaskCreated, events.EventExternalChannelWakeup,
	}, s.consumeExternalWakeup)
	s.eventDispatcher = d
	s.channelsWired = true
}

// Stop 停止 TI-06 事件派发器并等待其轮询退出（server 关闭期 best-effort）。
func (s *Server) Stop() {
	if s == nil || s.eventDispatcher == nil {
		return
	}
	s.eventDispatcher.Stop()
}
