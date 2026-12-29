package traffic

// 出网目的地治理（写侧）。
//
// 读侧有 ScopeGate（能读哪些 host 的流量），写侧是本文件：能【访问】哪些主机。
// 两者今天同源（任务的 scope 主机集），但语义相反 —— 读侧放宽不该连带放宽写侧，
// 所以各自留一个接口。
//
// 三段判据，任何一段拒绝即拒绝：
//  1. 目的地主机名能不能解析出来（解析不出就拒绝）；
//  2. 目的地在不在本次请求所属任务的范围内（不在就拒绝）；
//  3. 目的地主机名本身是否落在 netguard 的段规则内（IP 字面量 / localhost）。
//
// 第 2 段的范围来自平台唯一的范围判定入口（db.DB.TrafficScopeHosts →
// AssetStore.ScopeFragmentFor），不在这里另写一套 scope 判定，也不做全局资产
// 查询 —— 全局查询会把范围外资产的存在性漏出去，那正是读侧范围隔离要防的事。

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/netguard"
	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// EgressPolicy 是录制代理的出网策略：与 reArtex 自定义工具同一套 netguard 策略
// 类型、同一套判据，只是逃生口独立。
//
// 为什么逃生口独立：录制代理跑在平台进程里，agent 侧的逃生口是给 agent 的子进程
// 用的。两者共用一个名字，任何一处为图方便把它打开，录制代理的目的地守卫就会跟
// 着一起消失 —— 那正是「虚假安全感」。
var EgressPolicy = netguard.Policy{
	Name:              "录制代理出网",
	AllowPrivate:      true,
	EscapeEnv:         "ARTEX_TRAFFIC_EGRESS_ALLOW_LOCAL",
	LoopbackEscapeEnv: "ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK",
}

// EgressDecision 是一次出网判定的结论。
type EgressDecision struct {
	TaskID     int64  `json:"task_id"`
	Attributed bool   `json:"attributed"`
	Host       string `json:"host"`
	URL        string `json:"url"`
	Method     string `json:"method"`
	Allowed    bool   `json:"allowed"`
	Reason     string `json:"reason"`
	// ReasonCode 是拒绝原因的稳定机器码（reason 是给人看的文案）。
	// 取值：host_unparsable / unattributed / scope_not_wired / scope_unavailable /
	// scope_deny / blocked_address / localhost / port_not_allowed。
	ReasonCode string `json:"reason_code,omitempty"`
}

// EgressScope 判定「任务可以出网访问哪些目的地主机」，并把被拦下的判定记进审计链。
type EgressScope interface {
	// EgressHosts 返回任务 taskID 的目的地主机允许集（域名或 IP，不含端口）。
	// 返回 error 表示判定不可用 —— 调用方必须拒绝（fail-closed）。
	EgressHosts(ctx context.Context, taskID int64) ([]string, error)
	// RecordEgressDecision 把一次被拦下的出网判定写进平台的审计链。
	RecordEgressDecision(ctx context.Context, d EgressDecision) error
}

// DBEgressScope 是平台接线用的实现：允许集来自平台唯一的范围判定入口
// （db.DB.TrafficScopeHosts），判定留痕走平台的审计链（db.DB.AppendAuditEvent）。
type DBEgressScope struct{ PG *db.DB }

// EgressHosts implements EgressScope.
func (g DBEgressScope) EgressHosts(ctx context.Context, taskID int64) ([]string, error) {
	if g.PG == nil {
		return nil, errors.New("出网范围判定未接线")
	}
	return g.PG.TrafficScopeHosts(taskID)
}

// RecordEgressDecision implements EgressScope.
func (g DBEgressScope) RecordEgressDecision(ctx context.Context, d EgressDecision) error {
	if g.PG == nil {
		return errors.New("出网判定留痕未接线")
	}
	_, err := g.PG.AppendAuditEvent(db.AuditEvent{
		Actor:    "traffic-proxy",
		ToolName: "egress",
		Action:   "deny",
		Reason:   d.Reason,
		Payload:  d.auditPayload(),
	})
	return err
}

var (
	// auditURLRe 抓 reason 文本里可能夹带的 http(s) 地址。
	auditURLRe = regexp.MustCompile(`(?i)https?://[^\s"'<>（）「」『』，,;；。]+`)
	// auditCredQueryRe 兜底抹掉凭据查询参数（防御纵深，覆盖未带 scheme 的串）。
	auditCredQueryRe = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|access[_-]?token|token|secret|password|passwd|pwd|auth|sig|signature)=)[^&\s"'<>]+`)
)

// auditSafeURL 剥掉 URL 的 userinfo / query / fragment，只留 scheme + host + path；
// 不可解析时 fail-closed 返回 [REDACTED]。只用于审计链，不改流量取证录制正文。
func auditSafeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[REDACTED]"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// auditRedactURL 对空 URL 保持空串，其余走 auditSafeURL。
func auditRedactURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return auditSafeURL(raw)
}

// auditRedactReason 在保留「[agent 出网] …」等前缀语义与人类说明的前提下，
// 脱敏 reason 中夹带的 URL（含 userinfo/query/fragment）与凭据查询参数。
func auditRedactReason(reason string) string {
	clean := auditURLRe.ReplaceAllStringFunc(reason, func(raw string) string {
		trimmed := strings.TrimRight(raw, ".,;:!?)】）」』")
		return auditSafeURL(trimmed) + raw[len(trimmed):]
	})
	return auditCredQueryRe.ReplaceAllString(clean, "${1}***")
}

// auditPayload 是判定进审计链的 JSON 形态：reason_code 与 reason 并存，
// 前者供机器聚合、后者给人读；url 与 reason 均经脱敏，凭据不落审计链。
func (d EgressDecision) auditPayload() []byte {
	payload, err := json.Marshal(map[string]any{
		"task_id":     d.TaskID,
		"attributed":  d.Attributed,
		"host":        d.Host,
		"url":         auditRedactURL(d.URL),
		"method":      d.Method,
		"allowed":     d.Allowed,
		"reason":      auditRedactReason(d.Reason),
		"reason_code": d.ReasonCode,
	})
	if err != nil {
		return []byte("{}")
	}
	return payload
}

// egressScopeHolder 装出网范围判定。用指针容器是为了能原子替换。
type egressScopeHolder struct{ scope EgressScope }

// egressTaskKey 是请求上下文里携带任务身份的 key（仅本包内使用）。
type egressTaskKey struct{}

// withEgressTask 把任务号放进 ctx，供 AllowHostFunc 读取。
func withEgressTask(ctx context.Context, taskID int64) context.Context {
	return context.WithValue(ctx, egressTaskKey{}, taskID)
}

// egressTaskFrom 从 ctx 取任务号（0 = 无身份）。
func egressTaskFrom(ctx context.Context) int64 {
	id, _ := ctx.Value(egressTaskKey{}).(int64)
	return id
}

// egressHostsCacheTTL 是任务允许集的缓存时长。
//
// 为什么要缓存：允许集来自范围查询（资产 × task_scope 的连接），每个请求打一次
// 库会把代理拖垮。P2-2：server 侧 DeleteTaskScope 不经本包的 InvalidateEgressHosts，
// 故缓存代际压到 1s，把撤权后的滞后窗口收窄（失败仍 fail-closed）。
const egressHostsCacheTTL = 1 * time.Second

// egressHostsEntry 是一条缓存的允许集。
type egressHostsEntry struct {
	hosts    []string
	expireAt time.Time
}

// egressHostsCache 是「任务 → 目的地允许集」的短期缓存。
type egressHostsCache struct {
	mu      sync.Mutex
	entries map[int64]egressHostsEntry
}

const egressHostsCacheMaxEntries = 4096

func (c *egressHostsCache) get(taskID int64) ([]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[taskID]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.expireAt) {
		delete(c.entries, taskID) // P2-20：过期即删，不永久堆积
		return nil, false
	}
	return e.hosts, true
}

func (c *egressHostsCache) put(taskID int64, hosts []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[int64]egressHostsEntry{}
	}
	if len(c.entries) >= egressHostsCacheMaxEntries {
		now := time.Now()
		for k, e := range c.entries {
			if now.After(e.expireAt) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= egressHostsCacheMaxEntries {
			for k := range c.entries {
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[taskID] = egressHostsEntry{hosts: hosts, expireAt: time.Now().Add(egressHostsCacheTTL)}
}

func (c *egressHostsCache) invalidate(taskID int64) {
	c.mu.Lock()
	delete(c.entries, taskID)
	c.mu.Unlock()
}

// 运行中的录制代理实例 → 允许集失效回调（Open 注册、Close 注销）。
var egressInvalidators sync.Map

func registerEgressInvalidator(t *Traffic) {
	egressInvalidators.Store(t, func(taskID int64) { t.egressCache.invalidate(taskID) })
}

func unregisterEgressInvalidator(t *Traffic) {
	egressInvalidators.Delete(t)
}

// InvalidateEgressHosts 在任务范围/资产刚被写入后主动清空该任务的允许集缓存。
//
// EGRESS-CACHE-INVALIDATE-1：只清缓存、不改任何 allow/deny 判定——下一次出网
// 仍按 ScopeFragmentFor 重新计算；消除 insert_assets 后 10s 内的假 scope_deny。
func InvalidateEgressHosts(taskID int64) {
	if taskID <= 0 {
		return
	}
	egressInvalidators.Range(func(_, fn any) bool {
		fn.(func(int64))(taskID)
		return true
	})
}

// egressSecret 是签发出网身份令牌的进程内密钥。
//
// 为什么用签名令牌而不是把任务号直接写进代理 URL：直接写任务号的话，agent 可以
// 随便声称自己是别的任务，从而拿到那个任务的范围去探测 —— 那是把「读侧范围
// 隔离」从出网侧漏个底。签名令牌让 agent 只能声称自己。
var egressSecret = newEgressSecret()

func newEgressSecret() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// 取不到系统随机数就退化成时间+pid 派生：强度不足，但至少不是常量明文。
		h := sha256.New()
		h.Write([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
		h.Write([]byte(strconv.Itoa(os.Getpid())))
		copy(b, h.Sum(nil))
	}
	return b
}

// SignEgressToken 为任务/意图签发出网身份令牌。
//
// 格式：t<taskID>.<base64url(HMAC-SHA256(密钥, "t<taskID>"))>（兼容旧格式），或
// 带意图时 t<taskID>i<intentID>.<base64url(HMAC-SHA256(密钥, "t<taskID>i<intentID>"))>。
// 放进代理 URL 的 userinfo 里，curl / go / python 都会把它变成 Proxy-Authorization
// 发给代理；意图号纳入签名，agent 无法自报他人意图。
// taskID<=0 不签发 —— 没有任务就没有身份。
func SignEgressToken(taskID, intentID int64) string {
	if taskID <= 0 {
		return ""
	}
	msg := "t" + strconv.FormatInt(taskID, 10)
	if intentID > 0 {
		msg += "i" + strconv.FormatInt(intentID, 10)
	}
	mac := hmac.New(sha256.New, egressSecret)
	mac.Write([]byte(msg))
	return msg + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// SignEgressTaskToken 为任务签发出网身份令牌（旧入口，等价于不带意图的
// SignEgressToken，保持所有既有调用向后兼容）。
func SignEgressTaskToken(taskID int64) string {
	return SignEgressToken(taskID, 0)
}

// ParseEgressToken 校验令牌并解出任务号与意图号。意图号 0 表示旧令牌/无意图。
// 校验不过一律当「没有身份」。
func ParseEgressToken(token string) (int64, int64, bool) {
	msg, sig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || !strings.HasPrefix(msg, "t") {
		return 0, 0, false
	}
	rest := msg[1:]
	var intentID int64
	if taskPart, intentPart, hasIntent := strings.Cut(rest, "i"); hasIntent {
		var err error
		intentID, err = strconv.ParseInt(intentPart, 10, 64)
		if err != nil || intentID <= 0 {
			return 0, 0, false
		}
		rest = taskPart
	}
	taskID, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || taskID <= 0 {
		return 0, 0, false
	}
	mac := hmac.New(sha256.New, egressSecret)
	mac.Write([]byte(msg))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(sig), []byte(want)) {
		return 0, 0, false
	}
	return taskID, intentID, true
}

// parseEgressTaskToken 校验令牌并解出任务号（忽略意图号）。
func parseEgressTaskToken(token string) (int64, bool) {
	taskID, _, ok := ParseEgressToken(token)
	return taskID, ok
}

// egressTaskTokenHeader 是客户端可以直接带的任务身份头（给能设置请求头的客户端）。
const egressTaskTokenHeader = "X-Artex-Task-Token"

// EgressIntentHeader 是内部意图关联头：携带与代理令牌同一口径的签名身份串，
// 供能设置请求头的进程内客户端透传 intent_id。它是能力凭据，出口必须剥离。
const EgressIntentHeader = "X-Artex-Intent-ID"

const egressIntentHeader = EgressIntentHeader

// egressIdentityOf 从请求里解出任务与意图身份。
//
// 来源：显式的 X-Artex-Task-Token 头、代理 URL 的 userinfo（各 HTTP 客户端都会
// 把它变成 Proxy-Authorization: Basic base64("令牌:")）、以及 X-Artex-Intent-ID
// 内部关联头。全部验签：认得出来不等于有资格声称；旧 t<taskID> 令牌解出
// intentID=0，若同时带同任务的带意图签名头/令牌则补齐意图号。
func egressIdentityOf(req *http.Request) (int64, int64, bool) {
	if req == nil {
		return 0, 0, false
	}
	tokens := []string{
		strings.TrimSpace(req.Header.Get(egressTaskTokenHeader)),
		proxyAuthToken(req.Header.Get("Proxy-Authorization")),
		strings.TrimSpace(req.Header.Get(egressIntentHeader)),
	}
	var taskID, intentID int64
	var ok bool
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		t, i, valid := ParseEgressToken(tok)
		if !valid {
			return 0, 0, false // 伪造/过期的关联头直接不认，不放宽
		}
		if !ok {
			taskID, intentID, ok = t, i, true
			continue
		}
		if t != taskID {
			return 0, 0, false // 任务身份冲突 ⇒ 不认
		}
		if i > intentID {
			intentID = i
		}
	}
	return taskID, intentID, ok
}

// egressTaskOf 从请求里解出任务身份（忽略意图号）。
func egressTaskOf(req *http.Request) (int64, bool) {
	taskID, _, ok := egressIdentityOf(req)
	return taskID, ok
}

// proxyAuthToken 从 Proxy-Authorization 头里取任务令牌。
func proxyAuthToken(header string) string {
	const prefix = "Basic "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(header[len(prefix):]))
	if err != nil {
		return ""
	}
	// Basic 认证的明文形如 "user:password"，令牌放在 user 位。
	user, _, _ := strings.Cut(string(raw), ":")
	return user
}

// parseProxyAuthTask 从 Proxy-Authorization 头里取任务令牌。
func parseProxyAuthTask(header string) (int64, bool) {
	return parseEgressTaskToken(proxyAuthToken(header))
}

// stripEgressIdentity 把身份头从请求里摘掉。
//
// 它是能力凭据（拿到就能声称那个任务的身份），不能跟着请求转给目标，也不该
// 落进流量抓取里。
func stripEgressIdentity(req *http.Request) {
	if req == nil {
		return
	}
	req.Header.Del(egressTaskTokenHeader)
	req.Header.Del(egressIntentHeader)
	req.Header.Del("Proxy-Authorization")
	// 平台通道的两个内部头一并摘除：通道声明头（X-Artex-Channel）不该跟着请求
	// 转给目标；判定传递头（X-Artex-Channel-Decided）摘除前已被 Requestheaders
	// 读走 —— 顺序在 Requestheaders 里保证（先读后摘）。
	req.Header.Del(platformChannelHeader)
	req.Header.Del(platformChannelDecidedHeader)
}

// egressDestinationHost 取一次出网请求的目的地主机（不含端口）。
//
// CONNECT 请求的目标在 req.URL.Host（authority 形式，Go 解析 CONNECT 时会把
// "http://host:443" 的 scheme 摘掉、host 留着），普通代理请求在 req.URL.Host ——
// 两者都要覆盖：只覆盖一半等于给 HTTPS 留一道门。
func egressDestinationHost(req *http.Request) string {
	if req == nil {
		return ""
	}
	if req.URL != nil {
		if h := req.URL.Hostname(); h != "" {
			return strings.ToLower(h)
		}
	}
	if h, _, err := net.SplitHostPort(req.Host); err == nil {
		return strings.ToLower(h)
	}
	return strings.ToLower(strings.TrimSpace(req.Host))
}

// SetEgressScope 注入出网目的地判定。
//
// 未注入时的语义：带任务身份的请求一律拒绝（判不出范围就没有授权边界），
// 不带身份的请求按「未归属」处理（放行但明确标记，见 egressDecide）。这是
// fail-closed：少放行是保守，多放行是越权。
func (t *Traffic) SetEgressScope(scope EgressScope) {
	t.egress.Store(&egressScopeHolder{scope: scope})
}

// egressScope 取出当前注入的范围判定（nil = 未接线）。
func (t *Traffic) egressScope() EgressScope {
	holder := t.egress.Load()
	if holder == nil {
		return nil
	}
	return holder.scope
}

// scopeChannelAllowed 判定 host 是否落在动态范围通道内（L-04，0.15.242）。
// 返回通道名供留痕。通道未注入、host 判不出、范围现查失败或为空 → 一律不放行。
func (t *Traffic) scopeChannelAllowed(host string) (string, bool) {
	holder := t.scopeChannel.Load()
	if holder == nil || host == "" {
		return "", false
	}
	hosts, err := holder.hosts()
	if err != nil || len(hosts) == 0 {
		return "", false
	}
	if !hostAllowed(hosts, host) {
		return "", false
	}
	return holder.name, true
}

// ---------- T6（方案 v10 §6 三期）：CONNECT 端口白名单 ----------

// egressPortsHolder 装追加端口来源。指针容器为了能原子替换。
type egressPortsHolder struct{ fn func() []int }

// SetEgressPortsSource 注入 CONNECT 端口白名单的追加端口来源（宿主接线：读
// settings egress_allowed_ports 的带缓存读取器）。nil/未注入 = 只默认白名单
// （443）。判定本体在 netguard.CheckConnectPort。
func (t *Traffic) SetEgressPortsSource(fn func() []int) {
	t.egressPorts.Store(&egressPortsHolder{fn: fn})
}

// egressPortsAllowed 取当前追加端口表（来源未注入 → nil）。
func (t *Traffic) egressPortsAllowed() []int {
	holder := t.egressPorts.Load()
	if holder == nil || holder.fn == nil {
		return nil
	}
	return holder.fn()
}

// connectPortGate 判定一次 CONNECT 隧道的目标端口（T6 ②）。
//
// 返回 (reason, allowed)：allowed=false 时 reason 是拒绝原因；环回豁免时
// allowed=true 且 reason 非空（调用方把它记进登记行）。端口取 CONNECT
// authority 里的显式端口，缺省按 scheme 补（https=443 / 其余=80）。
func (t *Traffic) connectPortGate(req *http.Request) (string, bool) {
	host := egressDestinationHost(req)
	port := 0
	if req.URL != nil {
		port, _ = strconv.Atoi(req.URL.Port())
	}
	if port == 0 {
		if req.URL != nil && req.URL.Scheme == "https" {
			port = 443
		} else {
			port = 80
		}
	}
	allowed, loopback, reason := netguard.CheckConnectPort(host, port, t.egressPortsAllowed())
	if allowed && loopback {
		// 环回豁免记登记行：放行，但这条豁免要可观测（排查「谁在打本机端口」）。
		log.Printf("[traffic] CONNECT 环回豁免登记：%s:%d（端口白名单豁免，放行）", host, port)
		return reason, true
	}
	return reason, allowed
}

// egressPolicy 返回本实例的出网策略：同一套 netguard 策略类型，允许集钩子接到
// 本实例的范围判定上。
func (t *Traffic) egressPolicy() netguard.Policy {
	p := EgressPolicy
	p.AllowHostFunc = t.egressHostAllowed
	return p
}

// egressHostAllowed 是允许集钩子：本次请求能不能去这个主机。
//
// ctx 里带着任务号（见 withEgressTask）。没有任务身份时这里不拒绝 —— 「未归属」
// 的处置在 egressDecide 里统一做（放行但明确标记），不在这里偷偷变成放行。
func (t *Traffic) egressHostAllowed(ctx context.Context, host string) error {
	taskID := egressTaskFrom(ctx)
	if taskID <= 0 {
		return nil
	}
	scope := t.egressScope()
	if scope == nil {
		return errors.New("出网范围判定未接线：无法校验本次出网是否在任务范围内")
	}
	hosts, err := t.egressHosts(ctx, scope, taskID)
	if err != nil {
		return fmt.Errorf("出网范围判定失败: %w", err)
	}
	if !hostAllowed(hosts, host) {
		return fmt.Errorf("目标 %q 不在本任务范围内", host)
	}
	return nil
}

// egressHosts 取任务的目的地允许集（带短期缓存）。
func (t *Traffic) egressHosts(ctx context.Context, scope EgressScope, taskID int64) ([]string, error) {
	if hosts, ok := t.egressCache.get(taskID); ok {
		return hosts, nil
	}
	hosts, err := scope.EgressHosts(ctx, taskID)
	if err != nil {
		return nil, err
	}
	t.egressCache.put(taskID, hosts)
	return hosts, nil
}

// egressDecide 判定一次出网请求：能不能去、属于谁、为什么。
//
// 「未归属」（请求没带任务身份）的处置（A-01 翻转）：**默认拒绝**。旧语义
// 「放行但标记」的代价是 agent 可以靠「不带身份」绕过任务范围校验——治理的
// 意义被这个口子架空。例外只有一条路：登记进启动期平台通道白名单
// （platform_channels.go，operator 配置、不进热改面）的通道按其主机表放行，
// 且每一条放行都随判定理由留痕（走哪条通道一目了然）。白名单为空（默认）
// 时未归属请求全部拒绝。
//
// 由此带来的行为变化（如实记录）：纯聊天会话（未绑任务）的 WebFetch 走的是
// 本代理且不带身份 ⇒ 被拒。要恢复联网能力，把会话绑定任务（群聊成员自动带
// 任务身份）或建任务。这条能力变化同时写在出网治理状态里。
func (t *Traffic) egressDecide(ctx context.Context, req *http.Request, taskID int64, attributed bool) EgressDecision {
	d := EgressDecision{
		TaskID:     taskID,
		Attributed: attributed,
		Host:       egressDestinationHost(req),
		Method:     req.Method,
	}
	if req.URL != nil {
		d.URL = req.URL.String()
	}
	if d.Host == "" {
		d.Reason = "判不出目的地主机，拒绝出网"
		d.ReasonCode = "host_unparsable"
		return d
	}
	// 归属与未归属的所有放行分支统一前置 netguard 守卫：ForbiddenIP 恒拒黑面
	// 与受限段（含域名解析结果）任何开关都不放开。平台通道白名单/项目 scope
	// 里写了 169.254.169.254 或解析到它的域名，也不允许直连云元数据。
	if err := t.egressPolicy().CheckDestination(ctx, d.Host); err != nil {
		d.Reason = err.Error()
		d.ReasonCode = egressDenyReasonCode(d.Host, err)
		return d
	}
	if !attributed {
		// 未归属分支用 AllowHostFunc=nil 的 CheckHost（而非 CheckDestination）：
		// 后者对字面 IP 提前返回，跳过 checkHostLiteral 的受限段判定，使通道白名单
		// /项目 scope 里写的 127.0.0.1 等字面受限 IP 绕开段规则；不改 Tier-0
		// netguard/netguard.go。归属分支仍走下方带任务身份的 CheckHost。
		guard := t.egressPolicy()
		guard.AllowHostFunc = nil
		if err := guard.CheckHost(ctx, d.Host); err != nil {
			d.Reason = err.Error()
			d.ReasonCode = egressDenyReasonCode(d.Host, err)
			return d
		}
		// 平台通道例外单独判定（白名单），不在这里开后门。
		if ch, ok := t.platformChannelAllowed(req); ok {
			d.Allowed = true
			d.Reason = "平台通道放行：" + ch.Name + "（未归属白名单，A-01，仍留痕）"
			// 留痕管线：通道名随请求带进录制管线（Requestheaders 摘下并记
			// decision=channel）；写的就是闸门刚判过的这个请求对象。
			req.Header.Set(platformChannelDecidedHeader, ch.Name)
			return d
		}
		// L-04（0.15.242）动态范围通道：只由 MITM 项目代理注入（SetScopeChannel）。
		// 操作者浏览器的人工流量没有任务身份，但目标落在项目 scope 内就放行——
		// 与平台通道同一条 decision=channel 留痕口径；通道未注入、范围查不出来或
		// 查出来为空都照旧拒绝（fail-closed）。全局代理不装这条通道 ⇒ A-01 基线
		// 未归属默认拒绝原样保持。
		if name, ok := t.scopeChannelAllowed(d.Host); ok {
			d.Allowed = true
			d.Reason = "项目范围通道放行：" + name + "（未归属但目标在项目 scope 内，仍留痕）"
			req.Header.Set(platformChannelDecidedHeader, name)
			return d
		}
		d.Reason = "未携带任务身份，拒绝出网（fail-closed；无任务平台通道须在启动期白名单登记）"
		d.ReasonCode = "unattributed"
		return d
	}
	if err := t.egressPolicy().CheckHost(withEgressTask(ctx, taskID), d.Host); err != nil {
		d.Reason = err.Error()
		d.ReasonCode = egressDenyReasonCode(d.Host, err)
		return d
	}
	d.Allowed = true
	d.Reason = "在任务范围内"
	return d
}

// egressDenyReasonCode 把一次拒绝归类成稳定的机器码（reason 是给人看的文案，
// 机器码供聚合统计）。
//
// 段规则拒绝来自 netguard 的错误文案（该包不在本次改动面内），这里用有限
// 字符串匹配归类；范围判定的几种失败按顺序区分。
func egressDenyReasonCode(host string, err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "不在本任务范围内"):
		return "scope_deny"
	case strings.Contains(msg, "未接线"):
		return "scope_not_wired"
	case strings.Contains(msg, "范围判定失败"):
		return "scope_unavailable"
	case strings.Contains(msg, "缺少目的地主机名"):
		return "host_unparsable"
	case strings.Contains(msg, "解析") && strings.Contains(msg, "失败"):
		return "host_unparsable"
	case strings.Contains(msg, "解析不出 IP"):
		return "host_unparsable"
	case strings.Contains(msg, "拒绝访问受限地址"):
		if netguard.IsLoopbackHost(host) {
			return "localhost"
		}
		return "blocked_address"
	case strings.Contains(msg, "拒绝访问"):
		return "localhost"
	}
	if net.ParseIP(host) != nil {
		return "blocked_address"
	}
	if netguard.IsLoopbackHost(host) {
		return "localhost"
	}
	return "scope_deny"
}

// egressGate 是代理的准入闸：目的地不在任务范围内就不许走。
//
// 用 go-mitmproxy 的 authProxy 钩子（请求入口，早于 CONNECT / 普通请求分流），
// 因为它是唯一能在「隧道建立之前」拦住请求的位置：CONNECT 一旦建立隧道，内层
// 请求就已经出网了，事后判范围就晚了。
func (t *Traffic) egressGate(res http.ResponseWriter, req *http.Request) (bool, error) {
	// 非代理请求（直接访问代理自身地址）不归这里判，交给代理自己回 400。
	if req.Method != http.MethodConnect && (req.URL == nil || req.URL.Host == "") {
		return true, nil
	}
	// T6（方案 v10 §6 三期）②：CONNECT 端口白名单——平台级出网卫生规则，先于
	// 任务范围判定（它不依赖任务身份，对未归属请求同样生效）。非白名单拒绝并
	// 留痕；环回豁免但登记行照记（见 connectPortGate）。
	if req.Method == http.MethodConnect {
		if reason, allowed := t.connectPortGate(req); !allowed {
			taskID, attributed := egressTaskOf(req)
			d := EgressDecision{TaskID: taskID, Attributed: attributed,
				Host: egressDestinationHost(req), Method: req.Method,
				Allowed: false, Reason: reason, ReasonCode: "port_not_allowed"}
			if req.URL != nil {
				d.URL = req.URL.String()
			}
			t.recordEgressDenial(req, d)
			if scope := t.egressScope(); scope != nil {
				if err := scope.RecordEgressDecision(req.Context(), d); err != nil {
					log.Printf("[traffic] CONNECT 端口拒绝入审计链失败: %v", err)
				}
			}
			writeEgressDenied(res, req, d)
			return false, errors.New(d.Reason)
		}
	}
	taskID, attributed := egressTaskOf(req)
	d := t.egressDecide(req.Context(), req, taskID, attributed)
	if d.Allowed {
		return true, nil
	}
	t.recordEgressDenial(req, d)
	if scope := t.egressScope(); scope != nil {
		if err := scope.RecordEgressDecision(req.Context(), d); err != nil {
			log.Printf("[traffic] 出网判定入审计链失败: %v", err)
		}
	}
	writeEgressDenied(res, req, d)
	return false, errors.New(d.Reason)
}

// recordEgressDenial 把一次被拦下的出网记成一条流量记录。
//
// 走的是流量录制本身（不是另开一条日志通道）：被拦下的探测也发生过一次
// 「请求-响应」，它的目的地、任务、判定、原因就是要留痕的东西。
func (t *Traffic) recordEgressDenial(req *http.Request, d EgressDecision) {
	header := req.Header.Clone()
	stripEgressIdentityHeader(header)
	f := &mproxy.Flow{
		Request: &mproxy.Request{
			Method: req.Method,
			URL:    req.URL,
			Proto:  req.Proto,
			Header: header,
		},
		Response: &mproxy.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       []byte(d.Reason),
		},
	}
	t.recordExchange(f, exchangeMeta{TaskID: d.TaskID, Decision: egressDecisionDeny})
}

// EgressDenialProofHeader 是平台出网闸拒绝响应的进程内 HMAC 证明头。
// 目标站可以回同名 X-Artex-Egress-Decision 头，但签不出本进程密钥的证明。
const EgressDenialProofHeader = "X-Artex-Egress-Proof"

const (
	egressDecisionHeader = "X-Artex-Egress-Decision"
	egressReasonHeader   = "X-Artex-Egress-Reason"
	egressTaskOutHeader  = "X-Artex-Egress-Task"
	egressHeaderPrefix   = "x-artex-egress-"
)

var canonicalEgressHeaders = map[string]bool{
	strings.ToLower(egressDecisionHeader):    true,
	strings.ToLower(egressReasonHeader):      true,
	strings.ToLower(egressTaskOutHeader):     true,
	strings.ToLower(EgressDenialProofHeader): true,
}

// egressDenialProof 用进程内 egressSecret 绑定具体请求与判定：
// 拒绝标记不可伪造、不可篡改、不可跨请求重放。
//
// host 统一按 egressDestinationHost 口径小写去空白：签侧走判定结果（小写），
// 验侧可能拿到 URL.Hostname()/资产原始 URL 保留大小写，不归一化会让大写主机
// 的合法拒绝证明验真失败。
// canonicalEgressURL 规范化签/验两侧 URL：scheme/host 小写、去默认端口与
// fragment、空路径归一为 "/"（P2-38），消除重定向/代理改写导致的证明失配。
func canonicalEgressURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if port := u.Port(); (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		if h := u.Hostname(); h != "" {
			u.Host = h
		}
	}
	u.Fragment = ""
	u.RawFragment = ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func egressDenialProof(method, rawURL string, d EgressDecision) string {
	msg := strings.Join([]string{
		"artex-egress-deny-v1", strings.ToUpper(method), canonicalEgressURL(rawURL), strings.ToLower(strings.TrimSpace(d.Host)), d.ReasonCode, egressTaskHeader(d.TaskID),
	}, "\n")
	mac := hmac.New(sha256.New, egressSecret)
	mac.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func egressHeaderValue(h http.Header, name string) string {
	if h == nil {
		return ""
	}
	if v := h.Get(name); v != "" {
		return v
	}
	for k, vals := range h {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

// VerifyEgressDenialHeader 校验 403 拒绝标记是否由本进程出网闸签发。
func VerifyEgressDenialHeader(h http.Header, method, rawURL, host string) bool {
	if h == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(egressHeaderValue(h, egressDecisionHeader)), "deny") {
		return false
	}
	taskID, err := strconv.ParseInt(strings.TrimSpace(egressHeaderValue(h, egressTaskOutHeader)), 10, 64)
	if err != nil {
		taskID = 0
	}
	d := EgressDecision{
		Host:       strings.ToLower(strings.TrimSpace(host)), // 与 egressDestinationHost / egressDenialProof 同口径
		ReasonCode: egressHeaderValue(h, egressReasonHeader),
		TaskID:     taskID,
	}
	want := egressDenialProof(method, rawURL, d)
	return hmac.Equal([]byte(strings.TrimSpace(egressHeaderValue(h, EgressDenialProofHeader))), []byte(want))
}

// stripForgedEgressHeaders 剥除上游响应中全部 X-Artex-Egress-* 头；
// 仅当证明对本请求验真时放行平台拨号守卫签发的固定四头（防目标站伪造/重放）。
func stripForgedEgressHeaders(h http.Header, method, rawURL, host string) {
	if h == nil {
		return
	}
	authentic := VerifyEgressDenialHeader(h, method, rawURL, host)
	for k := range h {
		lk := strings.ToLower(k)
		if !strings.HasPrefix(lk, egressHeaderPrefix) {
			continue
		}
		if !authentic || !canonicalEgressHeaders[lk] {
			delete(h, k) // 非规范大小写键 Del 会先规范化，必须按原键删
		}
	}
}

func setEgressDenialHeaders(h http.Header, req *http.Request, d EgressDecision) {
	method, rawURL := "", ""
	if req != nil {
		method = req.Method
		if req.URL != nil {
			rawURL = req.URL.String()
		}
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	// 机器可读的判定头：客户端（WebFetch 等）据此把拒绝归类，而不是把 403
	// 当目标站响应。头值只用 ASCII（reason 的完整中文文案在正文里）。
	h.Set(egressDecisionHeader, "deny")
	if d.ReasonCode != "" {
		h.Set(egressReasonHeader, d.ReasonCode)
	}
	h.Set(egressTaskOutHeader, egressTaskHeader(d.TaskID))
	h.Set(EgressDenialProofHeader, egressDenialProof(method, rawURL, d))
}

// WriteEgressDenial 供同进程代理验证/测试桩复现平台拒绝响应；
// 生产路径由 egressGate 调用 writeEgressDenied。
func WriteEgressDenial(res http.ResponseWriter, req *http.Request, d EgressDecision) {
	writeEgressDenied(res, req, d)
}

// writeEgressDenied 回一条明确的拒绝响应。
//
// 为什么自己写而不是让代理回 407：407 的语义是「代理要认证」，agent 收到会
// 以为该补凭据再试；这里要表达的是「这个目的地不在你的任务范围内」，那是换
// 凭据也解决不了的事。
//
// 副作用：go-mitmproxy 在我们拒绝之后还会再写一次 407 兜底，Go 会打一行
// "superfluous response.WriteHeader" 日志 —— 那是它自己的兜底，不影响我们回的 403。
func writeEgressDenied(res http.ResponseWriter, req *http.Request, d EgressDecision) {
	setEgressDenialHeaders(res.Header(), req, d)
	res.WriteHeader(http.StatusForbidden)
	fmt.Fprintf(res, "出网被任务范围拦截：%s\n目标：%s\n任务：%s\n修复：%s\n",
		d.Reason, d.Host, egressTaskLabel(d.TaskID), egressRepairHint(d))
}

// egressTaskHeader 把任务号写成 ASCII 头值（HTTP 头里不放中文标签）。
func egressTaskHeader(taskID int64) string {
	if taskID <= 0 {
		return "unattributed"
	}
	return strconv.FormatInt(taskID, 10)
}

// egressRepairHint 按拒绝原因给出下一步：模型/人拿到 403 时要知道该改什么，
// 而不是把它当目标站 WAF 反复重试。
func egressRepairHint(d EgressDecision) string {
	switch d.ReasonCode {
	case "unattributed":
		return "请求未携带任务身份：把会话绑定到任务（或建任务）后重试；无任务的平台通道须在启动期白名单登记。"
	case "scope_not_wired", "scope_unavailable":
		return "出网范围判定不可用（平台接线/数据库问题）：先修复平台侧判定再重试；期间一律拒绝。"
	case "scope_deny":
		return "目标不在本任务授权范围：在任务上补充该主机/域名的 scope 行后再试。"
	case "blocked_address":
		return "目标是受限地址段（链路本地/云元数据等）：换目标，任何开关都不放开这一段。"
	case "localhost":
		return "目标是本机地址：如确需访问本机靶场，按平台配置单独放开环回（不要连带放开云元数据）。"
	case "port_not_allowed":
		return "CONNECT 目标端口不在白名单：改用 443，或把端口加进 settings 的 egress_allowed_ports。"
	case "host_unparsable":
		return "URL 里取不出目标主机：检查 URL 是否完整（scheme://host[:port]/path）。"
	default:
		return "检查任务范围与目标地址后重试。"
	}
}

// egressTaskLabel 把任务号写成给人看的标签。
func egressTaskLabel(taskID int64) string {
	if taskID <= 0 {
		return "未归属"
	}
	return "task " + strconv.FormatInt(taskID, 10)
}

// stripEgressIdentityHeader 从一份头部副本里摘掉身份头（含平台通道的两个内部头，
// 与 stripEgressIdentity 同一口径）。
func stripEgressIdentityHeader(h http.Header) {
	h.Del(egressTaskTokenHeader)
	h.Del(egressIntentHeader)
	h.Del("Proxy-Authorization")
	h.Del(platformChannelHeader)
	h.Del(platformChannelDecidedHeader)
}

// ---------- P1-3：上游拨号期 DNS 重绑定守卫 ----------
//
// go-mitmproxy v1.9.2 的 Options 没有自定义 Dialer/DialContext 钩子：上游连接一律
// 由其内部 (&net.Dialer{}).DialContext 发起（或经 helper.GetProxyConn 转发），
// 会在 egressGate 的 CheckDestination 之后独立二次解析域名——DNS 重绑定可让第一次
// 解析返回公网 IP 过闸、第二次解析返回 169.254.169.254 直连云元数据。
//
// 解法：以进程内、仅环回、带随机口令的守卫代理作为 go-mitmproxy 的上游拨号器。
// 未配置外部上游代理时，所有上游目标连接（CONNECT 隧道与明文 HTTP 转发）都由本
// 守卫经 egressDialOnce 发起：解析一次、全量查 ForbiddenIP（并守域名解析出的
// 环回地址），建连时再由 dialControl（net.Dialer.Control）复核最终地址。
// 配置外部上游代理时，go-mitmproxy 不再走本守卫拨号，故在 SetUpstreamProxy
// 回调中对真实目标与外部代理地址复用同一套解析+恒拒黑面校验，失败即拒绝。
// ForbiddenIP 恒拒黑面因此在拨号时刻同样生效，且不再存在二次解析窗口。
const egressDialProxyUser = "artex"

// egressLoopbackEscaped 与 EgressPolicy.LoopbackEscapeEnv 同口径读取环回逃生口：
// 只放开环回，绝不放开 ForbiddenIP 恒拒黑面。
func egressLoopbackEscaped() bool {
	v := strings.TrimSpace(os.Getenv(EgressPolicy.LoopbackEscapeEnv))
	return v == "1" || strings.EqualFold(v, "true")
}

// egressResolveDialTarget 一次解析拨号目标并施加与守卫一致的黑面/环回判据：
//   - 解析失败 fail-closed；任一解析结果命中 netguard.ForbiddenIP（链路本地/
//     云元数据等）整次拒绝，任何开关都不放开；
//   - 环回 IP 字面量与 localhost/*.localhost 属于本机靶场，维持录制代理原有
//     允许环回的口径（仍强制黑面）；
//   - 其他域名解析结果含环回 IP 时，在 ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK
//     未开启的情况下整次拒绝——闭合 scope 内域名二次解析到 127.0.0.1 的
//     DNS 重绑定（A-P1-6）。
func egressResolveDialTarget(ctx context.Context, host string) ([]net.IP, error) {
	literal := net.ParseIP(host)
	var ips []net.IP
	if literal != nil {
		ips = []net.IP{literal}
	} else {
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("出网解析 %q 失败: %w", host, err)
		}
		for _, r := range resolved {
			ips = append(ips, r.IP)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("出网解析 %q 无 IP", host)
		}
	}
	for _, ip := range ips {
		if _, forbidden := netguard.ForbiddenIP(ip); forbidden {
			return nil, fmt.Errorf("出网拨号被恒拒黑面拦截 %s", ip)
		}
	}
	if literal == nil && !netguard.IsLoopbackHost(host) && !egressLoopbackEscaped() {
		for _, ip := range ips {
			if netguard.NormalizeIP(ip).IsLoopback() {
				return nil, fmt.Errorf("出网域名 %q 解析到环回地址 %s（如确需访问本机服务，设置 %s=1）",
					host, ip, EgressPolicy.LoopbackEscapeEnv)
			}
		}
	}
	return ips, nil
}

// egressCheckUpstreamProxyHost 校验外部上游代理自身的地址并返回钉住的 IP：
// 恒拒黑面与解析失败一律 fail-closed；本机代理（127.0.0.1/localhost）维持允许，
// 不依赖环回逃生开关。返回选中 IP 供上游回调改写 URL host，消除 DNS 重绑定窗口。
func egressCheckUpstreamProxyHost(ctx context.Context, host string) (net.IP, error) {
	if host == "" {
		return nil, errors.New("外部上游代理缺少主机地址")
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("解析外部上游代理 %q 失败: %w", host, err)
		}
		for _, r := range resolved {
			ips = append(ips, r.IP)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("解析外部上游代理 %q 无 IP", host)
		}
	}
	for _, ip := range ips {
		if _, forbidden := netguard.ForbiddenIP(ip); forbidden {
			return nil, fmt.Errorf("外部上游代理命中恒拒黑面 %s", ip)
		}
	}
	return ips[0], nil
}

// egressDialOnce 一次解析目标并钉住选中 IP 拨号，拨号时刻在 Control 中再次强制
// netguard.ForbiddenIP 恒拒黑面（链路本地/元数据），消除 CheckDestination 与
// go-mitmproxy 上游二次解析之间的 DNS 重绑定窗口；域名解析出环回地址时再按
// ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK 决定是否拒绝整次拨号。
// 与 EgressPolicy 的私网/环回取舍保持一致：录制代理允许访问本机靶场，但
// ForbiddenIP 黑面任何开关都不放开。
func egressDialOnce(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("出网拨号地址不合法 %q: %w", addr, err)
	}
	ips, err := egressResolveDialTarget(ctx, host)
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Control: func(network, address string, _ syscall.RawConn) error {
		h, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip := net.ParseIP(h)
		if ip == nil {
			return fmt.Errorf("拨号终点非 IP 字面量: %s", address)
		}
		if _, forbidden := netguard.ForbiddenIP(ip); forbidden {
			return fmt.Errorf("拨号终点命中恒拒黑面 %s", ip)
		}
		return nil
	}}
	target := addr
	if net.ParseIP(host) == nil {
		target = net.JoinHostPort(ips[0].String(), port)
	}
	return d.DialContext(ctx, network, target)
}

type egressDialProxy struct {
	ln     net.Listener
	srv    *http.Server
	secret string
	client *http.Client
}

func newEgressDialProxy() (*egressDialProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("启动出网拨号守卫监听: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		ln.Close()
		return nil, fmt.Errorf("生成出网拨号守卫口令: %w", err)
	}
	g := &egressDialProxy{ln: ln, secret: hex.EncodeToString(key)}
	// Transport 置 Proxy=nil 且 DialContext=ResolveOnceDialContext：明文上游同样受守卫。
	g.client = &http.Client{
		Transport: &http.Transport{Proxy: nil, DialContext: egressDialOnce},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	g.srv = &http.Server{Handler: http.HandlerFunc(g.serveHTTP)}
	go func() { _ = g.srv.Serve(ln) }()
	return g, nil
}

// URL 返回带一次性口令的上游代理 URL；go-mitmproxy 会把它写进 Proxy-Authorization，
// 使同机其他进程无法借用本守卫代理绕过 egressGate。
func (g *egressDialProxy) URL() *url.URL {
	return &url.URL{
		Scheme: "http",
		User:   url.UserPassword(egressDialProxyUser, g.secret),
		Host:   g.ln.Addr().String(),
	}
}

func (g *egressDialProxy) Close() error { return g.srv.Close() }

func (g *egressDialProxy) authorized(req *http.Request) bool {
	// go-mitmproxy helper.GetProxyConn 对 CONNECT 使用 Proxy-Authorization，
	// 而 http.Request.BasicAuth 只读 Authorization；必须显式解析代理头。
	hdr := req.Header.Get("Proxy-Authorization")
	if hdr == "" {
		hdr = req.Header.Get("Authorization")
	}
	const prefix = "Basic "
	if !strings.HasPrefix(hdr, prefix) {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(hdr[len(prefix):]))
	if err != nil {
		return false
	}
	user, pass, ok := strings.Cut(string(decoded), ":")
	return ok && user == egressDialProxyUser &&
		subtle.ConstantTimeCompare([]byte(pass), []byte(g.secret)) == 1
}

func (g *egressDialProxy) serveHTTP(w http.ResponseWriter, req *http.Request) {
	if !g.authorized(req) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="artex-egress-dial-guard"`)
		w.WriteHeader(http.StatusProxyAuthRequired)
		return
	}
	if req.Method == http.MethodConnect {
		g.handleConnect(w, req)
		return
	}
	g.handlePlainHTTP(w, req)
}

func (g *egressDialProxy) handleConnect(w http.ResponseWriter, req *http.Request) {
	target := req.Host
	if target == "" {
		target = req.URL.Host
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" || port == "" {
		http.Error(w, "出网目标地址不合法", http.StatusBadRequest)
		return
	}
	// 拨号时刻的单一守卫：解析一次 + 全量 ForbiddenIP + dialControl 终点复核。
	conn, err := egressDialOnce(req.Context(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		log.Printf("[traffic] 上游拨号被出网守卫拒绝 %s:%s: %v", host, port, err)
		setEgressDenialHeaders(w.Header(), req, EgressDecision{Host: host, ReasonCode: "blocked_address"})
		http.Error(w, "出网被拨号守卫拦截（受限地址或解析失败）", http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		conn.Close()
		http.Error(w, "上游隧道不支持接管", http.StatusInternalServerError)
		return
	}
	cconn, _, err := hj.Hijack()
	if err != nil {
		conn.Close()
		return
	}
	if _, err := io.WriteString(cconn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		cconn.Close()
		conn.Close()
		return
	}
	go func() {
		_, _ = io.Copy(conn, cconn)
		conn.Close()
	}()
	_, _ = io.Copy(cconn, conn)
	cconn.Close()
	conn.Close()
}

func (g *egressDialProxy) handlePlainHTTP(w http.ResponseWriter, req *http.Request) {
	host := req.URL.Hostname()
	if host == "" {
		host = req.Host
	}
	if host == "" {
		http.Error(w, "出网目标地址不合法", http.StatusBadRequest)
		return
	}
	if err := EgressPolicy.CheckDestination(req.Context(), host); err != nil {
		log.Printf("[traffic] 明文上游拨号被出网守卫拒绝 %s: %v", host, err)
		setEgressDenialHeaders(w.Header(), req, EgressDecision{Host: host, ReasonCode: "blocked_address"})
		http.Error(w, "出网被拨号守卫拦截（受限地址或解析失败）", http.StatusForbidden)
		return
	}
	out := req.Clone(req.Context())
	out.RequestURI = ""
	// 守卫代理的口令只用于本跳，不得随请求转给目标。
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
	if out.URL.Scheme == "" {
		out.URL.Scheme = "http"
	}
	// g.client 的 Transport 挂的是 ResolveOnceDialContext，拨号时刻再守一次。
	resp, err := g.client.Do(out)
	if err != nil {
		log.Printf("[traffic] 明文上游转发失败 %s: %v", host, err)
		http.Error(w, "上游连接失败", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
