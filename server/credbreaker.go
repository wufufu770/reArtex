package server

// A-13（0.15.82）：凭据熔断器的服务端接线。模式同 newLLMHealthRegistry——
// 进程内状态是权威，DB 镜像让冷却窗跨重启存活；断路瞬间补一条进程日志
// （审计/activity 留痕在后续版本接 onOpen，见 A-13 第二批）。

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/credbreaker"
)

const (
	// credBreakerMirrorQueueSize 是镜像写的待决队列上限（有界内存）。
	credBreakerMirrorQueueSize = 64
	// credBreakerMirrorOpTimeout 是单条镜像写的可取消超时。
	credBreakerMirrorOpTimeout = 5 * time.Second
)

// credBreakerMirrorJob 是一条熔断状态的持久化/清除操作。
type credBreakerMirrorJob struct {
	kind      string // "save" | "clear"
	state     db.CredBreakerState
	profileID int64
	host      string
}

// credBreakerMirror 用单条串行 worker 承接 DB 镜像写，并以单槽在飞闸门约束
// DB goroutine：待决队列有界，替代原先每个回调 detach 一个无上限 goroutine
// （DB 慢/挂起时会堆积）。ctx 可取消耗 worker；队列满时淘汰最旧未决项，
// 优先保留最新状态。
type credBreakerMirror struct {
	ctx    context.Context
	cancel context.CancelFunc
	pg     *db.DB
	jobs   chan credBreakerMirrorJob
	// inflight 单槽令牌：DB 方法不接 ctx，apply 超时返回后旧 goroutine 仍在飞；
	// 只有它完成释放令牌后才允许启动下一条 DB goroutine（在飞恒 ≤ 1）。
	inflight chan struct{}
}

func newCredBreakerMirror(pg *db.DB) *credBreakerMirror {
	ctx, cancel := context.WithCancel(context.Background())
	m := &credBreakerMirror{
		ctx:      ctx,
		cancel:   cancel,
		pg:       pg,
		jobs:     make(chan credBreakerMirrorJob, credBreakerMirrorQueueSize),
		inflight: make(chan struct{}, 1),
	}
	go m.run()
	return m
}

// Close 通过 ctx 取消 worker。进程级注册器随 Server 生命周期存活，未显式
// Close 时也只保留这一条常驻 goroutine。
func (m *credBreakerMirror) Close() { m.cancel() }

func (m *credBreakerMirror) enqueue(job credBreakerMirrorJob) {
	select {
	case <-m.ctx.Done():
		return
	default:
	}
	select {
	case m.jobs <- job:
		return
	default:
	}
	// 队列满：丢弃最旧未决项，让最新状态入队。
	select {
	case <-m.jobs:
	default:
	}
	select {
	case m.jobs <- job:
	default:
		log.Printf("[credbreaker] 状态镜像队列满，丢弃新操作: %s", job.kind)
	}
}

func (m *credBreakerMirror) run() {
	for {
		select {
		case <-m.ctx.Done():
			return
		case job := <-m.jobs:
			m.apply(job)
		}
	}
}

// apply 在带超时的 ctx 下同步执行单条 DB 操作。DB 方法不接收 ctx，用
// goroutine + select 限定时长；inflight 单槽闸门保证在飞 DB goroutine 至多 1 个，
// 上一条超时未结束时直接丢弃本条，不叠加新的 DB goroutine。
func (m *credBreakerMirror) apply(job credBreakerMirrorJob) {
	label := "落库"
	if job.kind == "clear" {
		label = "清除"
	}
	select {
	case m.inflight <- struct{}{}:
	default:
		log.Printf("[credbreaker] 状态%s丢弃：上一条 DB 操作超时仍未结束（在飞上限 1）", label)
		return
	}
	opCtx, cancel := context.WithTimeout(m.ctx, credBreakerMirrorOpTimeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		defer serverRecover("credbreaker")()
		defer func() { <-m.inflight }() // 仅在 DB 操作真正结束后释放令牌
		switch job.kind {
		case "save":
			done <- m.pg.SaveCredBreakerState(job.state)
		case "clear":
			done <- m.pg.ClearCredBreakerState(job.profileID, job.host)
		default:
			done <- nil
		}
	}()
	select {
	case err := <-done:
		if err != nil {
			log.Printf("[credbreaker] 状态%s失败: %v", label, err)
		}
	case <-opCtx.Done():
		log.Printf("[credbreaker] 状态%s超时/取消: %v（旧 DB 操作仍在飞，期间新操作将丢弃）", label, opCtx.Err())
	}
}

// newCredBreakerRegistry builds the process-wide credential breaker with DB
// mirroring. pg 为 nil 时退化为纯内存模式（测试/无库环境）。断路/恢复各记一条
// 审计事件（audit_chain）与一条治理留痕（llm_records，后端日志页可见）——
// A-13 第二批（0.15.83）。
func newCredBreakerRegistry(pg *db.DB) *credbreaker.Breaker {
	if pg == nil {
		return credbreaker.New(nil, nil, nil)
	}
	mirror := newCredBreakerMirror(pg)
	// fail-closed：启动恢复读库失败或熔断审计入链失败时，禁止 clear 抹掉库里
	// 可能仍有效的凭据冷却窗，避免审计盲区下放大对外部 API 配额/凭据的消耗。
	var restoreFailed atomic.Bool
	var auditFailed atomic.Bool
	persist := func(k credbreaker.Key, st credbreaker.State) {
		s := db.CredBreakerState{ProfileID: k.ProfileID, Host: k.Host,
			Consecutive: st.Consecutive, LastReason: st.LastReason, LastAt: st.LastAt}
		if !st.OpenUntil.IsZero() {
			t := st.OpenUntil
			s.OpenUntil = &t
		}
		mirror.enqueue(credBreakerMirrorJob{kind: "save", state: s})
	}
	forget := func(k credbreaker.Key) {
		if restoreFailed.Load() || auditFailed.Load() {
			log.Printf("[credbreaker] 启动恢复读库或审计入链失败期间拒绝清除 profile #%d 对 %s 的持久化冷却窗（fail-closed）", k.ProfileID, k.Host)
			return
		}
		mirror.enqueue(credBreakerMirrorJob{kind: "clear", profileID: k.ProfileID, host: k.Host})
	}
	record := func(action, status, msg string, k credbreaker.Key, st credbreaker.State) {
		payload := mustJSONValue(map[string]any{
			"profile_id": k.ProfileID, "host": k.Host,
			"consecutive": st.Consecutive, "last_reason": st.LastReason,
			"open_until": st.OpenUntil.Format(time.RFC3339),
		})
		errText := msg
		if _, aerr := appendSecurityAudit(pg, db.AuditEvent{
			Actor: "platform", ToolName: "llm", Action: action, Reason: msg,
			Payload: payload, Source: "credbreaker",
		}); aerr != nil {
			auditFailed.Store(true)
			errText += "（安全审计写入失败，audit_recorded=false）"
		}
		if ierr := pg.InsertLLMRecord(&db.LLMRecord{Worker: "governance", Model: fmt.Sprintf("profile #%d → %s", k.ProfileID, k.Host), Status: status, Error: errText}); ierr != nil {
			log.Printf("[credbreaker] 熔断治理账本写入失败 profile=%d host=%s: %v", k.ProfileID, k.Host, ierr)
		}
	}
	onOpen := func(k credbreaker.Key, st credbreaker.State) {
		msg := fmt.Sprintf("凭据熔断：profile #%d 对 %s 连续 %d 次 401/403，断路至 %s（更换凭据或等待后自动恢复）",
			k.ProfileID, k.Host, st.Consecutive, st.OpenUntil.Format("15:04"))
		log.Printf("[credbreaker] %s", msg)
		record("cred_breaker.open", "error", msg, k, st)
	}
	onRecover := func(k credbreaker.Key, st credbreaker.State) {
		msg := fmt.Sprintf("凭据恢复：profile #%d 对 %s 的断路窗口因成功调用提前结束", k.ProfileID, k.Host)
		log.Printf("[credbreaker] %s", msg)
		record("cred_breaker.recover", "ok", msg, k, st)
	}
	b := credbreaker.New(persist, forget, onOpen)
	b.OnRecover(onRecover)
	// 只恢复未过期窗口（LoadCredBreakerState 已过滤），冷却完毕的凭据重启后视为健康。
	rows, err := pg.LoadCredBreakerState()
	if err != nil {
		restoreFailed.Store(true)
		log.Printf("[credbreaker] 启动恢复断路状态读库失败，保守保留持久化冷却窗/不清除既有状态（fail-closed，避免放大外部配额消耗）: %v", err)
	} else {
		for _, r := range rows {
			st := credbreaker.State{Consecutive: r.Consecutive, LastReason: r.LastReason, LastAt: r.LastAt}
			if r.OpenUntil != nil {
				st.OpenUntil = *r.OpenUntil
			}
			b.Restore(credbreaker.Key{ProfileID: r.ProfileID, Host: r.Host}, st)
			log.Printf("[credbreaker] 恢复断路状态：profile #%d 对 %s，冷却至 %s",
				r.ProfileID, r.Host, st.OpenUntil.Format(time.RFC3339))
		}
	}
	return b
}
