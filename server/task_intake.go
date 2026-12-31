package server

import (
	"context"
	"errors"
	"log"
	"strconv"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 任务自动入口（任务包 reartex-agent-task-pack-v1 §5.3 / 卡 AUTO-13）。
//
// 用户在 legacy chat 发出明确渗透测试任务请求时，宿主按当前请求调用
// TaskIntake.EnsureTask：自动建任务/探索、把 session 绑回 task、创建后
// 自动判难度/深度/拓扑并落库（AUTO-08 分类器 + db.ApplyTaskAutoDecision）。
//
// 红线（卡面原文，结构上满足）：这不是给模型开放任意 create_task 工具——
// TaskIntake 只由宿主在用户请求触发时调用，不存在于任何 agent 工具注册表；
// agent 无权为自己创建无关后台任务。propose_task_escalation 保留为「从会话
// 创建新独立任务」的显式功能，不再是正常任务启动的必经卡片。
//
// 卡面差异登记（如实）：
//   - 骨架 TaskIntake{manager} 换成持有 *Server：绑定成功后的内存播报路由
//     登记（registerTaskSessionBinding）在 Server 面，Manager 够不着。
//   - 骨架 req.Scope.IsExplicitAndValid() 落成 repo 口径：scope 显式授权面
//     = 请求携带 company_ids（任务创建时即关联公司 scope，H1 面
//     scope_configured 由 seed 维护）。资产级 scope 细化随后续卡（资产在
//     会话流的圈选面），本卡钉住「无显式授权面 = 停止并请求补充」。
//   - 绑定失败不回滚创建：任务已属实存在，回滚语义不存在（与 waker 兜底
//     同款）；fail-visible 记日志 + Bound=false 供调用方播报。
//   - 判定/落库失败只记日志：任务按默认档继续（AUTO-03 第 5 步：AUTO 故障
//     回退继续任务，不要求人选难度；ApplyTaskAutoDecision 自带 manual 锁定
//     保护）。scope 门已过才有这一步；scope 缺失走 ErrScopeRequired 停止。
//   - 会话 chat 消息流的触发接线（从消息识别任务请求）随 AUTO-40/Phase 1
//     验收卡交付；本卡交付 intake 模块本体与状态流。

// ErrScopeRequired scope 缺失（第 5 步唯一不可回退猜测的前置）：宿主按
// 「只允许读操作或解释，只问 scope 这一个关键问题」处理，不建任务。
var ErrScopeRequired = errors.New("授权 scope 缺失：无法确定目标范围，请提供 scope（公司/资产授权面）后再建任务")

// UserTaskRequest 是宿主从人工会话里识别出的任务请求（宿主解析组装，非
// 模型工具面）。
type UserTaskRequest struct {
	Description string
	Goal        string
	// CompanyIDs 是显式授权面：公司 scope（创建时随任务关联）。空 = scope
	// 缺失 = ErrScopeRequired。
	CompanyIDs []int64
	// ScopeSource / ScopeReason 记本次授权面的权威来源与理由，写进
	// task_scope(source, reason)，与 POST /api/tasks 同口径（operator →
	// manual + "[operator]" 前缀，见 db.normalizeCompanyScopeProvenance）。
	// 空 = 沿用 db 层历史默认 manual。**宿主面字段**：由触发入口填，不由
	// 模型填——db 层「不给模型伪造授权来源的空间」的前提是来源不经模型手。
	ScopeSource string
	ScopeReason string
	// Features 是宿主解析的结构化特征面（AUTO-04）。ScopeKnown 由 EnsureTask
	// 按 scope 门结果统一置位（宿主传值被覆盖——scope 判定单一事实源）。
	Features agent.TaskAutoFeatures
	// LLMProfileIDs / TimeoutSeconds / PlanHeartbeatSeconds 透传创建面
	//（0/nil = 沿用创建面默认）。
	LLMProfileIDs        []int64
	TimeoutSeconds       int
	PlanHeartbeatSeconds int
}

// TaskIntakeResult 是一次 EnsureTask 的结果状态。
type TaskIntakeResult struct {
	Task     *Task
	Reused   bool // true=会话已有主绑定任务，直接复用（不重复创建）
	Bound    bool // 本次创建的任务是否成功绑回会话（首个为准语义下可能 false）
	Decided  bool // AUTO 判定已落库（回退形态也算 decided=true）
	Fallback bool // 判定走了规则回退（模型未接线/坏提案）
}

// TaskIntake 在收到人工会话中的新任务请求时由宿主调用；不暴露为 agent
// 可随意调用的工具（不存在对应工具注册）。
type TaskIntake struct {
	s          *Server
	classifier *agent.AutoClassifier
}

// NewTaskIntake 构造任务入口；classifier 允许 nil（模型未接线形态——EnsureTask
// 自动改用规则回退分类器，判定照常落库只是 fallback=true；scope 门与任务
// 创建不受影响）。
func NewTaskIntake(s *Server, classifier *agent.AutoClassifier) *TaskIntake {
	return &TaskIntake{s: s, classifier: classifier}
}

// classifierOrRules 返回判定用分类器：nil = 模型未接线 → 规则回退分类器
// （AUTO-03 第 5 步：模型不可用走规则回退继续任务，不是跳过判定）。
func (i *TaskIntake) classifierOrRules() *agent.AutoClassifier {
	if i.classifier == nil {
		return agent.NewAutoClassifier(nil)
	}
	return i.classifier
}

// EnsureTask 保证「会话 ↔ 当前任务」：已有主绑定任务则复用（用户在同一
// 任务内继续发消息，不重复创建）；没有则按 scope 门→创建→绑定→判定的
// 顺序建一个。ctx 只约束判定面（创建/绑定走 Manager/PG 同步路径）。
func (i *TaskIntake) EnsureTask(ctx context.Context, sessionID int64, req UserTaskRequest) (*TaskIntakeResult, error) {
	if i.s == nil || i.s.m == nil || i.s.m.pg == nil {
		return nil, errors.New("task intake 未就绪（manager/pg 缺失）")
	}
	// ① 复用优先：只认活任务（软删任务不复用，走重建——卡面「复用当前
	// Task」指当前有效任务）。
	taskID, bound, err := i.s.m.pg.SessionTaskID(sessionID)
	if err != nil {
		return nil, err
	}
	if bound {
		if t, ok := i.s.m.Task(strconv.FormatInt(taskID, 10)); ok && t != nil {
			// Bound=true：会话的主绑定任务就是它（复用腿不重绑、不重判）。
			return &TaskIntakeResult{Task: t, Reused: true, Bound: true}, nil
		}
	}
	// ② scope 门（第 5 步唯一不可猜前置）：无显式授权面 → 停止并请求补充
	// scope，不猜目标不猜授权范围。
	if len(req.CompanyIDs) == 0 {
		return nil, ErrScopeRequired
	}
	req.Features.ScopeKnown = true
	// ③ 创建任务（+探索），显式授权面随任务关联。
	task, err := i.s.m.CreateTaskWithOptions(req.Description, req.Goal, db.TaskCreateOptions{
		CompanyIDs:           req.CompanyIDs,
		CompanyScopeSource:   req.ScopeSource,
		CompanyScopeReason:   req.ScopeReason,
		LLMProfileIDs:        req.LLMProfileIDs,
		TimeoutSeconds:       req.TimeoutSeconds,
		PlanHeartbeatSeconds: req.PlanHeartbeatSeconds,
	})
	if err != nil {
		return nil, err
	}
	res := &TaskIntakeResult{Task: task}
	id, _ := strconv.ParseInt(task.ID, 10, 64)
	// ④ 绑定回会话（首个为准；失败不回滚创建，fail-visible）。
	if id > 0 {
		if ok, err := i.s.m.pg.BindSessionTask(sessionID, id); err != nil {
			log.Printf("[task-intake] session %d 绑定任务 %d 失败: %v", sessionID, id, err)
		} else {
			res.Bound = ok
			if ok {
				// 内存播报路由登记（任务→会话）：本模块持有 *Server 正是为了
				// 这一步——只写路由缓存，DB 绑定已在上面落库，首个为准语义
				// 由 db.BindSessionTask 保证。缺这一步任务进展不会镜像进会话。
				i.s.registerTaskSessionBinding(id, sessionID)
			}
		}
	}
	// ⑤ 创建后自动判难度/深度/拓扑并落库（AUTO-03 六步的分类器实现；模型
	// 未接线自动走规则回退面）。失败只记日志：任务按默认档继续；scope 已
	// 过门，Classify 的 ErrScopeNotKnown 在这里不可能出现（Features.ScopeKnown
	// 已置位）。AUTO-37（12.2）：ARTEX_AUTO_EXECUTION_ENABLED=false 整步跳过
	//（任务按创建默认档继续——12.3 回滚旋钮之一）。
	if id > 0 && db.AutoExecutionEnabled() {
		dec, err := i.classifierOrRules().Classify(ctx, req.Features)
		if err != nil {
			log.Printf("[task-intake] task %d 判定异常（按默认档继续）: %v", id, err)
		} else if _, err := i.s.m.pg.ApplyTaskAutoDecision(id, dec); err != nil {
			log.Printf("[task-intake] task %d 判定落库失败（按默认档继续）: %v", id, err)
		} else {
			res.Decided = true
			res.Fallback = dec.Fallback
		}
	}
	return res, nil
}
