package agent

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/Autumn-27/norma/harness"
)

// 标准错误分类（D-04-W1，0.15.133）：把 worker 终态的确定性信号归一成七类
// 失败码 + 恢复策略，供 D-09 恢复策略表与 D-13 扩缩信号消费。
//
// 信号源纪律（卡面「不得造第二套信号」）：
//   - 输入只有三类既有确定性信号：harness.TerminalReason（norma 的 11 值终端
//     原因）、结算 err（含被包装的类型化哨兵）、timedOut（引擎超时参数）；
//   - 429 识别用与 llmpool.statusOf 同源的单条窄模式（`status (\d{3})`），注释
//     声明漂移风险；quota 语义（isQuotaExhausted 的宽正则）仍归 llmpool 本体，
//     本分类器不复制——配额型错误若不带 status 429 会落到 MODEL_ERROR 硬失败
//     （保守：不自动重试），漂移影响面如实登记；
//   - SCOPE_DENIED / EVIDENCE_WEAK 两类从终端信号不可达（当前无生产包装方），
//     以类型化哨兵预留通道：未来执行面把拒绝/弱证据包装成这两个哨兵后，
//     errors.Is 即可达。这是新增类型化通道，不是第二套解释体系。

// WorkerErrorKind 是七类失败码。
type WorkerErrorKind string

const (
	// ErrModelError：模型/服务商面失败（API 5xx、传输失败、请求形态问题）。
	ErrModelError WorkerErrorKind = "MODEL_ERROR"
	// ErrRateLimited：瞬时限流（429 非配额型）——换模型重试，不计重试预算。
	ErrRateLimited WorkerErrorKind = "RATE_LIMITED"
	// ErrTimeout：墙钟/轮次预算到点——从检查点续跑一次。
	ErrTimeout WorkerErrorKind = "TIMEOUT"
	// ErrToolError：工具/钩子执行面失败——确定性失败，不重试。
	ErrToolError WorkerErrorKind = "TOOL_ERROR"
	// ErrScopeDenied：范围拒绝（guard/pathguard/SoD/资产拦截）——绝不重试，
	// 重试等于反复撞授权边界。
	ErrScopeDenied WorkerErrorKind = "SCOPE_DENIED"
	// ErrEvidenceWeak：证据不足（finding_gate 口径）——进验证队列（E-05），
	// 不重试。
	ErrEvidenceWeak WorkerErrorKind = "EVIDENCE_WEAK"
	// ErrUnknown：无法归入以上六类（含用户主动取消）——D-12 未落地前升级人工。
	ErrUnknown WorkerErrorKind = "UNKNOWN"
)

// Next 是恢复策略令牌（消费方：D-09 恢复策略表；令牌值与卡面一致）。
const (
	NextRetrySame       = "retry_same"
	NextRetryOtherModel = "retry_other_model"
	NextRetryCheckpoint = "retry_checkpoint"
	NextVerifyQueue     = "verify_queue" // E-05 未落地前按 fail+标注处置
	NextEscalate        = "escalate"
	NextFail            = "fail"
)

// ErrWorkerScopeDenied 是范围拒绝的类型化信号：执行面在把拒绝上抛时用 %w
// 包装它，分类器经 errors.Is 识别为 SCOPE_DENIED。命名带 Worker 前缀以与
// 同名的 Kind 常量区分。当前无生产包装方（口径缺口如实登记）——
// guard/pathguard 的运行中拒绝是工具级错误（模型自适应，不终态），终态级
// 范围拒绝出现时（如意图级资产拦截上抛）由调用方包装。
var ErrWorkerScopeDenied = errors.New("scope denied")

// ErrWorkerEvidenceWeak 是证据不足的类型化信号（finding_gate 口径；E-05 验证
// 队列的落点）。命名同上。当前无生产包装方——终端信号不可达，见分类器注释。
var ErrWorkerEvidenceWeak = errors.New("evidence weak")

// WorkerFailure 是一次 worker 失败的分类结果。
type WorkerFailure struct {
	Kind WorkerErrorKind `json:"kind"`
	// Retryable 决定下一步：重试 / 换模型 / 升级人工（D-12）/ 直接失败。
	// 注意 RATE_LIMITED 的 Retryable=true 但不消耗重试预算（D-02 的
	// SetNodeStatus countsAsRetry=false 口径——换模型重试不是失败重试）。
	Retryable bool   `json:"retryable"`
	Next      string `json:"next"`
}

// workerStatusRe 与 llmpool.statusOf 的模式同源（`status (\d{3})`）——单一窄
// 模式，漂移风险已在文件头声明。
var workerStatusRe = regexp.MustCompile(`status (\d{3})`)

// workerStatusOf 返回 err 携带的 HTTP 状态码（无则 0）。与 llmpool.statusOf
// 读同一个 err 文本字段，口径同源。
func workerStatusOf(err error) int {
	if err == nil {
		return 0
	}
	m := workerStatusRe.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}
	var code int
	_, _ = fmt.Sscanf(m[1], "%d", &code)
	return code
}

// ClassifyWorkerFailure 把 worker 终态的确定性信号归一成失败分类。
// 纯函数：无 IO、无 LLM、不读库。优先级（卡面）：SCOPE_DENIED > RATE_LIMITED >
// 超时 > 模型面 > 工具面 > UNKNOWN。
//
// 输入信号 → 类别的映射依据（逐类注释见分支内）：
//   - SCOPE_DENIED / EVIDENCE_WEAK：err 包装了对应哨兵（errors.Is）；
//   - RATE_LIMITED：err 携带 status 429（瞬时限流；配额型错误不带 429 文本时
//     落 MODEL_ERROR 硬失败——保守不自动重试）；
//   - TIMEOUT：timedOut 参数 / ReasonTimeout（墙钟）/ ReasonMaxTurns（轮次
//     预算墙——检查点续跑语义相同）；
//   - MODEL_ERROR：ReasonModelError（按状态码分硬/软：401/402/403/404 与
//     400/形态问题硬失败不重试，5xx/传输/408 软失败换模型）；blocking_limit /
//     prompt_too_long / image_error 同为「请求形态问题」硬失败（与
//     shouldFailover 的 400 口径一致——换哪里都一样）；
//   - TOOL_ERROR：ReasonHookStopped / ReasonStopHookPrevented（钩子确定性
//     停止）与 completed-but-err（运行收尾的处理错误）；
//   - UNKNOWN：aborted_*（用户主动取消——重试决策归用户，不自动重试）与其余
//     未识别形态。
func ClassifyWorkerFailure(reason harness.TerminalReason, err error, timedOut bool) WorkerFailure {
	// ① 类型化哨兵（SCOPE_DENIED > EVIDENCE_WEAK——卡面优先级最高的两类先判）。
	if err != nil {
		if errors.Is(err, ErrWorkerScopeDenied) {
			return WorkerFailure{Kind: ErrScopeDenied, Retryable: false, Next: NextFail}
		}
		if errors.Is(err, ErrWorkerEvidenceWeak) {
			return WorkerFailure{Kind: ErrEvidenceWeak, Retryable: false, Next: NextVerifyQueue}
		}
	}
	// ② RATE_LIMITED：err 携带 429（瞬时限流）——优先级高于超时（429 是原因，
	//    超时是伴随）。Retryable=true 但消费方不得计入重试预算。
	if code := workerStatusOf(err); code == 429 {
		return WorkerFailure{Kind: ErrRateLimited, Retryable: true, Next: NextRetryOtherModel}
	}
	// ③ TIMEOUT：显式超时参数 / 墙钟终端原因 / 轮次预算墙——三者同归检查点续跑。
	if timedOut || reason == harness.ReasonTimeout || reason == harness.ReasonMaxTurns {
		return WorkerFailure{Kind: ErrTimeout, Retryable: true, Next: NextRetryCheckpoint}
	}
	// ④ 模型面失败。
	if reason == harness.ReasonModelError {
		code := workerStatusOf(err)
		switch {
		case code == 401 || code == 402 || code == 403 || code == 404:
			// 硬失败（与 llmpool.HardKind 同源口径）：key 无效/配额不可充/
			// 端点不存在——重试与换模型都无解。
			return WorkerFailure{Kind: ErrModelError, Retryable: false, Next: NextFail}
		case code == 400:
			// 请求形态问题（与 shouldFailover 的 400 口径一致）：换哪里都一样。
			return WorkerFailure{Kind: ErrModelError, Retryable: false, Next: NextFail}
		default:
			// 5xx / 传输级 / 408：软失败——换模型重试（不计重试预算）。
			return WorkerFailure{Kind: ErrModelError, Retryable: true, Next: NextRetryOtherModel}
		}
	}
	// ⑤ 请求形态问题（与 400 同口径：硬失败）。
	if reason == harness.ReasonBlockingLimit || reason == harness.ReasonPromptTooLong || reason == harness.ReasonImageError {
		return WorkerFailure{Kind: ErrModelError, Retryable: false, Next: NextFail}
	}
	// ⑥ 工具/钩子面。
	if reason == harness.ReasonHookStopped || reason == harness.ReasonStopHookPrevented {
		return WorkerFailure{Kind: ErrToolError, Retryable: false, Next: NextFail}
	}
	if reason == harness.ReasonCompleted && err != nil {
		// 轮次正常结束但收尾处理出错——工具/处理面失败。
		return WorkerFailure{Kind: ErrToolError, Retryable: false, Next: NextFail}
	}
	// ⑦ 用户主动取消：不属于故障——重试决策归用户/任务级流程，不自动重试。
	if reason == harness.ReasonAbortedStreaming || reason == harness.ReasonAbortedTools {
		return WorkerFailure{Kind: ErrUnknown, Retryable: false, Next: NextFail}
	}
	// ⑧ 其余（completed 且无错误却进了分类器等矛盾形态、未识别原因）：升级人工
	//    （D-12 未落地前=人工日志）。
	return WorkerFailure{Kind: ErrUnknown, Retryable: false, Next: NextEscalate}
}

// String 兜底：便于日志输出。
func (k WorkerErrorKind) String() string { return string(k) }
