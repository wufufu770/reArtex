package server

// thinking_fallback（H-06，0.15.202）—— 严格网关 400 拒收 reasoning 参数的
// 运行时 fallback（事后纠错层）。
//
// 与既有机器的分界（卡面原话：注册表是事前知识，fallback 是事后纠错）：
//   - server/thinking_registry.go：内置注册表 + /api/llm/thinking-probe 实测
//     探针——事前知识，本文件不重写；
//   - llmpool（0.15.44 #6）：池内剥参重试已存在，但只在轮询链启用时生效，且
//     触发判定是「任何 400」。本层覆盖【非池路径】（单配置直连 / 轮询关闭），
//     触发判定按卡面收窄为「400 + 错误体点名 reasoning/thinking 字段」——两层
//     并存：池路径先吃 llmpool 的宽判定，本层只在无池时兜底（有池时池的剥参
//     重试已把 400 消化掉，本层的重试不会被触发到第二次重复请求）。
//
// 触发与动作（卡面验收口径）：
//   1) 400 且错误体含 reasoning/thinking 字段名 → 剥离请求级参数重试一次；
//      重试成功 ⇒ 写能力标志（llm_capability_flags，证明式写入：重试成功才算
//      探明）；重试仍败 ⇒ 返回【原始】错误，不循环。
//   2) 能力标志命中 ⇒ 直接发剥参请求（不试错）。进程内缓存 + 持久表双缓存；
//      进程内缓存 10 分钟 TTL 后回查表（operator 删行后最迟 10 分钟生效）。
//   3) 其余 400（格式错误/超长等，错误体不点名）不走 fallback，原样返回。
//
// 包装位置：cfg.NewProvider() 之后、installQuotaGate/llmrec.Wrap 之内侧——
// recorder 只见最终结果（剥参重试的 400 尝试不进 llm_records，走 log 留痕），
// 用量统计不被失败的 400 尝试污染。llmpool 的失败分类与熔断逻辑零改动。

import (
	"context"
	"iter"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// reasoningFlagTTL 进程内缓存的回查周期（operator 纠正标志后的生效上界）。
const reasoningFlagTTL = 10 * time.Minute

// status400Re 从 norma 错误文本抠状态码（norma 错误形态 "…: status 400: body"，
// SDK 无类型化错误——llmpool statusOf 同款正则思路）。
var status400Re = regexp.MustCompile(`status 4(\d{2})`)

// thinkingFallbackProvider 是 llm.Provider 包装：拦 400 参数拒绝、剥参重试、
// 缓存能力标志。零价值路径（请求不带 reasoning 参数）纯透传。
type thinkingFallbackProvider struct {
	inner    llm.Provider
	pg       *db.DB
	profile  string // llm_profiles.name（'' = 全局激活配置路径）
	endpoint string // 网关 base_url
	model    string

	mu   sync.Mutex
	flag *flagEntry // nil = 未查过
}

type flagEntry struct {
	unsupported bool
	checkedAt   time.Time
}

// newThinkingFallbackProvider 包装裸 provider（H-06 唯一构建入口）。
func newThinkingFallbackProvider(inner llm.Provider, pg *db.DB, profile, endpoint, model string) llm.Provider {
	if inner == nil {
		return nil
	}
	return &thinkingFallbackProvider{inner: inner, pg: pg, profile: profile, endpoint: endpoint, model: model}
}

// isReasoningParamRejection 只认「参数拒绝」：400 且错误体点名 reasoning/thinking
// 字段（卡面：其余 400 是真错误，不重试）。
func isReasoningParamRejection(err error) bool {
	if err == nil {
		return false
	}
	m := status400Re.FindStringSubmatch(err.Error())
	if m == nil || m[1] != "00" { // 仅 400
		return false
	}
	lowered := strings.ToLower(err.Error())
	return strings.Contains(lowered, "reasoning") || strings.Contains(lowered, "thinking")
}

// requestHasReasoningParams 报告请求是否携带请求级 reasoning 参数（剥参才有意义；
// Config 级参数由 provider 序列化层管理，本层只处理请求级覆盖——norma 语义：
// 请求级非空时优先于 Config）。
func requestHasReasoningParams(req llm.CompletionRequest) bool {
	return req.Thinking != "" || req.ReasoningEffort != ""
}

// stripReasoningParams 返回剥参请求副本（effort 与 switch 两类形态都覆盖：
// CompletionRequest 上就这两个请求级字段，置空即两个形态都剥——序列化层
// omitempty 不再输出对应字段）。
func stripReasoningParams(req llm.CompletionRequest) llm.CompletionRequest {
	req.Thinking = ""
	req.ReasoningEffort = ""
	return req
}

// reasoningUnsupported 读能力标志：进程内缓存（TTL）→ 持久表。表读失败按未
// 知处理（fallback 不因故障变严——正常请求照发）。
func (p *thinkingFallbackProvider) reasoningUnsupported() bool {
	p.mu.Lock()
	e := p.flag
	fresh := e != nil && time.Since(e.checkedAt) < reasoningFlagTTL
	p.mu.Unlock()
	if fresh {
		return e.unsupported
	}
	unsupported := false
	if p.pg != nil {
		if ok, err := p.pg.ReasoningUnsupported(p.profile, p.endpoint, p.model); err == nil {
			unsupported = ok
		}
	}
	p.mu.Lock()
	p.flag = &flagEntry{unsupported: unsupported, checkedAt: time.Now()}
	p.mu.Unlock()
	return unsupported
}

// rememberFlag 证明式写入：剥参重试【成功】才记标志（内存即时生效 + 表持久）。
func (p *thinkingFallbackProvider) rememberFlag() {
	p.mu.Lock()
	p.flag = &flagEntry{unsupported: true, checkedAt: time.Now()}
	p.mu.Unlock()
	if p.pg != nil {
		if err := p.pg.SetReasoningUnsupported(p.profile, p.endpoint, p.model); err != nil {
			log.Printf("[thinking_fallback] 能力标志落库失败（进程内仍生效）: %v", err)
		}
	}
	log.Printf("[thinking_fallback] 网关拒收 reasoning 参数已探明（profile=%q endpoint=%s model=%s）——后续调用直接发剥参请求",
		p.profile, p.endpoint, p.model)
}

// Complete 带 fallback 的非流式调用。
func (p *thinkingFallbackProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	if p.reasoningUnsupported() && requestHasReasoningParams(req) {
		req = stripReasoningParams(req)
	}
	msg, finish, usage, err := p.inner.Complete(ctx, req)
	if err == nil || !isReasoningParamRejection(err) || !requestHasReasoningParams(req) {
		return msg, finish, usage, err
	}
	log.Printf("[thinking_fallback] 400 参数拒绝（model=%s）——剥离 reasoning 字段重试一次", p.model)
	msg, finish, usage, err2 := p.inner.Complete(ctx, stripReasoningParams(req))
	if err2 != nil {
		return msg, finish, usage, err // 重试仍败 ⇒ 返回原始错误（卡面：不循环）
	}
	p.rememberFlag()
	return msg, finish, usage, nil
}

// Stream 带 fallback 的流式调用：首事件前的 400 参数拒绝 → 剥参重放一次
// （首事件已发出则不打断流——客户端已收到增量，重放会重复输出）。
// 结构与 llmpool 同款（attempt 循环内联消费）：range-over-func 的 break 会终止
// 迭代器（不可续），被 break 掉的迭代器正是要丢弃的那条——重放另起新迭代。
func (p *thinkingFallbackProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if p.reasoningUnsupported() && requestHasReasoningParams(req) {
			req = stripReasoningParams(req)
		}
		retried := false
		for attempt := 0; attempt < 2; attempt++ {
			emitted := false
			var terminal error
		streamLoop:
			for ev, err := range p.inner.Stream(ctx, req) {
				if err != nil && !emitted {
					// 首事件前（安全窗口）：参数拒绝 → 剥参重放一次。
					if !retried && attempt == 0 && isReasoningParamRejection(err) && requestHasReasoningParams(req) {
						req = stripReasoningParams(req)
						retried = true
						log.Printf("[thinking_fallback] 400 参数拒绝（model=%s）——剥离 reasoning 字段重放流一次", p.model)
						break streamLoop
					}
					terminal = err // 其余首事件前错误原样上抛
					break streamLoop
				}
				emitted = true
				if !yield(ev, err) {
					return // 调用方停止消费（取消/提前退出）
				}
				if err != nil {
					return // 首事件后的终端错误已交给调用方（流未完整走完，不记标志）
				}
			}
			if terminal != nil {
				yield(llm.StreamEvent{}, terminal)
				return
			}
			if attempt == 0 {
				if retried {
					continue // attempt 2：以剥参请求重放
				}
				return // 首轮正常走完：透传收场
			}
			// attempt 1（重放）完整走完 ⇒ 证明剥参可用，记标志。
			p.rememberFlag()
			return
		}
	}
}
