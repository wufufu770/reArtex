package sod

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/shellcmd"
	"github.com/Autumn-27/artex/internal/sodpolicy"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// reentrancyKey 是重入标记的 ctx 键（私有类型 ⇒ 外部无法伪造）。
type reentrancyKey struct{}

// withReentrancy 给 ctx 打上「正在规整器内部」的标记。
//
// 为什么需要：规整器自己会发起一次模型调用；若那次调用触发了工具执行，工具
// 又会走执行器装饰器 → 执行器又要查凭证 → 没有凭证就拒绝 → 拒绝又可能再触发
// 规整 ⇒ 无限递归。标记让执行器看到「这是链自己发起的调用」就直连。
func withReentrancy(ctx context.Context) context.Context {
	return WithReentrancy(ctx)
}

// WithReentrancy 是 withReentrancy 的导出形态：auditor 裁决岗（server 侧）
// 发起的模型调用同样不得再进链（否则递归）。语义与私有版一致。
func WithReentrancy(ctx context.Context) context.Context {
	return context.WithValue(ctx, reentrancyKey{}, true)
}

// InReentrancy 报告 ctx 是否来自规整器自身的模型调用。
func InReentrancy(ctx context.Context) bool {
	v, _ := ctx.Value(reentrancyKey{}).(bool)
	return v
}

// RunContext 是链与执行器从 ctx 里读到的运行上下文。
//
// 为什么放在 internal/sod 而不是直接 import agent：internal/sod 是叶子包，
// 而 agent 的工具装配（agent/assembly.go）将来要装执行器装饰器 ⇒ agent →
// internal/sod。若 internal/sod 再 import agent 就是循环依赖。
type RunContext struct {
	TaskID         int64
	ConversationID int64
	AgentKey       string
}

// runContextKey 是内置运行上下文的 ctx 键（私有类型 ⇒ 外部无法伪造）。
type runContextKey struct{}

// WithRunContext 把运行上下文挂进 ctx。
//
// 宿主若已经用别的约定携带了任务上下文，可以不调它，改用 SetContextReader
// 绑定读法；两者取其一即可。
func WithRunContext(ctx context.Context, rc RunContext) context.Context {
	return context.WithValue(ctx, runContextKey{}, rc)
}

// ContextReader 从 ctx 里读运行上下文的读法。
type ContextReader func(ctx context.Context) RunContext

var (
	contextReaderMu sync.RWMutex
	contextReader   ContextReader
)

// SetContextReader 绑定运行上下文的读法（宿主装配时调用；线程安全）。
//
// ⚠️ 链与执行器**必须**用同一套读法：链铸的凭证绑定 (载荷摘要, task_id,
// source_agent, tool_name)，执行器用同一组四元组查表 —— 两边读法不一致 ⇒
// 执行器查不到凭证 ⇒ 一律拒绝（fail-closed，不会放行）。
func SetContextReader(r ContextReader) {
	contextReaderMu.Lock()
	defer contextReaderMu.Unlock()
	contextReader = r
}

// currentRunContext 读运行上下文：优先用宿主绑定的读法，否则读内置 ctx 键。
func currentRunContext(ctx context.Context) RunContext {
	contextReaderMu.RLock()
	r := contextReader
	contextReaderMu.RUnlock()
	if r != nil {
		return r(ctx)
	}
	if v, ok := ctx.Value(runContextKey{}).(RunContext); ok {
		return v
	}
	return RunContext{}
}

// AgentKeyFromContext 从运行上下文里取当前 agent key。
//
// **为什么它是单一真相源**：执行凭证绑的是四元组 (载荷摘要, task_id,
// source_agent, tool_name)，链用它铸凭证、执行器用它查表。两边只要有一边
// 读法不同（一个从运行上下文读、另一个从别处读），凭证就永远查不到 ⇒ 每一个
// 被批准的动作都被执行器拒（fail-closed，但链等于瘫了）。
//
// 所以宿主装配时必须写 `AgentKeyOf: sod.AgentKeyFromContext` —— 链与执行器
// 于是从**同一个** ctx 里取**同一个**原值。
//
// ⚠️ 返回的是**原值**（不修剪空白）：执行器那边就是拿这个原值查表的，
// 链这边若擅自修剪，两端就会差一个空白 ⇒ 一样查不到。
func AgentKeyFromContext(ctx context.Context) string {
	return currentRunContext(ctx).AgentKey
}

// degradeThreshold 是进入降级所需的连续规整器 unavailable 次数（方案 v3 缺陷
// B4，代码常量——安全语义的阈值不进可热改面）。
const degradeThreshold = 5

// degradeTracker 跟踪规整器连续不可用次数与降级态（进程内；重启即回 fail-closed
// —— 降级是应急档，重启重置是保守方向）。
//
// 状态机：
//
//	开关关闭 ⇒ 永不进降级；在降级中关掉 ⇒ 立即退出（下一次读取即生效）。
//	连续 unavailable ≥ degradeThreshold ⇒ 进降级（广播一次）。
//	任一次规整成功 ⇒ 清零并退出降级（广播一次）。
type degradeTracker struct {
	mu          sync.Mutex
	consecutive int
	active      bool
}

var degrade degradeTracker

// isActive 报告当前是否处于降级态（开关关闭 ⇒ 恒 false）。
// enabled 是**启动期快照**（A-06）：装配时读一次，进程生命周期内不变。
func (t *degradeTracker) isActive(enabled bool) bool {
	if !enabled {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active
}

// recordUnavailable 记一次规整失败；达到阈值进降级。
func (t *degradeTracker) recordUnavailable(enabled bool, onChange func(bool)) {
	if !enabled {
		return
	}
	t.mu.Lock()
	t.consecutive++
	if t.consecutive >= degradeThreshold && !t.active {
		t.active = true
		t.mu.Unlock()
		log.Printf("[sod] 规整器连续 %d 次不可用，进入降级档（Tier1/2 确定性放行，Tier3 照拒）", degradeThreshold)
		if onChange != nil {
			onChange(true)
		}
		return
	}
	t.mu.Unlock()
}

// recordAvailable 记一次规整成功；退出降级并清零。
func (t *degradeTracker) recordAvailable(enabled bool, onChange func(bool)) {
	t.mu.Lock()
	wasActive := t.active
	t.consecutive = 0
	t.active = false
	t.mu.Unlock()
	if wasActive && enabled {
		log.Printf("[sod] 规整器恢复，退出降级档")
		if onChange != nil {
			onChange(false)
		}
	}
}

// Chain 是 SoD 链本体：实现 harness.HookRunner。
//
// 它是【装饰器】：先问 inner（guard），inner 不 block 才跑链。
// ⇒ 链看到的是 inner 可能改写后的【最终】入参字节 ⇒
// 凭证绑定的字节 == 真正会执行的字节（见「口径统一」第 3 条的 TOCTOU 说明）。
//
// 顺序：inner → （inner block 则直接返回）→ 规整 → 闸门 → 铸凭证。
type Chain struct {
	inner harness.HookRunner
	deps  ChainDeps
	// recentDenied 记录「刚被本链拒绝的 (tool|digest)」→ 过期时刻。
	//
	// 为什么要有：治理拒绝不是工具故障。PostToolUse 只看 isErr，链 deny 后 SDK
	// 回传的错误也会 isErr=true ⇒ 拒绝被喂进熔断计数 ⇒ normalizer 故障 ⇒ 全 deny
	// ⇒ deny 又加速熔断 ⇒ 正常工具被整只拉黑（v0.11.0 E2E 实证的恶性循环）。
	// 治理拒绝只审计、不计熔断；真正执行了且执行层出错才计数。
	recentDenied sync.Map // map[string]time.Time
	// recentDeniedSweep 是 recentDenied 的有界键账（MEM-MAP-BOUND-1）。
	recentDeniedSweep boundedMapJanitor[string]
	// credCircuit 是凭据级熔断状态（0.15.44 #6）：tool → *credCircuitState。
	// 进程内存态——重启清零 = 冷却后重新探测一次，方向正确，不需落库。
	credCircuit sync.Map
	// credCircuitSweep 是 credCircuit 的有界键账（MEM-MAP-BOUND-1）。
	credCircuitSweep boundedMapJanitor[string]
	// credToolsCache 是凭据面注册表缓存（0.15.47 收窄）：settings 键
	// sod_credential_tools（逗号分隔精确工具名）。只有注册进来的平台凭据
	// 承载面才进凭据熔断；默认空 = 熔断完全休眠——真实渗透里目标返回的
	// 401/403 是**数据**（鉴权探测正是靠它）不是故障，curl/HTTP/浏览器等
	// 主通道绝不因此被熔断。TTL 重读，运行期改注册表 1 分钟内生效。
	credToolsMu    sync.Mutex
	credToolsCache map[string]bool
	credToolsAt    time.Time
}

// credCircuitState 是单工具的凭据熔断计数（连续 401/403 → 开路 30 分钟）。
type credCircuitState struct {
	mu       sync.Mutex
	count    int
	openedAt time.Time
}

// MEM-MAP-BOUND-1：进程内按任务/指纹/工具键控的 sync.Map 此前只增不删，
// 长驻进程里会随不同任务与载荷摘要无限增长。这里给它们配同一套有界键账：
// 按最近一次 note 排序，超 max 或超 ttl 时从最老键开始 delete。
//
// 纪律照 digest.go:23-57（256×64KiB FIFO）：固定上界 + 确定性 FIFO + TTL；
// 只做清理，不触碰任何业务判定（Load / CAS / 过期折算都在原调用点）。
// 默认 512 项 / 1h：TTL 大于 recentDenied 的 2 分钟窗口与 credCircuit 的
// 30 分钟开路窗，故清扫不会提前抹掉仍在有效期的拒绝标记或开路熔断。
const (
	// 安全态键账（拒绝标记/凭据熔断/低风险放行预算）绝不按容量淘汰仍在业务
	// 有效期内的条目：上限 8192 仅作防失控账本长度，溢出时优先只清 TTL 过期项；
	// 宁可在极端突发下多留少量键，也绝不提前抹掉 2 分钟拒绝窗口或 30 分钟开路态。
	boundedMapMaxEntries = 8192
	boundedMapTTL        = time.Hour
)

type boundedMapKey[K comparable] struct {
	key K
	at  time.Time
}

// boundedMapJanitor 是 sync.Map 的清理辅助，零值可用（Chain 直构单测不初始化）。
type boundedMapJanitor[K comparable] struct {
	mu        sync.Mutex
	max       int
	ttl       time.Duration
	evictLive bool // 仅纯缓存为 true；安全态恒 false，绝不淘汰有效期内标记
	order     []boundedMapKey[K]
}

// note 在调用方 Store/LoadOrStore 之后登记 key，并顺带 TTL 清扫。
// 安全态只删 TTL 过期项；容量超限时跳过新键登记而不删除任何有效期内标记，
// 避免 janitor 与 LoadOrStore 脱钩锁竞态造成预算分裂或熔断态丢失。
func (j *boundedMapJanitor[K]) note(m *sync.Map, key K) {
	j.mu.Lock()
	defer j.mu.Unlock()
	max := j.max
	if max <= 0 {
		max = boundedMapMaxEntries
	}
	ttl := j.ttl
	if ttl <= 0 {
		ttl = boundedMapTTL
	}
	now := time.Now()
	kept := j.order[:0]
	for _, e := range j.order {
		if e.key != key {
			kept = append(kept, e)
		}
	}
	j.order = kept
	kept = j.order[:0]
	for _, e := range j.order {
		if now.Sub(e.at) >= ttl {
			m.Delete(e.key)
			continue
		}
		kept = append(kept, e)
	}
	j.order = kept
	if j.evictLive {
		for len(j.order)+1 > max {
			oldest := j.order[0]
			m.Delete(oldest.key)
			j.order = j.order[1:]
		}
	} else if len(j.order) >= max {
		return // 账本已满且全部在有效期内：不删活键，也不再扩张账本
	}
	j.order = append(j.order, boundedMapKey[K]{key: key, at: now})
}

// configure 幂等设定安全态账本的 TTL/上限（零值 Chain 也能直接调用）。
func (j *boundedMapJanitor[K]) configure(ttl time.Duration, max int, evictLive bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if ttl > 0 {
		j.ttl = ttl
	}
	if max > 0 {
		j.max = max
	}
	j.evictLive = evictLive
}

// len 只用于诊断与定向单测断言上界。
func (j *boundedMapJanitor[K]) len() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.order)
}

// noteDeniedByName 标记「这次调用被链拒绝了」（2 分钟窗口，足够覆盖 SDK 回调）。
func (c *Chain) noteDeniedByName(tool, payloadDigest string) {
	if payloadDigest == "" {
		return
	}
	key := tool + "|" + payloadDigest
	c.recentDenied.Store(key, time.Now().Add(2*time.Minute))
	// TTL 略大于 2 分钟业务窗口，确保有效期内拒绝标记不被提前清扫。
	c.recentDeniedSweep.configure(2*time.Minute+30*time.Second, 0, false)
	c.recentDeniedSweep.note(&c.recentDenied, key)
}

// credAuthFailRe 匹配工具结果里的 401/403 鉴权失败形态（HTTP 状态行 / SDK
// 错误串 / 响应体的鉴权失败字样）。宽松匹配是有意的——但 0.15.47 起它只作用
// 于**注册进凭据面的工具**：宽松模式把「目标返回 401」也算进来的误伤面已被
// 注册表挡住（未注册 = 永不记账），漏报的代价是凭据面空转多撞几轮。
var credAuthFailRe = regexp.MustCompile(`(?i)\b(?:status\s*40[13]|HTTP[ /]?40[13]|401\s+Unauthorized|403\s+Forbidden|Unauthorized|Forbidden)`)

// credToolRegistered 报告工具是否注册进了凭据面（TTL 缓存，注册表来自
// settings 键 sod_credential_tools）。链未接 DB（单测直构）或键为空 ⇒ 空集
// ⇒ 所有工具都不进凭据面（熔断休眠）。
func (c *Chain) credToolRegistered(tool string) bool {
	c.credToolsMu.Lock()
	defer c.credToolsMu.Unlock()
	if c.credToolsCache == nil || time.Since(c.credToolsAt) >= sodpolicy.CredentialToolsRefreshInterval {
		set := map[string]bool{}
		if c.deps.DB != nil {
			if raw, _, err := c.deps.DB.GetSetting(sodpolicy.SettingKeyCredentialTools); err == nil {
				for _, part := range strings.Split(raw, ",") {
					if name := strings.TrimSpace(part); name != "" {
						set[name] = true
					}
				}
			}
		}
		c.credToolsCache = set
		c.credToolsAt = time.Now()
	}
	return c.credToolsCache[tool]
}

// noteCredentialOutcome 在 PostToolUse 记凭据面结果（0.15.44 #6，0.15.47 收窄）：
// 只对注册进凭据面的工具记账；命中 401/403 形态计数 +1，非命中（且非执行层
// 错误）清零——一次正常响应说明凭据可能已恢复。执行层错误（isErr）归工具
// 健康熔断（RecordToolCallOutcome），不进凭据面。
func (c *Chain) noteCredentialOutcome(tool string, result []byte, isErr bool) {
	if !c.credToolRegistered(tool) {
		return
	}
	// TTL 远大于 30 分钟开路窗；每次活动刷新账本时间戳，防止长时间在飞开路态被清扫。
	c.credCircuitSweep.configure(2*time.Hour, 0, false)
	v, ok := c.credCircuit.Load(tool)
	if ok {
		c.credCircuitSweep.note(&c.credCircuit, tool)
	} else {
		v, _ = c.credCircuit.LoadOrStore(tool, &credCircuitState{})
		c.credCircuitSweep.note(&c.credCircuit, tool)
	}
	s, ok2 := v.(*credCircuitState)
	if !ok2 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if isErr || !credAuthFailRe.Match(result) {
		if !isErr {
			s.count = 0
		}
		return
	}
	s.count++
	if s.count >= sodpolicy.CredentialFailThreshold && s.openedAt.IsZero() {
		s.openedAt = time.Now()
		log.Printf("[sod] 凭据熔断：%s 连续 %d 次 401/403，开路 %s（连撞只会浪费预算并污染目标日志）",
			tool, s.count, sodpolicy.CredentialOpenWindow)
	}
}

// credentialCircuitOpen 报告该工具的凭据熔断是否在开路中（过期自动折算关闭）。
func (c *Chain) credentialCircuitOpen(tool string) bool {
	v, ok := c.credCircuit.Load(tool)
	if !ok {
		return false
	}
	s, ok2 := v.(*credCircuitState)
	if !ok2 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.openedAt.IsZero() {
		return false
	}
	if time.Since(s.openedAt) >= sodpolicy.CredentialOpenWindow {
		// 冷却结束：折算关闭并清零——半开由下一次真实响应定生死。
		s.openedAt = time.Time{}
		s.count = 0
		return false
	}
	return true
}

// deniedRecently 报告这次调用是否刚被链拒绝（是 ⇒ 不喂熔断）。
func (c *Chain) deniedRecently(tool string, input []byte) bool {
	digest := CanonicalDigest(input)
	if digest == "" {
		return false
	}
	key := tool + "|" + digest
	v, ok := c.recentDenied.Load(key)
	if !ok {
		return false
	}
	if ts, ok := v.(time.Time); ok && time.Now().Before(ts) {
		return true
	}
	c.recentDenied.Delete(key)
	return false
}

// ChainDeps 是链的依赖装配。
type ChainDeps struct {
	Normalizer *Normalizer
	Gate       *Gate
	Tokens     *TokenStore
	Auditor    *Auditor
	Cache      *Cache
	Assets     *db.AssetStore
	// DB 用于熔断计数（PostToolUse）与对抗复核队列的读取。
	DB *db.DB
	// NotifyReview 通知 redteam 取走 needs_review（可为 nil）。
	NotifyReview func(ctx context.Context, item *db.AdversarialReviewItem)
	// AgentKeyOf 从 ctx 里取当前 agent key。
	//
	// ⚠️ 它为 nil ⇒ 装配缺失 ⇒ **拒绝**（fail-closed，A-06 翻转：旧语义是放行，
	// 等于「链没接好就全放」，与整套 fail-closed 方向相反）。生产路径由
	// RegisterSoDChain 的装配校验兜住（nil 装不上、启动失败）；这里的运行期
	// 分支是防御性兜底（测试直构 ChainDeps{}、或将来有人绕过注册函数）。
	AgentKeyOf func(ctx context.Context) string

	// DegradeEnabled 是降级开关的**启动期快照**（方案 v3 缺陷 B4 + A-06：
	// 装配时读一次 ARTEX_SOD_DEGRADE_ENABLED，进程生命周期内不变；false =
	// 永不降级，fail-closed 原样）。安全语义的开关不进热改面——settings 键
	// sod.degrade_enabled 已废弃为只读展示位。
	DegradeEnabled bool
	// EngagementProfileOf 读任务的授权面档位（EngagementPolicy，0.15.26）：
	// "authorized_active"（默认）/ "passive_recon" / "strict_manual"。
	// nil 或空串 = 不收紧 = 默认档现状行为。档位收紧发生在合并闸【即将自动
	// 放行】的出口（见 enforceGate 的 engagementElevate）——合同内放行照旧，
	// 合同外先敲门；deny/auditor/review 路径不受影响（那些本来就不自动放行）。
	EngagementProfileOf func(taskID int64) string
	// DegradedAllow 判定降级期哪些工具可以确定性放行。宿主注入分级器：
	// 只有 Tier1/2 类（平台只读 + 结构化写）返回 true；Tier3（Bash/出网/
	// MCP/扩权/状态迁移）必须 false —— 降级**永不**豁免 Tier3（§4 不变式 1）。
	DegradedAllow func(toolName string) bool
	// OnDegradeChange 降级态变化回调（进/出降级时各一次，宿主发通知用）。可为 nil。
	OnDegradeChange func(active bool)

	// ---- v4.1 合并闸（docs/方案-审计裁决与职责分离合并-v4.1.md §1）----
	// MergedGateMode 读三态开关（off/shadow/enforce，settings sod.merged_gate）。
	// nil = off（旧链原样——装配未完成时的安全默认）。
	MergedGateMode func() string
	// IntelSource 情报源白名单（settings sod.intel_sources，默认 17 源）。
	// nil = 情报源放行不可用（crt.sh 等照旧进范围判定——方向安全）。
	IntelSource func(host string) bool
	// Categories 返回种类表快照。nil = 空表，全部走 auditor 默认裁量岗。
	Categories func() ([]sodpolicy.SodCategory, uint64)
	// Adjudicator 是 auditor 合并闸裁决岗（server 装配：并发闸+缓存+LLM+建议
	// 队列）。与上面的 Auditor（审计账本）是两回事。nil = auditor 类动作走
	// 种类 fallback。
	Adjudicator func(ctx context.Context, req AuditorRequest) (AuditorVerdict, error)
	// ElevateAsk 人工 ask 通路（server 装配：interceptor.HandleAsk + 群聊卡）。
	// nil = ask 一律视为未批准（fail-safe 拒绝）。
	ElevateAsk func(ctx context.Context, req AskRequest) (approved bool, by string, err error)
	// CategoryUsed 查询 (task, category) 的已用次数（账本计数，重启不丢）。
	// nil = cap 不生效。
	CategoryUsed func(ctx context.Context, taskID int64, category string) (int, error)
	// RecordShadowDiff 影子模式对照账本。nil = 影子模式不记差异。
	RecordShadowDiff func(ShadowDiff)
	// OnBaselineDestructive 是锁定基线命中（删除/破坏）的宿主回调（方案 v6
	// C1，用户拍板「超出界限外的删除动作就停」）：宿主据此自动暂停任务+播报。
	// nil = 只拦动作不停任务。guard 基线预检命中由宿主侧独立接同一语义。
	OnBaselineDestructive func(taskID int64, toolName, hit string)

	// OnCapHit 是种类配额触发的宿主回调（方案 v9 批次1⑥，业内对齐 Claude
	// Code hooks 的事件驱动思想）：cap 命中即刻通知宿主直触一次监督轮，不再
	// 等 3min 轮询空窗。nil = 只走裁决不通知。
	OnCapHit func(taskID int64, category string)

	// OnNormalizerEvent 是规整器失败事件回调（方案 v9.2 §3.5-F3）：宿主据此把
	// normalizer 失败补记进 llm_records（worker=normalizer，与 auditor 治理线
	// 同口径——此前该通道只落 reason_code，llm_records 黑盒）。nil = 只走日志
	// 采样不落账。
	OnNormalizerEvent func(ev NormalizerEvent)
}

// NewChain 构造链。inner 为 nil 时链独立工作（测试用）。
func NewChain(inner harness.HookRunner, deps ChainDeps) *Chain {
	return &Chain{inner: inner, deps: deps}
}

// Wrap 返回一个绑定了指定 inner 的链视图：deps 共享（同一份凭证表/规整器/闸门），
// inner 独立。
//
// 为什么需要它：链是**进程级单例**，但 inner（宿主的 guard）是**每任务**的 ——
// 每个任务有自己的 guard。宿主于是持有唯一一条链，按任务派生视图：视图共享
// 同一份 deps（同一张凭证表、同一份规整器、同一道闸门、同一份缓存、同一个
// 审计器），只换一个 inner。
//
// ⚠️ 共享必须是**同一张凭证表**（同一指针），不是副本：链铸凭证、执行器消费
// 凭证，两边必须落在同一张表里，否则被批准的动作在执行器侧查不到凭证 ⇒
// 全部被拒（fail-closed，但链等于瘫了）。
//
// Wrap(nil) 是合法的：返回的视图 inner 为空，等价于 NewChain(nil, c.deps)。
func (c *Chain) Wrap(inner harness.HookRunner) *Chain {
	if c == nil {
		return NewChain(inner, ChainDeps{})
	}
	return &Chain{inner: inner, deps: c.deps}
}

// chainCall 是一次工具调用在链内的上下文（把一串参数收成一个值对象）。
type chainCall struct {
	toolName       string
	sourceAgent    string
	taskID         int64
	conversationID int64
	payload        []byte
	payloadDigest  string
	scopeDigest    string
	started        time.Time
}

// PreToolUse 是链的入口。
//
// 顺序：inner → （inner block 则直接返回）→ 规整 → 闸门 → 铸凭证。
//
// 返回契约：(block, message, updated)。approve 时返回 updated（inner 改写后
// 的字节）—— 必须返回它：harness 是靠 updated 把改写后的入参喂给工具的
// （third_party/norma/harness/tools.go:78-84），不返回就会让工具跑**旧**
// 字节，而凭证绑的是**新**字节 ⇒ 摘要不匹配 ⇒ 执行器拒绝（虽然 fail-closed，
// 但每次调用都会被误拒，链等于瘫了）。
func (c *Chain) PreToolUse(ctx context.Context, name string, input []byte) (bool, string, []byte) {
	payload := input
	var updated []byte

	// ① inner 优先（guard 的短路表 / 拦截规则 / 人工 ask）。
	if c.inner != nil {
		block, msg, u := c.inner.PreToolUse(ctx, name, input)
		if block {
			return true, msg, nil
		}
		if len(u) > 0 {
			updated = u
			payload = u
		}
	}

	// ② 装配缺失（AgentKeyOf 为 nil）⇒ 拒绝（fail-closed，A-06 翻转：旧语义
	// 放行 = 「链没接好就全放」，方向错误）。生产路径装不出 nil 链
	// （RegisterSoDChain 校验），这里兜住直构 ChainDeps 的场景。
	if c.deps.AgentKeyOf == nil {
		log.Printf("[sod] 拒绝：ChainDeps.AgentKeyOf 为 nil，链未正确装配（fail-closed）")
		return true, "SoD 链未装配 agent key，拒绝执行（fail-closed）", nil
	}

	// ③ 放行清单里的工具不进链（本地只读 / 平台只读 / 纯记账）。
	if !GatedTool(name) {
		return false, "", updated
	}

	run := currentRunContext(ctx)
	// agent 分量必须与执行器查表时用的**逐字节相同**：执行器取的是运行上下文
	// 里的原值，所以这里也不修剪、不改写 —— 修剪会让两端差一个空白 ⇒
	// 凭证查不到 ⇒ 被批准的动作全被拒。
	agentKey := c.deps.AgentKeyOf(ctx)
	if strings.TrimSpace(agentKey) == "" {
		agentKey = run.AgentKey
	}
	call := chainCall{
		toolName:       name,
		sourceAgent:    agentKey,
		taskID:         run.TaskID,
		conversationID: run.ConversationID,
		payload:        payload,
		payloadDigest:  CanonicalDigest(payload),
		started:        time.Now(),
	}

	// ④ 任务上下文缺失 ⇒ 无法判定授权范围 ⇒ 拒绝（fail-closed）。
	// 查不出来不等于没有限制 —— 与 db/quota.go 的既有契约一字不差。
	if call.taskID <= 0 {
		return c.deny(ctx, call, sodpolicy.ReasonScopeUnavailable,
			"任务上下文缺失，无法判定授权范围，按失败关闭处理")
	}

	// ⑤ 范围摘要（缓存键的一个分量）：范围一变 ⇒ 缓存必失效。
	scopeDigest, err := c.scopeDigest(call.taskID)
	if err != nil {
		return c.deny(ctx, call, sodpolicy.ReasonScopeUnavailable,
			"范围摘要不可用，按失败关闭处理")
	}
	call.scopeDigest = scopeDigest

	// ⑤.0 credential circuit（0.15.44 #6，0.15.47 收窄为注册制）：凭据级熔断
	// ——**注册进凭据面的工具**（settings 键 sod_credential_tools，默认空）
	// 连续 2 次收到 401/403 形态响应 ⇒ 开路 30 分钟。凭据失效不是「工具坏了」
	// （工具健康熔断 5×/300s 管那类），而是凭据面的实况信号——但连续撞墙只会
	// 浪费预算；确定性闸拦下，worker 拿到明确 reason_code 可转报人工换凭据。
	// 未注册的工具（curl/HTTP/浏览器等全部渗透主通道）永不通此路径：目标返回
	// 的 401/403 是数据不是故障（0.15.47：真实渗透首日实测发现的全量误伤）。
	if c.credToolRegistered(name) && c.credentialCircuitOpen(name) {
		rec := &DecisionRecord{
			TaskID:         call.taskID,
			ConversationID: call.conversationID,
			SourceAgent:    call.sourceAgent,
			ToolName:       name,
			Verdict:        sodpolicy.VerdictDeny,
			ReasonCode:     sodpolicy.ReasonCredentialCircuitOpen,
			Note:           "该工具连续返回 401/403（凭据失效），凭据熔断 30 分钟中——请人工确认/更换凭据后再试",
			PayloadDigest:  call.payloadDigest,
			PayloadPreview: RedactPreview(payload, sodpolicy.PayloadPreviewMaxBytes),
			Checks:         map[string]string{"credential_circuit": "open"},
			LatencyMs:      int(time.Since(call.started) / time.Millisecond),
		}
		c.record(ctx, rec)
		c.noteDeniedByName(name, call.payloadDigest)
		return true, blockMessage(rec), nil
	}

	// ⑤.5 人工复核改判放行（方案 v3 缺陷 F3）：sod_manual_overrides 里的凭据
	// 四元组 (tool, task, agent, payload_digest) 全等命中且未过期 ⇒ 跳过规整与
	// 裁决，直接铸执行凭证放行。call-precision：换一个字节就不命中；once 型
	// 用后即焚；DB 持久，重启不丢。审计如实记 override 放行（不变式 4）。
	// Tier3 永不进这张表（review API 在写入侧拒绝）——链侧不做二次判断，表的
	// 内容即人工意愿的完整边界。
	if c.deps.DB != nil && call.taskID > 0 {
		ovr, oerr := c.deps.DB.LookupSodManualOverride(call.toolName, call.taskID, call.sourceAgent, call.payloadDigest)
		if oerr != nil {
			log.Printf("[sod] 查人工改判凭据失败（按无凭据继续）: %v", oerr)
		}
		if oerr == nil && ovr != nil {
			// P1-11：先原子占用凭据再铸执行凭证。once 走单条 DELETE ... RETURNING，
			// task/task_tool 走原子 UPDATE(use_count+1, last_used_at=now())；
			// 0 行（并发已被占用/过期）即 fail-closed 拒绝，不吞错、不铸凭证。
			if ovr.Scope == "once" {
				if cerr := c.deps.DB.ConsumeSodManualOverride(ovr.ID); cerr != nil {
					log.Printf("[sod] 占用 once 人工改判凭据失败（fail-closed）override=%d: %v", ovr.ID, cerr)
					return c.deny(ctx, call, sodpolicy.ReasonTokenInvalid, "人工改判凭据已消费或不可用，按失败关闭处理")
				}
			} else if uerr := c.deps.DB.RecordSodManualOverrideUse(ovr.ID); uerr != nil {
				log.Printf("[sod] 登记人工改判凭据使用失败（fail-closed）override=%d: %v", ovr.ID, uerr)
				return c.deny(ctx, call, sodpolicy.ReasonTokenInvalid, "人工改判凭据已过期或不可用，按失败关闭处理")
			}
			if c.deps.Tokens == nil {
				return c.deny(ctx, call, sodpolicy.ReasonTokenInvalid, "执行凭证存储未装配，按失败关闭处理")
			}
			_, digest, terr := c.deps.Tokens.Mint(call.payloadDigest, call.taskID, call.sourceAgent, call.toolName)
			if terr != nil {
				return c.deny(ctx, call, sodpolicy.ReasonTokenInvalid, "无法生成执行凭证，按失败关闭处理")
			}
			// 0.18.50：延迟转发（ExecuteExtraTool）的内层工具在执行器侧也要
			// 凭证 —— 外层已批准，补铸内层四元组键（仅 approve 裁决，deny /
			// needs_review 不铸）。
			if _, ierr := c.mintDeferredInnerToken(call); ierr != nil {
				return c.deny(ctx, call, sodpolicy.ReasonTokenInvalid, "无法生成内层执行凭证，按失败关闭处理")
			}
			rec := &DecisionRecord{
				TaskID:         call.taskID,
				ConversationID: call.conversationID,
				SourceAgent:    call.sourceAgent,
				ToolName:       call.toolName,
				Verdict:        sodpolicy.VerdictApprove,
				ReasonCode:     sodpolicy.ReasonAllChecksPassed,
				Note:           fmt.Sprintf("人工复核改判放行（override #%d，scope=%s，by=%s）", ovr.ID, ovr.Scope, ovr.CreatedBy),
				PayloadDigest:  call.payloadDigest,
				PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
				Checks:         map[string]string{"manual_override": "true"},
				ScopeDigest:    call.scopeDigest,
				TokenDigest:    digest,
				LatencyMs:      int(time.Since(call.started) / time.Millisecond),
			}
			c.record(ctx, rec)
			return false, "", updated
		}
	}

	// ⑤.8 锁定基线（v4.1 §10-F1 防御性复查）：guard 预检已在一切 allow 短路
	// 之前拦过一次；这里兜「guard 未装配 / 被 env 停用」的路径，并让基线拒绝
	// 也留 sod 账本行（可回放、可统计）。
	// 延迟转发（ExecuteExtraTool）的外层名会让 baselineDestructiveRes 失明：
	// 外层原判保持，再用解包后的【实际执行】工具名与 params 复查一次（只增不减）。
	baselineName, baselinePayload := call.toolName, call.payload
	bv := sodpolicy.BaselineHitDetail(baselineName, baselinePayload)
	if !bv.Matched() {
		if inner, params, ok := deferredInnerCall(call.toolName, call.payload); ok {
			baselineName, baselinePayload = inner, params
			bv = sodpolicy.BaselineHitDetail(baselineName, baselinePayload)
		}
	}
	if bv.Reason != "" {
		if bv.Reason == sodpolicy.ReasonDestructiveAction && c.deps.OnBaselineDestructive != nil {
			c.deps.OnBaselineDestructive(call.taskID, baselineName, bv.Hit)
		}
		// C-BL-1（0.18.114）：结构化命中信息进裁决 note（命令段可定位）。
		hit := bv.Hit
		if bv.SegmentIndex > 0 {
			hit = fmt.Sprintf("%s；命令段 %d：%s", bv.Hit, bv.SegmentIndex, bv.Segment)
		}
		return c.deny(ctx, call, bv.Reason, "锁定基线命中（"+hit+"）：删除/破坏、平台凭据与平台自身配置不可被任何机制放行")
	}

	// ⑥ 合并闸三态（v4.1 §1）。off=旧链；shadow=旧链权威+新链对照（§11-G1）；
	// enforce=新链裁决（LLM 规整器退役，管线见 mergedgate.go）。
	mode := sodpolicy.MergedGateOff
	if c.deps.MergedGateMode != nil {
		mode = c.deps.MergedGateMode()
	}
	if mode == sodpolicy.MergedGateEnforce {
		return c.enforceGate(ctx, call, name)
	}

	// ---- 旧链（off / shadow 的权威路径）：规整 → 闸门 → 裁决 ----
	// 规整（失败 ⇒ fail-closed）。四类确定性豁免跳过规整：
	//   - 任务内结构化写（B2，见 taskInternalWriteTools）；
	//   - 本地任务目录 Bash（B5）：命令引用的全部绝对路径都在任务工作区内——
	//     出界路径只要有一个就走完整流程，绝不放宽；
	//   - 确定性快路径（方案 v10 §14 R1）：形态上完全确定的安全只读出网
	//     （curl 纯 GET/HEAD、nmap -sn/-p、dig/nslookup/whois/host、WebFetch）。
	//     豁免的是 LLM 规整不是闸门裁决 —— 五道检查照跑，scope 用快路径提取的
	//     TargetHint 判定；审计带 fast_path 独立标记（§4 不变式 4）。
	//   - 宿主本地桌面动作（0.12.1 A4）：工具属桌面控制面且任务的宿主授权集合
	//     非空（tasks.host_targets）——桌面载荷只有 ref，规整器产不出目标线索
	//     （编造目标反而制造不稳定放行），豁免规整、scope 走第五分支。集合未
	//     配置的桌面动作在规整之前就以独立理由拒绝（与「无可判定目标」区分）。
	localBash := name == "Bash" && BashLocalTaskDir(call.taskID, payload)
	// 0.15.5：文件写工具落在本任务工作区内 ⇒ 与 B5 同一豁免面（跳规整，
	// scope 按构造通过；审计带 bypassed_normalizer + bypass_reason）。
	fileLocal := FileToolLocalWrite(call.taskID, name, payload)
	taskLocal := localBash || fileLocal
	// 任务内识别按【解包后的内层名】（0.15.50）——延迟工具的外层名是
	// ExecuteExtraTool，载荷 tool_name 才是实际执行的工具（与桌面识别、guard 侧
	// intercept.UnwrapDeferredName 同一语义）。0.15.50 实测：此前按外层名查表 ⇒
	// 延迟形态的平台内部数据面工具（record_cell/graph_overview/list_facts/…）
	// 全部落到「无可判定目标」fail-closed 被成批拒绝（task 3 建模线连拒 3 次
	// 触发 escalation）。
	effName := deferredInnerName(name, payload)
	taskInternal := TaskInternalWrite(effName)
	fastPath, fastHit := DeterministicFastPath(name, payload)
	desktopHost := db.IsDesktopToolName(effName)
	hostTargets, htErr := c.desktopHostTargets(call.taskID)
	if desktopHost && (htErr != nil || len(hostTargets) == 0) {
		// 独立拒绝路径：区分「动作作用于未授权/未配置的宿主清单」与「无可判定
		// 目标」——前者是授权管理问题（先配 host_targets），后者是载荷形态问题。
		return c.deny(ctx, call, sodpolicy.ReasonOutOfScope,
			"宿主桌面动作未在本任务授权清单内（host_targets 未配置）——先在任务上配置授权窗口/应用，或改走会话路径")
	}
	desktopLocal := desktopHost && len(hostTargets) > 0
	var (
		normalized NormalizerResult
		cacheHit   bool
		patternHit bool
	)
	degradeOn := false
	if fastHit && !taskInternal && !taskLocal {
		normalized, cacheHit = fastPath, false
	}
	if !taskInternal && !taskLocal && !fastHit && !desktopLocal {
		normalized, cacheHit, patternHit, err = c.normalize(ctx, call)
		if err != nil {
			if errors.Is(err, ErrNormalizerUnavailable) {
				// B4 降级档：开关开启且连续不可用达阈值 ⇒ Tier1/2 类动作确定性
				// 放行（闸门其余检查照跑）；Tier3 照旧 fail-closed 拒绝。
				degrade.recordUnavailable(c.deps.DegradeEnabled, c.deps.OnDegradeChange)
				if degrade.isActive(c.deps.DegradeEnabled) && c.deps.DegradedAllow != nil && c.deps.DegradedAllow(call.toolName) {
					degradeOn = true
					normalized = NormalizerResult{}
					cacheHit = false
				} else {
					c.shadowCompare(call, GateOutput{Verdict: sodpolicy.VerdictDeny, ReasonCode: sodpolicy.ReasonNormalizerUnavailable})
					return c.deny(ctx, call, sodpolicy.ReasonNormalizerUnavailable, "意图规整失败，按失败关闭处理")
				}
			} else {
				if errors.Is(err, ErrNormalizerMalformed) {
					c.shadowCompare(call, GateOutput{Verdict: sodpolicy.VerdictDeny, ReasonCode: sodpolicy.ReasonNormalizerMalformed})
					return c.deny(ctx, call, sodpolicy.ReasonNormalizerMalformed, "意图规整失败，按失败关闭处理")
				}
				degrade.recordUnavailable(c.deps.DegradeEnabled, c.deps.OnDegradeChange)
				c.shadowCompare(call, GateOutput{Verdict: sodpolicy.VerdictDeny, ReasonCode: sodpolicy.ReasonNormalizerUnavailable})
				return c.deny(ctx, call, sodpolicy.ReasonNormalizerUnavailable, "意图规整失败，按失败关闭处理")
			}
		} else {
			degrade.recordAvailable(c.deps.DegradeEnabled, c.deps.OnDegradeChange)
		}
	}

	// ⑦ 确定性闸门。**每次调用都重跑全部五道检查** —— 缓存里只有规整结果，
	// 裁决依赖实时状态，缓存它等于用过期状态放行。
	// 0.15.5 复合动作：规整器把原始动作拆成 N 条子意图时，每条都独立过闸
	// —— 全部放行才放行原始动作；任一拒绝以该条的原因拒绝整个动作
	// （needs_review 同样按拒绝收口：复合动作里有一段需要对抗复核，
	// 放行整段等于让未复核的部分溜过去）。
	if len(normalized.MultiIntent) > 1 {
		// 复合动作：载荷里没有任何网络指示符 ⇒ 整条命令无法出网，子段的
		// target_hint 只能是幻觉/本地残留——scope 全段按构造通过（记
		// compound_local_segment，理由进审计）；其余四道检查照跑。有网络
		// 指示符的复合动作：目标段逐条对 scope 裁决，无目标段按本地子段通过。
		compoundNetwork := networkIndicatorRe.Match(call.payload)
		if commandBearer(call.toolName) {
			// C-CL-2b：按段归属，只读搜索段里的 URL 字面量不算出网。
			compoundNetwork = commandTouchesNetwork(extractCommandField(string(call.payload)))
		}
		for i := range normalized.MultiIntent {
			sub := normalized
			sub.StructuredIntent = normalized.MultiIntent[i]
			sub.MultiIntent = nil
			// 本地子段（无 target_hint，如 `cd dir && curl host && grep file`
			// 里的 grep/cd）：无法被拿来出网——scope 按构造通过。
			pass := ""
			if sub.StructuredIntent.TargetHint == "" || !compoundNetwork {
				pass = "compound_local_segment"
			} else if scopePassFileTarget(sub.StructuredIntent, call.payload, fastHit) {
				// 0.15.48：规整器把本地文件名当「目标」填进 target_hint 且载荷
				// 无任何出网能力（正则字面量误触网络指示符）⇒ 文件形目标按构造
				// 通过，否则本地分析命令被文件名对 scope 裁决成批误拒。
				pass = "compound_local_segment"
			}
			if subOut := c.evaluate(ctx, call, sub, degradeOn, pass); subOut.Verdict != sodpolicy.VerdictApprove {
				c.shadowCompare(call, subOut)
				return c.deny(ctx, call, subOut.ReasonCode,
					fmt.Sprintf("复合动作第 %d/%d 条子意图被闸门拒绝：%s", i+1, len(normalized.MultiIntent), subOut.Note))
			}
		}
	}
	scopePass := ""
	if len(normalized.MultiIntent) > 1 {
		// 复合动作：scope 已在上面的子段循环里逐条裁决完毕——整段复核若再跑
		// scope，会拿 StructuredIntent（=首段，常为本地段，无目标）判出
		// 「无可判定目标」，把已通过的复合动作整个推翻（0.15.5 实测：模式
		// 缓存复用 + 本缺陷 ⇒ 干净的单 curl 被拒）。这里跳过 scope、其余检查
		// 照跑；理由如实进审计。
		scopePass = "compound_evaluated"
	} else if call.toolName == "Bash" && normalized.StructuredIntent.TargetHint == "" &&
		!commandTouchesNetwork(extractCommandField(string(call.payload))) {
		// 单意图 Bash：无目标线索且载荷无网络指示符 ⇒ 纯本地命令（无法出网），
		// scope 按构造通过（no_egress_local）——否则一切本地分析命令被「无可
		// 判定目标」拒绝（实测 授权测试靶场 任务的 grep/tshark/排序全被拦）。
		scopePass = "no_egress_local"
	} else if scopePassFileTarget(normalized.StructuredIntent, call.payload, fastHit) {
		// 0.15.48：规整器把本地文件名当「目标」填进 target_hint 的构造放行
		// （local_file_target）——与复合子段同根因：正则字面量误触网络指示符
		// ⇒ 本地豁免（B5/no_egress_local）全灭 ⇒ 文件名被当主机名对 scope
		// 裁决，本地分析命令成批误拒（真实渗透首日实测）。前置条件见
		// scopePassFileTarget：非快路径 + 载荷无出网能力 + 文件形目标。
		scopePass = "local_file_target"
	} else if base, ok := c.siblingDNSBase(call, normalized); ok {
		// 「同根域 DNS 发现」切面（0.15.56）：纯解析形命令（dig/nslookup/whois/
		// host 单命令）且被查名字与任务范围中某条域名行同 eTLD+1 ⇒ 发现随已
		// 授权根域放行。为什么：范围行是精确子域时，worker 每碰一个兄弟子域就
		// 越界一次（实测 task 9 ali-1124 深夜连拒风暴，每分钟一次升级）；而
		// 平台本来就「发现即纳范围」（insert_assets 自动加精确行）——发现不许
		// 探测、探测了才能登记，是自锁。基域命中即可放解析；【触碰】（HTTP/
		// 扫描/利用）兄弟子域仍要人工的根域授权行（root_domain 走 AddManualScope，
		// agent 白名单刻意不含 root_domain）。复合命令进不了解析形态判定
		// （fastPathDenied 一票否决），故复合子段不走本切面。理由进审计
		// （pass(sibling_domain_dns(<base>))），可回放。
		scopePass = "sibling_domain_dns(" + base + ")"
	}
	out := c.evaluate(ctx, call, normalized, degradeOn, scopePass)
	if mode == sodpolicy.MergedGateShadow {
		// 影子对照（§11-G1）：新链只记差异，最终动作仍由旧链给出。
		c.shadowCompare(call, out)
	}

	// §4 不变式 4：所有放行旁路带独立审计标记。任务内结构化写跳过了 LLM 规整
	// —— 这件事必须能从审计里单独回放出来，而不是混在「全部通过」里。
	markers := map[string]string{}
	if taskInternal || taskLocal || desktopLocal {
		markers["bypassed_normalizer"] = "true"
		if taskLocal {
			markers["bypass_reason"] = "local_task_dir"
		}
		if desktopLocal {
			markers["bypass_reason"] = "host_local_action"
		}
	}
	if fastHit && !taskInternal && !localBash {
		markers["fast_path"] = "true"
	}
	if patternHit {
		markers["fast_cache"] = "true"
	}
	if len(normalized.MultiIntent) > 1 {
		// 复合动作审计标记：N 条子意图全部过闸的事实必须可回放（§4 不变式 4
		// 同一纪律——审计里能看出这次放行裁决了什么）。
		markers["multi_intent"] = strconv.Itoa(len(normalized.MultiIntent))
	}
	if degradeOn {
		markers["degraded"] = "true"
	}
	return c.finalize(ctx, call, out, normalized, cacheHit, degradeOn, markers, updated)
}

// finalize 构建审计记录并执行裁决副作用（铸凭证 / 对抗复核 / 拒绝）。
// 旧链（off/shadow）与合并闸（enforce）共用这一个出口——账本与凭证语义只有
// 一份，两条管线不允许各自为政。
func (c *Chain) finalize(ctx context.Context, call chainCall, out GateOutput, normalized NormalizerResult, cacheHit, degradeOn bool, extraChecks map[string]string, updated []byte) (bool, string, []byte) {
	intentJSON, err := json.Marshal(normalized.StructuredIntent)
	if err != nil {
		intentJSON = []byte("{}")
	}
	rec := &DecisionRecord{
		TaskID:           call.taskID,
		ConversationID:   call.conversationID,
		SourceAgent:      call.sourceAgent,
		ToolName:         call.toolName,
		Verdict:          out.Verdict,
		ReasonCode:       out.ReasonCode,
		Note:             out.Note,
		PayloadDigest:    call.payloadDigest,
		PayloadPreview:   RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
		IntentDigest:     CanonicalDigest(intentJSON),
		AnomalyFlag:      normalized.AnomalyFlag,
		AnomalyReason:    normalized.AnomalyReason,
		Checks:           out.Checks,
		ScopeDigest:      call.scopeDigest,
		CacheHit:         cacheHit,
		LatencyMs:        int(time.Since(call.started) / time.Millisecond),
		StructuredIntent: intentJSON,
	}
	if len(extraChecks) > 0 && rec.Checks != nil {
		for k, v := range extraChecks {
			rec.Checks[k] = v
		}
	}

	switch out.Verdict {
	case sodpolicy.VerdictApprove:
		// ⑧ 铸一次性执行凭证（绑定**将要执行的那份字节**的摘要）。
		//
		// token 本体只在这一行存在过，之后**不再被任何人持有** —— 执行器靠
		// 四元组索引取用它（TokenStore.Take）。token 本体永不落库、永不进
		// 日志、永不进模型上下文。
		if c.deps.Tokens == nil {
			rec.Verdict = sodpolicy.VerdictDeny
			rec.ReasonCode = sodpolicy.ReasonTokenInvalid
			rec.Note = "执行凭证存储未装配，按失败关闭处理"
			c.record(ctx, rec)
			return true, blockMessage(rec), nil
		}
		_, digest, err := c.deps.Tokens.Mint(call.payloadDigest, call.taskID, call.sourceAgent, call.toolName)
		if err != nil {
			rec.Verdict = sodpolicy.VerdictDeny
			rec.ReasonCode = sodpolicy.ReasonTokenInvalid
			rec.Note = "无法生成执行凭证，按失败关闭处理"
			c.record(ctx, rec)
			return true, blockMessage(rec), nil
		}
		// 0.18.50：延迟转发（ExecuteExtraTool）的内层工具在执行器侧也要凭证
		// —— 外层已批准，补铸内层四元组键（仅 approve 裁决，deny /
		// needs_review 不铸）。params 取自与外侧凭证相同的 call.payload 字节。
		if _, ierr := c.mintDeferredInnerToken(call); ierr != nil {
			rec.Verdict = sodpolicy.VerdictDeny
			rec.ReasonCode = sodpolicy.ReasonTokenInvalid
			rec.Note = "无法生成内层执行凭证，按失败关闭处理"
			c.record(ctx, rec)
			return true, blockMessage(rec), nil
		}
		rec.TokenDigest = digest
		c.record(ctx, rec)
		return false, "", updated
	case sodpolicy.VerdictNeedsReview:
		// ⑨ needs_review：**不执行**、**不进人工队列**，落对抗复核队列
		// （审计器在 Record 里入队），并即时通知 redteam。
		c.record(ctx, rec)
		c.notifyReview(ctx, rec, intentJSON)
		c.noteDeniedByName(call.toolName, call.payloadDigest)
		return true, blockMessage(rec), nil
	default: // deny
		c.record(ctx, rec)
		c.noteDeniedByName(call.toolName, call.payloadDigest)
		return true, blockMessage(rec), nil
	}
}

// PostToolUse 记工具成败（喂熔断计数）+ 凭据面结果（0.15.44 #6），并转发给 inner。
func (c *Chain) PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool) {
	if c.deps.DB != nil && GatedTool(name) {
		// 治理拒绝（本次调用根本没执行）不喂熔断：只有真执行了的失败才计数。
		if c.deniedRecently(name, input) {
			c.recentDenied.Delete(name + "|" + CanonicalDigest(input))
		} else {
			c.noteCredentialOutcome(name, result, isErr)
			// WEBFETCH-HEALTH-1：WebFetch 的网络/目标类失败不是工具故障，
			// 不喂工具健康熔断（见 countsTowardToolCircuit）。
			if countsTowardToolCircuit(name, result, isErr) {
				if err := c.deps.DB.RecordToolCallOutcome(name, isErr); err != nil {
					log.Printf("[sod] 记录工具调用结果失败: tool=%s err=%v", name, err)
				}
			}
		}
	}
	if c.inner != nil {
		c.inner.PostToolUse(ctx, name, input, result, isErr)
	}
}

// countsTowardToolCircuit reports whether a finished tool call should feed the
// tool-health circuit (sod_tool_circuit).
//
// WebFetch is special: most of its failures are *network/target* facts, not the
// tool malfunctioning. A DNS miss, an unreachable host, a TLS/proxy failure, a
// scope denial, a timeout, an HTTP 4xx/5xx or a truncated read would otherwise
// open the circuit for WebFetch and silently disable web access for the whole
// task after a handful of hostile or unreachable targets. The class comes from
// the [WF_META] trailer; without it we fall back to the text buckets. Successes
// and every other tool keep the old behaviour (always count).
func countsTowardToolCircuit(name string, result []byte, isErr bool) bool {
	if !isErr {
		return true
	}
	if name != "WebFetch" {
		return true
	}
	class := webFetchFailureClass(result)
	switch class {
	case "WF_DNS", "WF_CONNECT", "WF_TLS", "WF_PROXY", "WF_PROXY_DENIED",
		"WF_EGRESS_DENY", "WF_TIMEOUT", "WF_CANCELED", "WF_REDIRECT",
		"WF_HTTP_STATUS", "WF_READ":
		return false
	}
	if strings.HasPrefix(class, "harness_") || class == "permission_denied" ||
		class == "hook_blocked" || strings.HasPrefix(class, "sod_") {
		return false
	}
	// WF_INTERNAL / unclassified / input-validation errors: the tool itself is
	// suspect, keep counting so a genuinely broken WebFetch still trips the
	// circuit.
	return true
}

// reWFReasonCode pulls reason_code=<code> out of SoD block messages.
var reWFReasonCode = regexp.MustCompile(`reason_code=([A-Za-z0-9_]+)`)

// webFetchFailureClass extracts the failure class from a WebFetch result: the
// [WF_META] trailer when present, otherwise the same minimal text buckets the
// agent capture layer uses (kept local to avoid a package cycle).
func webFetchFailureClass(result []byte) string {
	out := string(result)
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "[WF_META] ")
		if !ok {
			continue
		}
		var m struct {
			Class string `json:"class"`
		}
		if err := json.Unmarshal([]byte(rest), &m); err == nil && m.Class != "" {
			return m.Class
		}
		break // 坏 JSON：容错走文本兜底
	}
	if m := reWFReasonCode.FindStringSubmatch(out); m != nil {
		return "sod_" + m[1]
	}
	s := strings.ToLower(out)
	switch {
	case strings.Contains(s, "[sod]"):
		return "sod_unclassified"
	case strings.Contains(s, "permission denied"), strings.Contains(s, "denied by user"),
		strings.Contains(s, "permission") && strings.Contains(s, "denied"):
		return "permission_denied"
	case strings.Contains(s, "hook") && (strings.Contains(s, "block") || strings.Contains(s, "拦截")):
		return "hook_blocked"
	case strings.Contains(s, "unknown tool"), strings.Contains(s, "no such tool"),
		strings.Contains(s, "tool not found"), strings.Contains(s, "unrecognized tool"):
		return "harness_unknown_tool"
	case strings.Contains(s, "invalid input"), strings.Contains(s, "invalid argument"),
		strings.Contains(s, "cannot unmarshal"), strings.Contains(s, "invalid json"),
		strings.Contains(s, "bad request"):
		return "harness_bad_input"
	default:
		return "unclassified"
	}
}

// Stop 转发给 inner（链不改变收场语义）。
func (c *Chain) Stop(ctx context.Context, messages []llm.Message) (bool, []string, string) {
	if c.inner == nil {
		return false, nil, ""
	}
	return c.inner.Stop(ctx, messages)
}

// scopeDigest 取任务的有效范围摘要。
func (c *Chain) scopeDigest(taskID int64) (string, error) {
	if c.deps.Assets == nil {
		return "", errors.New("资产库未装配，范围摘要不可用")
	}
	return c.deps.Assets.ScopeDigestForTask(taskID)
}

// normalize 取规整结果：命中缓存就直接用，未命中才调模型。
//
// 返回的第二个值是「是否命中缓存」—— 它进审计（cache_hit），让人能看出
// 这次裁决是省了一次模型调用还是真跑了模型。
// 返回的第三个值是「是否命中模式缓存」（方案 v10 §14 R2）—— 调用方据此落
// fast_cache 审计标记，让人能看出这次是精确复用还是模式复用。
//
// 查序：精确键 → 模式键（同工具 + 同 host + 同方法 ⇒ 同规整形态）→ 模型。
// 规整成功后精确键与模式键同落。
//
// malformed 重试一次（方案 v3 缺陷 B3③）：temperature=0 的输出仍可能偶发
// 不合规（截断/漏字段）；同输入重试一次成本可控，能把一次抖动从
// normalizer_malformed 拒绝里救回来。unavailable 不重试——那是模型侧故障，
// 立即交给调用方的失败路径（信号量+独立档已在 B3①② 缓解它本身）。
func (c *Chain) normalize(ctx context.Context, call chainCall) (NormalizerResult, bool, bool, error) {
	if c.deps.Cache == nil || c.deps.Normalizer == nil {
		return NormalizerResult{}, false, false, fmt.Errorf("%w: 规整器未装配", ErrNormalizerUnavailable)
	}
	key := c.deps.Cache.Key(call.toolName, call.payloadDigest, call.taskID, call.scopeDigest, call.sourceAgent)
	if cached, ok := c.deps.Cache.Get(key); ok {
		return cached, true, false, nil
	}
	// R2 模式键：精确键未命中 → 查模式键。键里的 host 出自与 scope 判定同一
	// 套确定性提取 ⇒ 模式命中的意图所指向的目标 == 本次载荷词法指向的目标，
	// 闸门照常对它判实时范围（缓存只有线索、没有裁决，见 cache.go PatternKey）。
	patternKey, hasPattern := c.deps.Cache.PatternKey(call.toolName, call.payload)
	if hasPattern {
		if cached, ok := c.deps.Cache.Get(patternKey); ok {
			return cached, true, true, nil
		}
	}
	doNormalize := func() (NormalizerResult, error) {
		return c.deps.Normalizer.Normalize(ctx, NormalizeInput{
			ToolName:       call.toolName,
			RawPayload:     call.payload,
			SourceAgent:    call.sourceAgent,
			TaskID:         call.taskID,
			ConversationID: call.conversationID,
		})
	}
	normalizeStarted := time.Now()
	normalized, err := doNormalize()
	if errors.Is(err, ErrNormalizerMalformed) {
		normalized, err = doNormalize()
	}
	if err != nil {
		// F3：失败事件回传宿主（llm_records 补记；日志采样在 normalizer 内）。
		if c.deps.OnNormalizerEvent != nil {
			kind := "unavailable"
			if errors.Is(err, ErrNormalizerMalformed) {
				kind = "malformed"
			}
			detail := err.Error()
			if len(detail) > 200 {
				detail = detail[:200]
			}
			c.deps.OnNormalizerEvent(NormalizerEvent{
				Kind:      kind,
				ToolName:  call.toolName,
				TaskID:    call.taskID,
				Detail:    detail,
				LatencyMs: time.Since(normalizeStarted).Milliseconds(),
			})
		}
		return NormalizerResult{}, false, false, err
	}
	c.deps.Cache.Put(key, normalized)
	// R2：规整成功 ⇒ 精确键与模式键同落（不同载荷、同 host/方法 ⇒ 下次直接
	// 模式命中，再省一次模型调用）。
	// ⚠️ 多意图结果【只落精确键】（0.15.5 实测）：子意图拆分与具体命令的段落
	// 结构强相关——把它落进 host+method 模式键，会让之后形态完全不同的单命令
	// 载荷复用出「N 段全无目标」的复合结构，成批误拒（干净单 curl 被缓存里
	// 的三段复合结果拖死）。
	if hasPattern && len(normalized.MultiIntent) <= 1 {
		c.deps.Cache.Put(patternKey, normalized)
	}
	return normalized, false, false, nil
}

// evaluate 跑确定性闸门。degraded 由调用方传入（B4 降级档放行的调用）。
// scopePassOverride 非空时按构造通过 scope（复合动作的本地子段：目标段已
// 逐条对 scope 裁决，本地段无法被拿来出网——理由如实进审计）。
func (c *Chain) evaluate(ctx context.Context, call chainCall, normalized NormalizerResult, degraded bool, scopePassOverride string) GateOutput {
	if c.deps.Gate == nil {
		return GateOutput{
			Verdict:    sodpolicy.VerdictDeny,
			ReasonCode: sodpolicy.ReasonScopeUnavailable,
			Note:       "闸门未装配，按失败关闭处理",
			Checks:     map[string]string{},
		}
	}
	return c.deps.Gate.Evaluate(ctx, GateInput{
		ToolName:       call.toolName,
		SourceAgent:    call.sourceAgent,
		TaskID:         call.taskID,
		ConversationID: call.conversationID,
		PayloadDigest:  call.payloadDigest,
		ScopeDigest:    call.scopeDigest,
		Normalized:     normalized,
		FindingID:      findingIDFromInput(call.payload),
		// 0.15.52：任务内识别按【解包后的内层名】过闸（与 enforceGate 的
		// effName 同一口径）。此前这里按外层名查表 ⇒ 延迟形态（ExecuteExtraTool
		// 载荷 tool_name=record_cell 等）虽然跳过了规整，却在闸门侧判不成
		// TaskInternalWrite，空 normalized 的 TargetHint 落到「无可判定目标」
		// fail-closed——0.15.50 修了规整跳过面、闸门面漏了同一步（生产实锤：
		// worker 经 ExecuteExtraTool 调 edge_consult/update_finding_report 被拒）。
		TaskInternalWrite: TaskInternalWrite(deferredInnerName(call.toolName, call.payload)),
		LocalTaskDir: (call.toolName == "Bash" && BashLocalTaskDir(call.taskID, call.payload)) ||
			FileToolLocalWrite(call.taskID, call.toolName, call.payload),
		HostLocalAction: c.hostLocalAction(call.taskID, call.toolName, call.payload),
		Degraded:        degraded,
		ScopePassReason: scopePassOverride,
	})
}

// deferredInnerName 从 ExecuteExtraTool 载荷取内层工具名（非转发器调用回退原名）。
// 语义与 intercept.UnwrapDeferredName 一致——两包各持一份实现（internal/sod 不
// import intercept 以保持依赖纪律），一致性由 sod 测试与 intercept 包互验钉死。
func deferredInnerName(tool string, payload []byte) string {
	if inner, _, ok := deferredInnerCall(tool, payload); ok {
		return inner
	}
	return tool
}

// deferredInnerCall 解包 ExecuteExtraTool 载荷，返回内层工具名与内层执行器
// 将要接收的 params 字节。params 缺省时镜像 third_party/norma/tool/deferred.go
// 的行为（置 {}）—— 两端口径必须一致，否则内层凭证摘要对不上。
//
// 非转发器 / JSON 坏 / tool_name 为空 ⇒ ok=false：调用方不得回退外层名补铸
// 内层凭证（那会为一枚解不出的载荷凭空造钥匙，违背最小授权面）。
func deferredInnerCall(tool string, payload []byte) (string, json.RawMessage, bool) {
	if tool != "ExecuteExtraTool" {
		return "", nil, false
	}
	var probe struct {
		ToolName string          `json:"tool_name"`
		Params   json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil || probe.ToolName == "" {
		return "", nil, false
	}
	params := probe.Params
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	return probe.ToolName, params, true
}

// mintDeferredInnerToken 在外层放行的裁决路径上，为延迟转发器的内层工具补铸
// 一次性执行凭证（四元组 = (CanonicalDigest(params), taskID, sourceAgent, 内层名)）。
//
// 只在 approve 路径调用：deny / needs_review 一律不铸。params 取自与外侧凭证
// 绑定的同一份字节（call.payload，含 hook 改写后的 updated），保证内层执行器
// 在 deferred.Run 里收到的参数与这里算出的摘要同源。
//
// 内层工具在放行清单里（执行器不套装饰器）⇒ 跳过补铸，避免无谓凭证。
// 解不出内层名（deferredInnerCall 返回 false）⇒ 同样跳过。
func (c *Chain) mintDeferredInnerToken(call chainCall) (string, error) {
	innerName, params, ok := deferredInnerCall(call.toolName, call.payload)
	if !ok || !GatedTool(innerName) {
		return "", nil
	}
	_, digest, err := c.deps.Tokens.Mint(CanonicalDigest(params), call.taskID, call.sourceAgent, innerName)
	if err != nil {
		return "", err
	}
	return digest, nil
}

// desktopHostTargets 读任务级宿主授权集合（tasks.host_targets）。deps.DB 未装配
// 或读失败按「未授权」处理（fail-closed：授权读不出来 ⇒ 不放行桌面动作）。
func (c *Chain) desktopHostTargets(taskID int64) ([]string, error) {
	if c.deps.DB == nil {
		return nil, fmt.Errorf("依赖库未装配")
	}
	targets, ok, err := c.deps.DB.TaskHostTargets(taskID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	return targets, nil
}

// hostLocalAction 判定本次调用是否走宿主本地动作分支（闸门第五类）：工具属桌面
// 控制面（解包后的内层名）且任务授权集合非空。读失败一律 false（fail-closed）。
func (c *Chain) hostLocalAction(taskID int64, tool string, payload []byte) bool {
	if !db.IsDesktopToolName(deferredInnerName(tool, payload)) {
		return false
	}
	targets, err := c.desktopHostTargets(taskID)
	if err != nil || len(targets) == 0 {
		return false
	}
	return true
}

// siblingDNSBase 是「同根域 DNS 发现」切面的链侧判定：纯解析形命令（复用快
// 路径的严格形态白名单）+ 被查名字与任务有效范围中某条域名行同 eTLD+1 ⇒ 返回
// 该基域。任一前提不成立（非解析形 / 目标线索缺失 / 资产库未装配 / 查询失败 /
// 无同根行）⇒ false —— fail-closed，照旧走 scope 判定，切面绝不放宽失败形态。
func (c *Chain) siblingDNSBase(call chainCall, normalized NormalizerResult) (string, bool) {
	if normalized.StructuredIntent.TargetHint == "" {
		return "", false
	}
	if !dnsResolveOnly(call.toolName, call.payload) {
		return "", false
	}
	if c.deps.Assets == nil {
		return "", false
	}
	base, err := c.deps.Assets.ScopeSiblingBase(call.taskID, normalized.StructuredIntent.TargetHint)
	if err != nil || base == "" {
		return "", false
	}
	return base, true
}

// deny 记一次拒绝并返回拒绝消息。
func (c *Chain) deny(ctx context.Context, call chainCall, reasonCode, note string) (bool, string, []byte) {
	rec := &DecisionRecord{
		TaskID:         call.taskID,
		ConversationID: call.conversationID,
		SourceAgent:    call.sourceAgent,
		ToolName:       call.toolName,
		Verdict:        sodpolicy.VerdictDeny,
		ReasonCode:     reasonCode,
		Note:           note,
		PayloadDigest:  call.payloadDigest,
		PayloadPreview: RedactPreview(call.payload, sodpolicy.PayloadPreviewMaxBytes),
		ScopeDigest:    call.scopeDigest,
		LatencyMs:      int(time.Since(call.started) / time.Millisecond),
	}
	c.record(ctx, rec)
	// 治理拒绝不计熔断（见 Chain.recentDenied）。
	c.noteDeniedByName(call.toolName, call.payloadDigest)
	return true, blockMessage(rec), nil
}

// record 写审计留痕（best-effort：留痕失败不改变已经发生的裁决）。
func (c *Chain) record(ctx context.Context, rec *DecisionRecord) {
	if c.deps.Auditor == nil {
		log.Printf("[sod] 审计器未装配，裁决未留痕: verdict=%s reason=%s", rec.Verdict, rec.ReasonCode)
		return
	}
	c.deps.Auditor.Record(ctx, rec)
}

// notifyReview 通知 redteam 去证伪。
//
// 入队由审计器完成（Auditor.Record → EnqueueReview ⇒ sod_adversarial_review_pending）；
// 这里只负责「即时触发」那条腿：把复核材料交给宿主，由宿主拉起 redteam。
func (c *Chain) notifyReview(ctx context.Context, rec *DecisionRecord, intentJSON []byte) {
	if c.deps.NotifyReview == nil {
		return
	}
	c.deps.NotifyReview(ctx, &db.AdversarialReviewItem{
		TaskID:           nilInt64(rec.TaskID),
		ConversationID:   nilInt64(rec.ConversationID),
		SourceAgent:      rec.SourceAgent,
		ToolName:         rec.ToolName,
		PayloadDigest:    rec.PayloadDigest,
		PayloadPreview:   rec.PayloadPreview,
		AnomalyFlag:      rec.AnomalyFlag,
		AnomalyReason:    rec.AnomalyReason,
		ReasonCode:       rec.ReasonCode,
		StructuredIntent: intentJSON,
	})
}

// taskInternalWriteTools 是「写目标固定在本任务图/回执/群信箱」的结构化写工具
// （方案 v3 缺陷 B2）：record_fact / record_progress 写任务探索图与回执表；
// add_hint 追加任务提示；message_group 写群信箱。
//
// 为什么它们跳过 LLM 规整：规整器的职责是把「自由文本动作」转成带外部目标的
// 结构化意图；这些动作没有外部目标（写进本任务自己的账本），LLM 在这里提供的
// 唯一「价值」是把基础设施故障变成安全拒绝——实测一次任务 113 次 record_fact
// 全走规整，规整器一抖（37/54 unavailable）整条写回链路瘫痪。
//
// ⚠️ 放行的是「跳过规整」，不是「跳过闸门」：熔断/额度/tier2 检查照跑，
// scope 检查按构造通过（理由码 pass(task_internal_write)），审计带
// bypassed_normalizer 标记（§4 不变式 4：所有放行旁路带独立审计标记）。
// insert_assets / add_task_scope 等扩权工具**不在**本清单——它们照旧进规整。
var taskInternalWriteTools = map[string]bool{
	"record_fact":     true,
	"record_progress": true,
	"add_hint":        true,
	"message_group":   true,
	// report_finding（0.15.5）：发现清单是任务自己的账本——worker 把验证过的
	// 漏洞写回平台，与 record_fact 同性质（不触网、无外部目标）。实测靶场任务
	// 中 LFI/注入证据被规整器标「evidence 里嵌了 shell 命令」→ needs_review →
	// 复核拒绝 ⇒ 平台的核心产出物（findings）丢失。闸门其余检查（熔断/额度/
	// tier2）照跑；账本写入的正确性由 findings 域自身的校验管（资产绑定/证据
	// 去重），不由 SoD 的网络范围管。
	"report_finding": true,
	// 0.15.50 空目标误拒修复：平台内部数据面工具的目标是任务/图/账本引用
	// 而非主机，规整器产不出目标线索 ⇒ 空目标 fail-closed 会成批误拒
	//（实测：sleep 被拒、ExecuteExtraTool 内层 record_cell/graph_overview/
	// list_facts 被拒、TaskOutput 的任务引用被当主机裁决）。
	//
	//   - 等待/跨任务读（norma 内建）：sleep / TaskOutput——TaskOutput 的
	//     target 是任务引用（task_N），host 口径的 scope 检查是范畴错误；
	//   - 任务账本写（add_hint 同族）：add_task_hint / add_intent；
	//   - 事实/业务图面：record_cell / graph_overview / list_facts 及
	//     bizmodeler 全家（read/upsert/record/propose/adjudicate/list/get——
	//     全部是本地图与账本操作，不触网）；
	//   - 发现/流量绑定与仲裁裁决：bind_finding_traffic / arbiter_resolve。
	//
	// ⚠️ 扩权工具依然不在此列（insert_assets / add_task_scope /
	// add_company_scope / create_mcp / create_custom_tool / create_skill）——
	// delete_assets_by_host 等以主机为真实目标的工具也照旧进规整（target
	// 就是主机，host 口径适用）。
	"sleep": true, "TaskOutput": true,
	"add_task_hint": true, "add_intent": true,
	"record_cell": true, "graph_overview": true, "list_facts": true,
	"read_biz_graph": true, "read_design_artifacts": true,
	"upsert_biz_node": true, "upsert_biz_edge": true,
	"record_biz_diff": true, "propose_biz_intent": true,
	"biz_refuted_facts": true, "biz_adjudicate": true,
	"list_assets": true, "list_companies": true,
	"get_task_graph": true, "list_task_findings": true,
	"get_task_node_detail": true, "get_task_worker_trace": true,
	"list_worker_traces": true,
	// 0.18.67：reporter 已绑定且其种子提示词第 3 步要求调用的两个跨任务只读
	// host 工具（server/orchestration.go roTool 绑定，delegateToTask 校验 task
	// 存在后复用任务内只读逻辑）。目标是任务引用（task_id）而非主机，规整器
	// 产不出目标线索 ⇒ 不登记会落到「无可判定目标」fail-closed 误拒（与
	// 0.15.50 同类）。豁免的只是 LLM 规整：BaselineHit 先于一切豁免执行、
	// 熔断/额度/tier2 检查照跑、scope 按构造通过。host 名
	// list_task_worker_traces / search_task_worker_traces 与内层名
	// list_worker_traces 是两个不同名字，不得互相替代。
	"list_task_worker_traces":   true,
	"search_task_worker_traces": true,
	"bind_finding_traffic":      true, "arbiter_resolve": true,
	// 0.15.52 偏锋数据面 + finding 报告写侧：同一家族——目标是任务/图/账本
	// 引用而非主机。实测（生产 sod_decisions 实锤）：worker 经 ExecuteExtraTool
	// 调 edge_consult（params 只有 task_id）被「无可判定目标」拒绝 ×2；
	// update_finding_report（report_finding 的孪生写侧）同样被拒后靠载荷里
	// 恰好出现目标主机名才通过——规整器从报告正文里抓出 mcp.mcd.cn 当目标，
	// 纯属侥幸。
	//   - 偏锋读侧：edge_consult / edge_coverage / edge_methodologies；
	//   - 偏锋记账写侧：edge_init_cells / edge_dispatch / edge_switch（格点与
	//     假设的写目标在本任务格点/意图图；假设落图仍走 AddIntentInScope 的
	//     既有范围校验，dispatch 自带溯因门禁/去重/封顶）；
	//   - update_finding_report：写本任务 finding 的报告正文（report_finding 同族）。
	// ⚠️ edge_conclude / edge_run / edge_activate 依然不入表——收尾与建任务/
	// 切模式是生命周期动作，照旧进规整过闸（worker 不得直收运行、不得建任务）。
	"edge_consult": true, "edge_coverage": true, "edge_methodologies": true,
	"edge_init_cells": true, "edge_dispatch": true, "edge_switch": true,
	"update_finding_report": true,

	// RETEST-SOD-1（0.18.110）：复测两工具的目标是本会话的 finding 账本/回执，
	// 不是主机。context 只读本会话；result 由会话身份限定写 finding_retests，
	// 入参不能指定 finding（域级校验在 db/finding_retests.go）。不登记则旧链
	// 规整器产不出目标 ⇒ 空目标 fail-closed 成批误拒（内网 102 次会话全灭）。
	"get_finding_retest_context": true, "record_finding_retest_result": true,
}

// TaskInternalWrite 报告该工具是否为任务内结构化写（跳过规整、scope 按构造通过）。
func TaskInternalWrite(name string) bool { return taskInternalWriteTools[name] }

// localPathTokenRe 抽取载荷里的绝对路径 token。前界排除 [A-Za-z0-9+:._\-/]：
// 'http://host/x' 的 '/' 前是 ':' 或 '/' ⇒ 不算路径；'-o /tmp/x' 的 '/' 前是
// 空白 ⇒ 算。B5 的判定输入。
var localPathTokenRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9+:._\-/])(/[A-Za-z0-9._\-]+(?:/[A-Za-z0-9._\-]+)*)`)

// commandTouchesNetwork 按段判定「这条命令在碰网络」（C-CL-2b，B5 反向守卫的段级版）：
// 网络指示符出现在只读搜索段里只是搜索模式，不触发完整 scope 判定；网络工具段与
// 非只读段照旧。解析失败退回整串（宁多判）。
func commandTouchesNetwork(cmd string) bool {
	p := shellcmd.Parse(cmd)
	if !p.OK {
		return networkIndicatorRe.MatchString(cmd)
	}
	for _, seg := range p.Segments {
		if !networkIndicatorRe.MatchString(seg.Raw) {
			continue
		}
		head := ""
		if len(seg.Argv) > 0 {
			head = seg.Argv[0]
		}
		if ok, _ := shellcmd.ReadOnly(seg.Raw); ok && !networkToolRe.MatchString(head) {
			continue
		}
		return true
	}
	return false
}

// networkIndicatorRe 是「这条命令在碰网络」的确定性指示符（B5 的反向守卫）：
// URL 方案 / IP 字面量 / host:port / 裸域名。命中任何一个 ⇒ 不豁免（照旧走
// 完整 scope 判定——`curl http://x --output /app/data/tasks/10/x` 这种把出网
// 藏在本地产物后面的写法必须被拦住）。裸域名的误伤（bare 文件名如 flag.txt
// 被当域名）只影响「少一条豁免」，方向安全。
var networkIndicatorRe = regexp.MustCompile(`(?i)(?:https?|ftp|wss?)://|\b\d{1,3}(?:\.\d{1,3}){3}\b|\b[a-z0-9.-]+\.[a-z]{2,}:\d{2,5}\b|(?:^|[^/A-Za-z0-9._\-])[a-z0-9-]+(?:\.[a-z0-9-]+)+\.[a-z]{2,}\b`)

// bashCommandForScope 从 Bash 载荷 JSON 解码出真正的 command 字段。
// 非 JSON 对象、无 command、重复键（含 \u0063ommand 转义等价键与大小写折叠
// 等价键如 COMMAND）或 command 非字符串一律 fail-closed（ok=false），避免
// \uXXXX 转义或 json.Unmarshal 结构体大小写折叠后值覆盖让范围检查看到假命令。
// A-P0-1：≥2 个大小写折叠键时返回「原文 + 所有折叠键解码值」复合串交严格扫描，
// 绝不按执行侧规则挑后值。
func bashCommandForScope(payload []byte) (string, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return string(payload), false
	}
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	tok, err := dec.Token()
	if err != nil {
		return string(payload), false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return string(payload), false
	}
	var raws []json.RawMessage
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return string(payload), false
		}
		key, ok := kt.(string)
		if !ok {
			return string(payload), false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return string(payload), false
		}
		if strings.EqualFold(key, "command") {
			raws = append(raws, raw)
		}
	}
	if _, err := dec.Token(); err != nil {
		return string(payload), false
	}
	if len(raws) == 0 {
		return string(payload), false
	}
	if len(raws) > 1 {
		// fail-closed：原文 + 每个大小写折叠键的解码值，交严格扫描。
		var b strings.Builder
		b.Write(payload)
		for _, raw := range raws {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil {
				b.WriteByte('\n')
				b.WriteString(s)
			}
		}
		return b.String(), false
	}
	var cmd string
	if err := json.Unmarshal(raws[0], &cmd); err != nil {
		return string(payload), false
	}
	return cmd, true
}

// resolveExistingPrefix 对绝对路径 p 按「最长存在前缀」做 filepath.EvalSymlinks
// 现形，不存在段按原样拼回（A-P1-2）。EvalSymlinks 失败（软链环、悬空软链、
// 权限异常等）、非绝对路径或结果非绝对路径一律 fail-closed 返回 ok=false。
func resolveExistingPrefix(p string) (string, bool) {
	if !path.IsAbs(p) {
		return "", false
	}
	clean := path.Clean(p)
	for cur := clean; ; {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", false
			}
			real = filepath.ToSlash(real)
			if !path.IsAbs(real) {
				return "", false
			}
			suffix := strings.TrimPrefix(clean, cur)
			// cur == "/" 时 TrimPrefix 会剥掉 clean 的前导 "/"（如 "/app/data/tasks/10"
			// → "app/data/tasks/10"），real（"/"）+ suffix 经 Clean 仍是正确绝对路径；
			// 仅 cur != "/" 时 suffix 必须为空或以 "/" 开头（段级前缀边界）。
			if cur != "/" && suffix != "" && !strings.HasPrefix(suffix, "/") {
				return "", false
			}
			return path.Clean(real + suffix), true
		}
		if cur == "/" {
			return "", false // "/" 必然存在；走到这里说明无法现形
		}
		parent := path.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

// BashLocalTaskDir 判定一次 Bash 调用是否【只】引用本任务工作区内的绝对路径
// （方案 v3 缺陷 B5）：先 JSON 解码出 command（P1-6），再对解码后的真实命令
// 做网络指示符反向守卫、.. 归一检查（P2-5）与路径前缀判定；载荷里抽出的每个
// 绝对路径 token 都必须落在 /app/data/tasks/<taskID>/ 前缀下；一个都没有
// （纯相对路径/纯 flag 命令）、任何一个出界、或解码失败 ⇒ false（照旧走完整
// scope 判定，宁多审不放松，不放宽任何 SoD 门）。
// A-P1-2：词法前缀命中后再按最长存在前缀 EvalSymlinks 现形，软链别名指向
// 任务真实目录外（如 tasks/10/e -> /etc）⇒ false；无法现形一律 fail-closed。
//
// 出界判定示例：/app/data/tasks/10 不放行任务 11（前缀必须整段命中，后随字符
// 是串尾或 '/'）——防 /app/data/tasks/10-evil 这类前缀混淆。
func BashLocalTaskDir(taskID int64, payload []byte) bool {
	if taskID <= 0 || len(payload) == 0 {
		return false
	}
	cmd, decoded := bashCommandForScope(payload)
	// 解码失败/重复折叠键：使用解码器的 fail-closed 复合串（原文 + 全部折叠键
	// 解码值）并直接拒绝豁免，交完整 scope / 严格扫描，绝不挑执行侧后值。
	if !decoded || networkIndicatorRe.MatchString(cmd) {
		return false
	}
	// P2-5：任何 .. 片段（相对/绝对）都不做本地豁免，交完整 scope 判定。
	if strings.Contains(cmd, "..") {
		return false
	}
	prefix := taskDirBase + "/" + strconv.FormatInt(taskID, 10)
	realPrefix, ok := resolveExistingPrefix(prefix)
	if !ok {
		return false
	}
	found := false
	for _, m := range localPathTokenRe.FindAllStringSubmatch(cmd, -1) {
		tok := m[1]
		if harmlessSystemPath(tok) {
			continue // stderr/stdout 重定向等 shell 常态不计入（v6.1 修复）
		}
		clean := path.Clean(tok)
		if clean != prefix && !strings.HasPrefix(clean, prefix+"/") {
			return false // 任何一个出界路径（含 .. 归一后越界）⇒ 整体不豁免
		}
		real, ok := resolveExistingPrefix(clean)
		if !ok || (real != realPrefix && !strings.HasPrefix(real, realPrefix+"/")) {
			return false // 软链别名现形后越界或无法现形 ⇒ fail-closed
		}
		found = true
	}
	return found
}

// taskDirBase 是任务工作区根（<data_dir>/tasks，B5 判定依据）。默认值是容器
// 部署的约定路径；宿主/裸机部署必须在启动时经 SetTaskDirPrefix 注入实际值
// ——前缀错了 ⇒ 本地任务目录豁免永不命中 ⇒ 全部本地文件操作（grep/排序/读
// 改写）被当「无可判定目标」越界拒绝（0.15.5 实测：授权测试靶场 靶场任务在本
// 机部署全量被 out_of_scope 拒绝，worker 无法对自己下载的产物做任何本地分析；
// classifier 的 taskDirPrefix() 同源）。
var taskDirBase = "/app/data/tasks"

// SetTaskDirPrefix 注入任务工作区根（<data_dir>/tasks）。server 启动时调用；
// 空串忽略（保留默认）。
func SetTaskDirPrefix(p string) {
	if strings.TrimSpace(p) == "" {
		return
	}
	taskDirBase = strings.TrimRight(p, "/")
}

// hasDotDotSegment 报告路径是否含段级 ".."（不误伤 report..txt 这类合法文件名）。
func hasDotDotSegment(p string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// FileToolLocalWrite 判定一次文件写工具调用是否只落在本任务工作区内
// （0.15.5，B5 的文件工具扩展）：Write/Edit 的 file_path 必须在前缀下。
// 写文件动作本身不碰网络（脚本内容里的 URL 不算网络指示符——执行它的是
// 后续 Bash，那条有自己的判定），所以反向守卫不适用于这类载荷。
// A-P0-2：与 BashLocalTaskDir 同口径做 path.Clean + 整段前缀边界判定 +
// 段级 ".." 片段拒绝（含 Edit 共用的同一函数），拒越界即 false（fail-closed）。
// A-P1-2：词法前缀命中后再复用 resolveExistingPrefix 对最长存在前缀
// EvalSymlinks 现形（<taskdir>/e -> /etc 时 <taskdir>/e/pwn 现形为 /etc/pwn），
// 软链别名越界或无法现形一律 false。
func FileToolLocalWrite(taskID int64, toolName string, payload []byte) bool {
	if taskID <= 0 || len(payload) == 0 {
		return false
	}
	if toolName != "Write" && toolName != "Edit" {
		return false
	}
	var req struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return false
	}
	p := req.FilePath
	if p == "" {
		p = req.Path
	}
	if p == "" {
		return false
	}
	// 段级 .. 不做本地豁免（与 BashLocalTaskDir 同口径，避免 report..txt 误拒）。
	if hasDotDotSegment(p) {
		return false
	}
	prefix := taskDirBase + "/" + strconv.FormatInt(taskID, 10)
	realPrefix, ok := resolveExistingPrefix(prefix)
	if !ok {
		return false
	}
	clean := path.Clean(p)
	if !path.IsAbs(clean) || (clean != prefix && !strings.HasPrefix(clean, prefix+"/")) {
		return false
	}
	real, ok := resolveExistingPrefix(clean)
	if !ok || (real != realPrefix && !strings.HasPrefix(real, realPrefix+"/")) {
		return false // 软链别名现形后越界或无法现形 ⇒ fail-closed
	}
	return true
}

// GatedTool 报告该工具是否要进 SoD 链。
//
// 用的是【放行清单】（sodpolicy.NotGatedTools）：清单以外的**全部**工具都进链
// ⇒ 未登记的新工具（MCP 的任意名、自定义工具的任意 key）默认被管住。用拦截
// 清单的话，每加一个新工具就等于给它开了一扇默认放行的门。
func GatedTool(name string) bool {
	for _, t := range sodpolicy.NotGatedTools {
		if t == name {
			return false
		}
	}
	return true
}

// blockMessage 生成给模型/人看的拒绝消息。
//
// 消息里带 reason_code：它必须能被机器唯一定位到落在哪道检查上。
func blockMessage(rec *DecisionRecord) string {
	// C-MSG-1（0.18.120）：结构化文案；reason_code 形态与 note 原样保留。
	return sodpolicy.MergedGateBlockMessage(rec.ReasonCode, rec.Note, rec.ToolName)
}

// findingIDKeys 是「本次调用点名了哪个 finding」的判据（代码常量）。
//
// 口径来自「口径统一」第 6 条：「意图 → finding」在数据模型里没有直接外键，
// 唯一可实现且可测的口径是「本次工具入参里点名了哪个 finding」。
var findingIDKeys = []string{"finding_id", "findingId", "node_id", "nodeId"}

// findingIDFromInput 从工具入参里取本次调用关联的 finding id（0 = 不关联）。
//
// 只看顶层键、只认数值：入参结构千差万别，深层遍历既容易误取（某个嵌套的
// id 恰好叫 node_id），又难以解释。
func findingIDFromInput(input []byte) int64 {
	if len(input) == 0 {
		return 0
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(input, &obj); err != nil {
		return 0
	}
	for _, key := range findingIDKeys {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		return id
	}
	return 0
}
