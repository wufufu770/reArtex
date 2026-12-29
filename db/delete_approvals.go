package db

// 删除审批台账访问层（任务包 reartex-agent-task-pack-v1 §7.5 / 卡 AUTO-25）。
//
// 分工（与 AUTO-23 决策核 DeleteApprovalStore 接口面严格对齐）：
//   - CreateDeleteApproval：为一次精确删除请求建 pending 审批（action_payload
//     经 redactSecrets 递归脱敏后落库；审批仅对这一条 action_digest 生效）；
//   - ApproveDelete / DenyDelete：人工通道，仅 pending 可裁决，裁决留痕
//     （approved_by/approved_at；deny 理由进 result_summary）；批准是**带条件
//     的原子更新**（status='pending' AND expires_at > now()），过期单批准不
//     成立（AUTO-46）；条件不满足时按「已过期」与「状态已变/不存在」给不同
//     的拒绝理由；
//   - ConsumeDeleteApproval：宿主回放时一次性核销——**单条带条件的原子更新**
//     （AUTO-47），条件里同时钉住 status=approved、未过期、task_id / tool_name /
//     session_id / target_refs / action_digest 全绑定精确匹配，命中才原子改为
//     consumed。重复消费、参数变化、换工具、换目标、换会话、过期、跨 task 使用
//     一律失败（0 行 ⇒ 凭证无效）；
//   - ExpireDeleteApprovals：把过期 pending 批量翻 expired，并返回**本次翻面
//     的行**（RETURNING；重复执行幂等——已翻面的不再被选中，调用方据此做到
//     「只有翻面成功的那一次才通知」）；
//   - ListDeleteApprovals：人工 UI 的台账读取（按状态过滤）。
//
// AUTO-49（0.18.27）补的状态机与「批准 ≠ 执行」：
//   - 状态流扩到八值，合法转移表见 deleteApprovalTransitions（pending → approved |
//     denied | expired；approved → queued；queued → executing；executing → consumed |
//     failed；其余一律非法转移，非法转移不改台账一个字节）；
//   - TransitionDeleteApproval：带 status 前置条件的原子转移（只提供没有专用加固
//     实现的转移，见 deleteApprovalDedicatedTransitions）；
//   - ApproveAndEnqueueDelete：批准 API 的唯一入口——同一事务里 pending → approved
//     → queued，**不执行任何工具**；HTTP 重试幂等（已 queued/executing 的单不重复
//     入队、不产生第二次执行机会）。执行腿属 AUTO-57。
//
// AUTO-57（0.18.28）收口执行腿的状态与核销前置：
//   - ClaimDeleteApprovalForExecution：执行器认领的唯一入口（queued 且未过期 →
//     executing，单条原子条件更新；通用转移入口不提供该边，避免绕过未过期条件）；
//   - ConsumeDeleteApproval 的前置状态由 approved 改为 **executing**：未经执行器
//     认领的单（pending / approved / queued）一律不可核销，其余条件不放宽；
//   - 滞留处置：queued 到期 → expired（新增专用边 queued → expired，与凭证销毁同
//     语句）；executing 到期 → failed（到期前不自动处置）；
//   - executing → failed 的凭证销毁原因改用新增的 failed 枚举值。
//
// AUTO-50（0.18.29）收口展示口径与值级脱敏：
//   - 台账 action_payload 存的是**脱敏后**的 payload，而 action_digest 算在
//     **原始入参**上（actionpolicy.InputDigest）⇒ 操作者看到的摘要与被授权的
//     digest 本就不是同一份数据。本卡**不改 digest 口径**（仍在原始入参上算），
//     改为把口径差在展示面写清楚：UI 显式标注「这是脱敏视图，授权以 digest
//     为准」并展示完整 digest（方案 B，理由见 docs/安全不变量清单.md §4）。
//   - 脱敏从「只按键名匹配」扩到**值级**：值内嵌的秘密（命令行内联口令、URL
//     内嵌口令、Bearer/JWT、私钥块、已知凭据前缀、高熵串）不再落库、不再进
//     API 响应。既有键名脱敏行为不回归；digest、绑定、核销、状态机、凭证密文
//     一律不受影响（值级脱敏只作用于落库的展示 payload）。
//
// AUTO-59（0.18.38）建单侧运行面身份绑定（存储面，A59-1）：
//   - delete_approvals 加三列 agent_key / intent_id / working_dir（独立幂等 DDL：
//     db/schema_delete_approval_run_identity.sql；三列 NULLABLE 且**无 DEFAULT**）；
//   - CreateDeleteApproval 校验三面并写库（任一缺失即拒建单、不落行），在途合并
//     额外要求三面逐字相同（A 意图的在途单不得被 B 意图复用）；
//   - ConsumeDeleteApproval 的单条原子条件更新**追加**三条精确相等谓词
//     （agent_key=$7 / intent_id=$8 / working_dir=$9）：既有九面一条不删、不挪，
//     $1..$6 与 consumeScopeVersionPredicate 里的 $2 序号不变。NULL 永不等于任何
//     值 ⇒ 存量单自然 fail-closed（不回填、不迁移，到期由既有过期扫描翻 expired）；
//   - 读面 deleteApprovalColumns / scanDeleteApproval 同步补三列（否则 42703）；
//     三字段随 /api 审批列表可见（都不是秘密：审批台要判断「谁、在哪个目录申请的」），
//     但**不得**进 agent 可见的工具结果 / 错误文案（不把运行面结构泄露给模型）。
//   - 中间态（必须如实登记）：A59-2 / A59-3 落地前 agent 侧调用点仍传零值 ⇒
//     生产上「建不出删除审批单、也核销不了」= fail-closed，不放行任何删除。
//
// 卡面差异登记：ConsumeDeleteApproval 增加 taskID 参数（卡面签名草图只有
// (ctx,id,digest)），原因是卡面同段明文要求「跨 task 使用一律失败」——不验
// task 就兑现不了该条款，按条款优先于签名草图处理。AUTO-47 再把入参收敛成
// DeleteApprovalBinding（补 tool_name / session_id / target_refs 全绑定），并把
// 「先查再改」换成单条条件更新。

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

//go:embed schema_delete_approvals.sql
var deleteApprovalsSchemaSQL string

// deleteApprovalsSchemaReady 按连接池标记 DDL 已就位（与 EnsureLoopSchema 同款）。
var deleteApprovalsSchemaReady sync.Map

//go:embed schema_delete_approval_scope_version.sql
var deleteApprovalScopeVersionSchemaSQL string

//go:embed schema_delete_approval_states.sql
var deleteApprovalStatesSchemaSQL string

// deleteApprovalStatesSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var deleteApprovalStatesSchemaReady sync.Map

// deleteApprovalScopeVersionSchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var deleteApprovalScopeVersionSchemaReady sync.Map

// EnsureDeleteApprovalScopeVersionSchema 幂等补上 delete_approvals.scope_version 列
// （AUTO-48）。启动期用迁移连接调用；运行期连接被 markRuntimeSchemasReady 标成
// 就位后不再执行 DDL。
func (d *DB) EnsureDeleteApprovalScopeVersionSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := deleteApprovalScopeVersionSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(deleteApprovalScopeVersionSchemaSQL); err != nil {
		return fmt.Errorf("应用删除审批范围版本 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	deleteApprovalScopeVersionSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// EnsureDeleteApprovalStatesSchema 幂等把状态 CHECK 扩到八值（AUTO-49：补
// queued / executing / failed）。启动期用迁移连接调用；运行期连接被
// markRuntimeSchemasReady 标成就位后不再执行 DDL。
//
// DDL 本身幂等且并发安全（已就位则直接返回，不重排热表约束；换约束前先校验存量
// 数据，脏数据让整段 DDL 回滚），细节见 db/schema_delete_approval_states.sql。
func (d *DB) EnsureDeleteApprovalStatesSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := deleteApprovalStatesSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(deleteApprovalStatesSchemaSQL); err != nil {
		return fmt.Errorf("应用删除审批状态机 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	deleteApprovalStatesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// EnsureDeleteApprovalsSchema 幂等补上删除审批台账 DDL。启动期用迁移连接调用。
func (d *DB) EnsureDeleteApprovalsSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := deleteApprovalsSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(deleteApprovalsSchemaSQL); err != nil {
		return fmt.Errorf("应用删除审批 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	deleteApprovalsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

//go:embed schema_delete_approval_run_identity.sql
var deleteApprovalRunIdentitySchemaSQL string

// deleteApprovalRunIdentitySchemaReady 按连接池标记 DDL 已就位（markRuntimeSchemasReady 同键）。
var deleteApprovalRunIdentitySchemaReady sync.Map

// EnsureDeleteApprovalRunIdentitySchema 幂等补上 delete_approvals 的**建单侧运行面
// 身份**三列（AUTO-59：agent_key / intent_id / working_dir）与兜底 CHECK 约束。
// 启动期用迁移连接调用；运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
//
// 幂等与并发：ADD COLUMN IF NOT EXISTS 幂等；约束段是「查 → 加」两步，两个连接同时
// 首启可能撞 duplicate_object（42710）——DDL 里捕获该错后按「已在位即忽略」处理
// （不加咨询锁，不引入新的锁面）。校验 / 回滚见
// db/schema_delete_approval_run_identity.sql 文件头。
func (d *DB) EnsureDeleteApprovalRunIdentitySchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := deleteApprovalRunIdentitySchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(deleteApprovalRunIdentitySchemaSQL); err != nil {
		return fmt.Errorf("应用删除审批运行面身份 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	deleteApprovalRunIdentitySchemaReady.Store(d.DB, struct{}{})
	return nil
}

// DeleteApprovalStatus 是审批状态流八值（AUTO-49 起）。
type DeleteApprovalStatus string

const (
	DeleteApprovalPending   DeleteApprovalStatus = "pending"
	DeleteApprovalApproved  DeleteApprovalStatus = "approved"
	DeleteApprovalDenied    DeleteApprovalStatus = "denied"
	DeleteApprovalExpired   DeleteApprovalStatus = "expired"
	DeleteApprovalConsumed  DeleteApprovalStatus = "consumed"
	DeleteApprovalQueued    DeleteApprovalStatus = "queued"
	DeleteApprovalExecuting DeleteApprovalStatus = "executing"
	DeleteApprovalFailed    DeleteApprovalStatus = "failed"
)

// deleteApprovalTransitions 是**合法转移表**（AUTO-49 合同；其余一律非法转移）：
//
//	pending   → approved | denied | expired
//	approved  → queued
//	queued    → executing | expired
//	executing → consumed | failed
//
// denied / expired / consumed / failed 是**终态**（表里没有出边）。failed **不自动
// 重试**（重复执行风险）——需要再次执行时重新发起审批（一次一议）。
//
// 「批准 ≠ 执行」：批准只把单翻到 approved 并入队到 queued；queued → executing →
// consumed/failed 的执行腿由 AUTO-57 的宿主回放执行器承担。
//
// AUTO-57 补的一条边 queued → expired：已入队却到期仍无人认领的单不能永远停在
// queued（凭证还在、仍可被认领）⇒ 到期即翻 expired，并与凭证销毁同语句。
// executing 滞留（执行器崩溃）**到期前不自动处置**——没有 claimed_at 列，区分不了
// 「刚认领」与「已崩溃」；而 status 停在 executing ⟹ 闸门从未核销 ⟹ 工具确定未被
// 调用，到期后翻 failed 即可。两条都是专用路径（见 deleteApprovalDedicatedTransitions）。
var deleteApprovalTransitions = map[DeleteApprovalStatus][]DeleteApprovalStatus{
	DeleteApprovalPending:   {DeleteApprovalApproved, DeleteApprovalDenied, DeleteApprovalExpired},
	DeleteApprovalApproved:  {DeleteApprovalQueued},
	DeleteApprovalQueued:    {DeleteApprovalExecuting, DeleteApprovalExpired},
	DeleteApprovalExecuting: {DeleteApprovalConsumed, DeleteApprovalFailed},
	DeleteApprovalDenied:    nil,
	DeleteApprovalExpired:   nil,
	DeleteApprovalConsumed:  nil,
	DeleteApprovalFailed:    nil,
}

// deleteApprovalDedicatedTransitions 是状态机里**已有专用加固实现**的转移。通用入口
// TransitionDeleteApproval 刻意不提供它们：这些转移带额外的强条件（expires_at 原子
// 校验、全绑定 + scope_version 核销、与凭证销毁同语句），另起一条通用语句等于给状态机
// 开一条绕过那些条件的旁路。调用方必须走表里写明的专用函数。
var deleteApprovalDedicatedTransitions = map[[2]DeleteApprovalStatus]string{
	{DeleteApprovalPending, DeleteApprovalApproved}: "ApproveDelete / ApproveAndEnqueueDelete（带 expires_at > now() 的原子条件更新）",
	{DeleteApprovalPending, DeleteApprovalDenied}:   "DenyDelete（与凭证销毁同语句）",
	{DeleteApprovalPending, DeleteApprovalExpired}:  "ExpireDeleteApprovalIfDue / ExpireDeleteApprovals（与凭证销毁同语句）",
	{DeleteApprovalQueued, DeleteApprovalExecuting}: "ClaimDeleteApprovalForExecution（带 expires_at > now() 的原子条件更新；" +
		"通用入口不提供，避免绕过未过期条件）",
	{DeleteApprovalQueued, DeleteApprovalExpired}: "ExpireQueuedDeleteApprovals（到期 queued 翻 expired，与凭证销毁同语句）",
	{DeleteApprovalExecuting, DeleteApprovalConsumed}: "ConsumeDeleteApproval（单条原子条件更新：全绑定 + scope_version + 未过期；" +
		"AUTO-57 起前置状态是 executing——未经执行器认领的单不可核销）",
}

// ValidDeleteApprovalTransition 报告 from → to 是否在合法转移表内（未知状态值一律
// false）。纯函数：状态机判定不触库，非法转移在进 SQL 之前就被拒。
func ValidDeleteApprovalTransition(from, to string) bool {
	f, t := DeleteApprovalStatus(from), DeleteApprovalStatus(to)
	if !ValidDeleteApprovalStatus(from) || !ValidDeleteApprovalStatus(to) {
		return false
	}
	for _, next := range deleteApprovalTransitions[f] {
		if next == t {
			return true
		}
	}
	return false
}

// ErrDeleteApprovalIllegalTransition 标记「非法状态转移」（AUTO-49）。包住
// ErrDeleteApprovalInvalid：仍是业务性失败（闸门侧映射不变），但让调用方能用
// errors.Is 把「转移表不允许」与「不存在 / 状态已变」分开。错误文案只在服务端
// 日志与审计里用，**不得**原样回给 agent / 外部（HTTP handler 自己写对外文案）。
var ErrDeleteApprovalIllegalTransition = fmt.Errorf("%w: 非法状态转移", ErrDeleteApprovalInvalid)

// ErrDeleteApprovalTransitionOwned 标记「该转移由专用加固路径承担，通用入口不提供」。
var ErrDeleteApprovalTransitionOwned = errors.New("该状态转移由专用加固路径承担，通用转移入口不提供")

// DeleteApprovalDefaultTTL 是 pending 审批的默认有效期（零值请求时的兜底；
// 审批不是永久 allowlist，过期未裁即作废）。
const DeleteApprovalDefaultTTL = 15 * time.Minute

// A-08 审批防疲劳（AUTO-31，卡面 8.4-④）双参：同任务在
// DeleteApprovalBurstWindow 窗口内在途（pending）删除审批达到
// DeleteApprovalBurstLimit 张时拒绝建新单（闸侧 fail-closed 拒绝该次删除
// 申请）；同一 task+digest 的在途单合并复用。防疲劳只对 delete approvals 做
// ——普通非删除动作没有审批 pending 行（管道闸零审批面），本就不产生打扰。
const (
	DeleteApprovalBurstWindow = 10 * time.Minute
	DeleteApprovalBurstLimit  = 5
)

// ErrDeleteApprovalInvalid 标记业务性失败（不存在/状态不符/digest 失配/
// 过期/跨任务）：闸门侧适配层把它映射为凭证无效（ok=false），基础设施错误
// 才透传为 err。
var ErrDeleteApprovalInvalid = errors.New("delete approval 凭证无效（不存在/状态不符/参数失配/过期/跨任务）")

// ErrDeleteApprovalExpired 是「过期」这一类拒绝的专用标记（AUTO-46）：包住
// ErrDeleteApprovalInvalid（仍是业务性失败，闸门侧映射不变），但让调用方能
// 用 errors.Is 把「已过期」与「状态已变/不存在」分开——批准路径据此给不同
// 的拒绝理由并触发过期翻面与通知，扫描器与批准路径共用同一套语义。
var ErrDeleteApprovalExpired = fmt.Errorf("%w: 审批已过期", ErrDeleteApprovalInvalid)

// DeleteApproval 是一行审批台账。
type DeleteApproval struct {
	ID            string          `json:"id"`
	TaskID        int64           `json:"task_id"`
	SessionID     string          `json:"session_id"`
	ToolName      string          `json:"tool_name"`
	TargetRefs    []string        `json:"target_refs"`
	ActionPayload json.RawMessage `json:"action_payload"`
	ActionDigest  string          `json:"action_digest"`
	Reason        string          `json:"reason"`
	Status        string          `json:"status"`
	RequestedAt   time.Time       `json:"requested_at"`
	ExpiresAt     time.Time       `json:"expires_at"`
	ApprovedBy    string          `json:"approved_by"`
	ApprovedAt    *time.Time      `json:"approved_at"`
	ConsumedAt    *time.Time      `json:"consumed_at"`
	ResultSummary string          `json:"result_summary"`
	// ScopeVersion 是建单时的任务授权范围版本（AUTO-48；db.ScopeVersionOf 口径）。
	// 回放核销时必须等于**当前**版本（核销语句内取，防 TOCTOU），不等即旧审批失效。
	ScopeVersion int64 `json:"scope_version"`
	// AgentKey / IntentID / WorkingDir 是**建单侧运行面身份**（AUTO-59）：发起这次
	// 删除的 lane、意图与工作目录。存量行（建列之前的单）三列是 NULL，读回零值
	// （"" / 0 / ""）——它们核销必失败（NULL 永不等于任何值）。
	// 三者都不是秘密（审批台需要它们判断「这张单是谁、在哪个目录申请的」），随
	// /api 审批列表可见；但不得进 agent 可见的工具结果 / 错误文案。
	AgentKey   string `json:"agent_key"`
	IntentID   int64  `json:"intent_id"`
	WorkingDir string `json:"working_dir"`
}

// DeleteApprovalRequest 是建审批的入参。
type DeleteApprovalRequest struct {
	TaskID     int64
	SessionID  string
	ToolName   string
	TargetRefs []string
	// Payload 是执行所需的最小参数（原始入参投影）。写库前经 redactSecrets
	// 递归脱敏，secret 形键值以 [REDACTED] 占位、原值不落库。
	Payload json.RawMessage
	// Digest 是精确入参摘要（闸门侧 InputDigest 产出）；审批仅对这一条生效。
	Digest string
	Reason string
	// ExpiresIn 是有效期；<=0 时取 DeleteApprovalDefaultTTL。
	ExpiresIn time.Duration
	// AgentKey / IntentID / WorkingDir 是**建单侧运行面身份**（AUTO-59），由 agent
	// 层读出后以纯数据类型穿过 ActionEnvelope 传进来：db 层**不推导、不兜底**，
	// 只校验 + 落库 + 比对（agent 已 import db，反向 import 成环；db 也读不到 ctx）。
	// 三条禁令（违反其中一条 = 伪造身份）：
	//  1. 不得用零值 / 默认值冒充（""、0、"/"、进程 cwd）；
	//  2. 不得用**任务级运行面**（task dir / task_id）顶替意图级身份；
	//  3. 不得从 db.tool_usage 按时间窗反查（并发 worker 下有歧义，反查只是猜测）。
	AgentKey   string
	IntentID   int64
	WorkingDir string
}

// ValidDeleteApprovalStatus 报告 s 是否状态流八值之一（空串不合法）。
func ValidDeleteApprovalStatus(s string) bool {
	switch DeleteApprovalStatus(s) {
	case DeleteApprovalPending, DeleteApprovalApproved, DeleteApprovalDenied,
		DeleteApprovalExpired, DeleteApprovalConsumed,
		DeleteApprovalQueued, DeleteApprovalExecuting, DeleteApprovalFailed:
		return true
	}
	return false
}

// CreateDeleteApproval 建一条 pending 审批。task_id 必须是真实任务行
// （FK 兜底）；payload 先脱敏再落库。
func (d *DB) CreateDeleteApproval(ctx context.Context, req DeleteApprovalRequest) (*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	if req.TaskID <= 0 {
		return nil, errors.New("delete approval 需要 task_id（删除审批是任务作用域面）")
	}
	if strings.TrimSpace(req.ToolName) == "" {
		return nil, errors.New("delete approval 需要 tool_name")
	}
	if strings.TrimSpace(req.Digest) == "" {
		return nil, errors.New("delete approval 需要 action digest（一次一议）")
	}
	// AUTO-59：建单侧运行面身份**三面齐全**才建单（fail-closed，不落行）。
	// 校验用 TrimSpace 判「实质为空」，落库仍写**原值**（核销侧逐字比对，两侧同源）。
	// 这里刻意不给任何兜底（不取进程 cwd、不填 task 级目录、不反查 tool_usage）：
	// 兜底值等于伪造身份——"看起来像绑定了"比没有值更危险（intent_id=0 在 SoD 侧
	// 等于「不受管」，见 agent/sod_scope.go）。planner / mainagent / chat 恒 IntentID=0
	// ⇒ 从此建不出删除审批单（用户已认账的可用性收窄，方向是 fail-closed）。
	if strings.TrimSpace(req.AgentKey) == "" {
		return nil, errors.New("delete approval 需要 agent_key（建单侧运行面身份：哪条 lane）")
	}
	if req.IntentID <= 0 {
		return nil, errors.New("delete approval 需要 intent_id > 0（建单侧运行面身份：哪个意图；任务级身份不得顶替）")
	}
	if strings.TrimSpace(req.WorkingDir) == "" {
		return nil, errors.New("delete approval 需要 working_dir（建单侧运行面身份：哪个工作目录）")
	}
	// AUTO-48：审批单绑定建单时的任务授权范围版本。读不到（任务不存在/报错）即
	// fail-closed 不建单——不写 0 冒充「未变更」：0 是合法版本值（范围自迁移以来
	// 从未变更才是 0），把它与「查不到任务」混同会让回放侧把查不到误判成范围未变。
	scopeVersion, err := d.ScopeVersionOf(ctx, req.TaskID)
	if err != nil {
		return nil, fmt.Errorf("读任务授权范围版本失败（fail-closed，不建审批）: %w", err)
	}
	payload, err := redactSecrets(req.Payload)
	if err != nil {
		return nil, fmt.Errorf("payload 脱敏失败: %w", err)
	}
	ttl := req.ExpiresIn
	if ttl == 0 {
		ttl = DeleteApprovalDefaultTTL // 零值兜底；负值=显式已过期（过期流测试用）
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, fmt.Errorf("生成审批 id: %w", err)
	}
	targets, err := json.Marshal(orEmptySlice(req.TargetRefs))
	if err != nil {
		return nil, fmt.Errorf("序列化目标引用: %w", err)
	}
	expires := time.Now().Add(ttl)
	row := &DeleteApproval{
		ID:            id.String(),
		TaskID:        req.TaskID,
		SessionID:     req.SessionID,
		ToolName:      req.ToolName,
		TargetRefs:    orEmptySlice(req.TargetRefs),
		ActionPayload: payload,
		ActionDigest:  req.Digest,
		Reason:        req.Reason,
		Status:        string(DeleteApprovalPending),
		ExpiresAt:     expires,
		ScopeVersion:  scopeVersion,
		AgentKey:      req.AgentKey,
		IntentID:      req.IntentID,
		WorkingDir:    req.WorkingDir,
	}
	// AUTO-56（0.18.25）：回放凭证——**原始入参**（req.Payload，不是脱敏后的
	// payload）加密后与审批单**同事务**落库；凭证 expires_at 取审批的 expires_at。
	// 主密钥不可用 / 原始入参为空 / 凭证表 DDL 不可用 ⇒ 不写凭证行、审批单照常
	// 创建（既有建单行为不回归；回放侧读不到凭证即 fail-closed）。**绝不降级明文。**
	cipher := sealDeleteApprovalCredential(row.ID, req.Payload)
	credSchemaOK := false
	if cipher != "" {
		if err := d.EnsureDeleteApprovalCredentialsSchema(); err == nil {
			credSchemaOK = true
		}
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("开启删除审批事务: %w", err)
	}
	defer tx.Rollback()
	// 合并查询、窗口计数与插入同事务，并以事务级 advisory lock 串行化建单：
	// 并发请求不会各自数到 n < burst 后各插一张，也不会给同一 digest 插出两张
	// pending（不放宽任何安全判定，只消除读-改-写窗口）。
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, deleteApprovalCreateLockKey); err != nil {
		return nil, fmt.Errorf("获取删除审批建单锁失败: %w", err)
	}
	// A-08 防疲劳（AUTO-31）：先合并（同 task+digest 在途 pending 复用同一单
	// ——一个在途 digest 恰一张单，一次一议不变；已裁决行不合并，拒绝后重新
	// 申请照常新开），再限速（窗口内待审超限拒绝建单）。
	// AUTO-59：复用条件**同时**要求 scope_version 与运行面三面相同——只按
	// task+digest 复用会让 A 意图的在途单被 B 意图（或另一个目录上的一次执行）
	// 借走，正是本卡要消灭的借用。身份不同 ⇒ 各自建单（防疲劳限速照常生效）。
	if existing, err := pendingDeleteApprovalByDigestQ(ctx, tx, req.TaskID, req.Digest); err != nil {
		return nil, fmt.Errorf("查在途同 digest 审批: %w", err)
	} else if existing != nil && existing.ScopeVersion == scopeVersion &&
		existing.AgentKey == req.AgentKey &&
		existing.IntentID == req.IntentID &&
		existing.WorkingDir == req.WorkingDir {
		return existing, nil
	}
	// AUTO-48：范围已变更的在途同 digest 单**不得**被合并复用（复用等于让旧审批
	// 继续有效）⇒ 另开新单；防疲劳限速照常生效，旧单等裁决或过期。
	if n, err := countPendingDeleteApprovalsSinceQ(ctx, tx, req.TaskID, time.Now().Add(-DeleteApprovalBurstWindow)); err != nil {
		return nil, fmt.Errorf("查审批防疲劳窗口: %w", err)
	} else if n >= DeleteApprovalBurstLimit {
		return nil, fmt.Errorf("删除审批防疲劳：任务 %d 在 %s 窗口内待审删除已达 %d 张，拒绝新单（请等待既有审批裁决或换非删除路径）",
			req.TaskID, DeleteApprovalBurstWindow, n)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO delete_approvals
		   (id, task_id, session_id, tool_name, target_refs, action_payload,
		    action_digest, reason, status, expires_at, scope_version,
		    agent_key, intent_id, working_dir)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		row.ID, row.TaskID, row.SessionID, row.ToolName, targets,
		payload, row.ActionDigest, row.Reason, row.Status, row.ExpiresAt,
		row.ScopeVersion, row.AgentKey, row.IntentID, row.WorkingDir); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("写入删除审批: %w", err)
	}
	if cipher != "" && credSchemaOK {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO delete_approval_credentials (approval_id, ciphertext, expires_at)
			 SELECT a.id, $2, a.expires_at FROM delete_approvals a WHERE a.id = $1
			 ON CONFLICT (approval_id) DO NOTHING`,
			row.ID, cipher); err != nil {
			// 凭证写不进去就不留「可批准却无法回放」的空转单：整单回滚。
			_ = tx.Rollback()
			return nil, fmt.Errorf("写入删除审批回放凭证: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("提交删除审批事务: %w", err)
	}
	return row, nil
}

// deleteApprovalCreateLockKey 是建单合并+窗口限速的事务级 advisory 锁键
// （与 schema/company/evidence/audit 等保留键不冲突）。
const deleteApprovalCreateLockKey int64 = 7337741007

// deleteApprovalQuerier 让合并查询与窗口计数既能走 *DB 也能走建单事务 *sql.Tx。
type deleteApprovalQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// pendingDeleteApprovalByDigest 读同 task+digest 的在途 pending 单（防疲劳合并
// 用；不存在返回 nil, nil）。
func (d *DB) pendingDeleteApprovalByDigest(ctx context.Context, taskID int64, digest string) (*DeleteApproval, error) {
	return pendingDeleteApprovalByDigestQ(ctx, d, taskID, digest)
}

func pendingDeleteApprovalByDigestQ(ctx context.Context, q deleteApprovalQuerier, taskID int64, digest string) (*DeleteApproval, error) {
	row, err := scanDeleteApproval(q.QueryRowContext(ctx,
		`SELECT `+deleteApprovalColumns+`
		   FROM delete_approvals WHERE task_id=$1 AND action_digest=$2 AND status='pending'
		   ORDER BY requested_at DESC LIMIT 1`, taskID, digest))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

// countPendingDeleteApprovalsSince 统计任务自 since 起的在途 pending 单数
// （防疲劳限速窗口计数）。
func (d *DB) countPendingDeleteApprovalsSince(ctx context.Context, taskID int64, since time.Time) (int, error) {
	return countPendingDeleteApprovalsSinceQ(ctx, d, taskID, since)
}

func countPendingDeleteApprovalsSinceQ(ctx context.Context, q deleteApprovalQuerier, taskID int64, since time.Time) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM delete_approvals WHERE task_id=$1 AND status='pending' AND requested_at >= $2`,
		taskID, since).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// ApproveDelete 把一条**未过期**的 pending 审批裁决为 approved（人工通道留痕）。
//
// AUTO-46：批准是**一条带条件的原子更新**——`status='pending' AND
// expires_at > now()` 在同一条语句里判定，不做「先查再改」的两步，扫描器与
// 批准之间不存在「查的时候还没过期、改的时候已过期」的竞态窗口。条件不满足
// 时只读一次台账分类拒绝理由（分类只影响理由与后续通知，不影响「不可批准」
// 这一事实）：
//   - 已过期（status=expired，或仍 pending 但 expires_at <= now()）
//     → ErrDeleteApprovalExpired（调用方据此翻面 + 通知）；
//   - 不存在 / 状态已变（approved/denied/consumed）→ ErrDeleteApprovalInvalid
//     （既有语义不变）。
//
// 本函数**不**自行翻面：翻面由调用方经 ExpireDeleteApprovalIfDue 做（原子、
// 幂等），这样「谁翻面谁通知」——批准路径与扫描器并发时只有翻面成功的一方
// 发通知，不会重复播报。非过期路径的行为与改动前逐字一致。
func (d *DB) ApproveDelete(ctx context.Context, id, humanActor string) error {
	if strings.TrimSpace(humanActor) == "" {
		return errors.New("审批必须留痕操作人（humanActor 必填）")
	}
	res, err := d.ExecContext(ctx,
		`UPDATE delete_approvals
		    SET status='approved', approved_by=$2, approved_at=now()
		  WHERE id=$1 AND status='pending' AND expires_at > now()`,
		id, humanActor)
	if err != nil {
		return fmt.Errorf("批准删除审批: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		// 读不出受影响行数就绝不能当作「已批准」返回成功（AUTO-46 补充）。
		return fmt.Errorf("读删除审批受影响行数: %w", err)
	}
	if n == 0 {
		status, due, found, qerr := d.deleteApprovalState(ctx, id)
		if qerr != nil {
			return fmt.Errorf("读删除审批状态: %w", qerr)
		}
		if found && (status == string(DeleteApprovalExpired) ||
			(status == string(DeleteApprovalPending) && due)) {
			return fmt.Errorf("%w: 审批已过期，不能批准", ErrDeleteApprovalExpired)
		}
		return ErrDeleteApprovalInvalid
	}
	return nil
}

// deleteApprovalQueryer 兼容 *DB 与 *sql.Tx（状态读取与转移语句的两种执行面）。
type deleteApprovalQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// deleteApprovalStateOf 读单条审批的当前状态与「是否已到 expires_at」。
// 到期判定用库内 now()，与批准/翻面语句同一时钟（避免进程时钟与库时钟
// 不一致时出现「批准判未过期、扫描判已过期」的缝隙）。不存在返回 found=false。
func deleteApprovalStateOf(ctx context.Context, q deleteApprovalQueryer, id string) (status string, due bool, found bool, err error) {
	err = q.QueryRowContext(ctx,
		`SELECT status, (expires_at <= now()) FROM delete_approvals WHERE id=$1`, id).
		Scan(&status, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	return status, due, true, nil
}

// deleteApprovalState 是 deleteApprovalStateOf 的连接池版本（既有调用点不变）。
func (d *DB) deleteApprovalState(ctx context.Context, id string) (status string, due bool, found bool, err error) {
	return deleteApprovalStateOf(ctx, d, id)
}

// TransitionDeleteApproval 按状态机转移表把一条审批从 from 原子翻到 to（AUTO-49）。
//
// **只提供没有专用加固实现的转移**：approved → queued、executing → failed。其余
// 转移（pending → approved/denied/expired、queued → executing、queued → expired、
// executing → consumed）由表里写明的专用函数承担（见
// deleteApprovalDedicatedTransitions），通用入口刻意不提供——另起一条通用语句
// 等于给状态机开一条绕过 expires_at 原子校验、绕过认领条件、全绑定 +
// scope_version 核销的旁路。
//
// 语义：
//   - 非法转移（不在转移表内 / 含未知状态值）⇒ ErrDeleteApprovalIllegalTransition，
//     **不触库**、台账一个字节都不改；
//   - 合法转移但前置状态不满足（并发下别人先翻了）⇒ 0 行 ⇒ 同样按非法转移拒绝，
//     错误文案带当前状态（只给服务端日志/审计定位，不回给 agent）；
//   - 转移是**带 status 前置条件的原子更新**（WHERE id=$1 AND status=$2），不做
//     「先查再改」；
//   - executing → failed 是终态且不重试 ⇒ 与翻面**同一条语句**销毁回放凭证
//     （CTE；销毁原因用 AUTO-57 补进封闭枚举的 failed，杜绝二次使用）。
func (d *DB) TransitionDeleteApproval(ctx context.Context, id string, from, to DeleteApprovalStatus) (*DeleteApproval, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配")
	}
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	return d.transitionDeleteApprovalQ(ctx, d, id, from, to)
}

// transitionDeleteApprovalQ 是 TransitionDeleteApproval 的执行面（q 可以是连接池或
// 事务），供批准并入队路径在**同一事务**里复用同一条转移语句。
func (d *DB) transitionDeleteApprovalQ(ctx context.Context, q deleteApprovalQueryer, id string, from, to DeleteApprovalStatus) (*DeleteApproval, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: 审批 id 为空", ErrDeleteApprovalInvalid)
	}
	if !ValidDeleteApprovalTransition(string(from), string(to)) {
		return nil, fmt.Errorf("%w: %s → %s 不在状态机转移表内", ErrDeleteApprovalIllegalTransition, from, to)
	}
	if owner, ok := deleteApprovalDedicatedTransitions[[2]DeleteApprovalStatus{from, to}]; ok {
		return nil, fmt.Errorf("%w: %s → %s 走 %s", ErrDeleteApprovalTransitionOwned, from, to, owner)
	}
	stmt := `UPDATE delete_approvals SET status=$3
		  WHERE id=$1 AND status=$2`
	if to == DeleteApprovalQueued {
		// 入队腿额外要求未过期：过期的批准不得入队（AUTO-46 口径）。0 行时调用方
		// （ApproveAndEnqueueDelete）按「已过期」与「已被并发入队」分别处置。
		stmt += ` AND expires_at > now()`
	}
	stmt += ` RETURNING ` + deleteApprovalColumns
	if to == DeleteApprovalFailed {
		// 终态 failed 不重试 ⇒ 回放凭证不得继续可读：与翻面同一条语句销毁。
		if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
			return nil, err
		}
		destroyCTE, err := destroyCredentialsForFlipped(DeleteApprovalCredentialDestroyedFailed)
		if err != nil {
			return nil, err
		}
		stmt = `WITH flipped AS (` + stmt + `), ` + destroyCTE + `
		 SELECT ` + deleteApprovalColumns + ` FROM flipped`
	}
	row, err := scanDeleteApproval(q.QueryRowContext(ctx, stmt, id, string(from), string(to)))
	if errors.Is(err, sql.ErrNoRows) {
		status, _, found, qerr := deleteApprovalStateOf(ctx, q, id)
		if qerr != nil {
			return nil, fmt.Errorf("读删除审批状态: %w", qerr)
		}
		if !found {
			return nil, fmt.Errorf("%w: 审批不存在", ErrDeleteApprovalInvalid)
		}
		return nil, fmt.Errorf("%w: 当前状态 %s 不满足前置状态 %s（%s → %s）",
			ErrDeleteApprovalIllegalTransition, status, from, from, to)
	}
	if err != nil {
		return nil, fmt.Errorf("转移删除审批状态: %w", err)
	}
	return row, nil
}

// ApproveAndEnqueueDelete 是**批准 API 的唯一入口**：原子地「登记批准 + 入队」
// （AUTO-49），**绝不执行任何工具**——执行腿（queued → executing → consumed/failed）
// 由 AUTO-57 的宿主回放执行器承担。
//
// 原子性：同一事务里的两条带前置状态的条件更新——
//
//	① pending → approved（沿用 AUTO-46 的原子条件 status='pending' AND expires_at > now()）
//	② approved → queued（条件 status='approved' AND expires_at > now()）
//
// 任一步失败整事务回滚，不存在「已批准但没入队」或「入队了却没留批准痕迹」的中间态。
//
// 幂等（HTTP 重试安全）：
//   - 当前状态已是 queued / executing ⇒ 返回既有行、enqueued=false：**不重复入队、
//     不产生第二次执行机会**；
//   - 当前状态是 approved（遗留路径留下的未入队单）⇒ 补做合法转移 approved → queued，
//     enqueued=true；已过期则按过期拒绝；
//   - denied / consumed / failed / 不存在 ⇒ ErrDeleteApprovalInvalid；过期（expired，
//     或仍 pending 但已到期）⇒ ErrDeleteApprovalExpired（AUTO-46 口径不回归，翻面仍
//     由调用方经 ExpireDeleteApprovalIfDue 做，「谁翻面谁通知」）。
//
// 返回 (行, 本次是否真的入队, 错误)。
func (d *DB) ApproveAndEnqueueDelete(ctx context.Context, id, humanActor string) (*DeleteApproval, bool, error) {
	if d == nil || d.DB == nil {
		return nil, false, errors.New("数据库未装配")
	}
	if strings.TrimSpace(humanActor) == "" {
		return nil, false, errors.New("审批必须留痕操作人（humanActor 必填）")
	}
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, false, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("开启批准并入队事务: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	// ① pending → approved（AUTO-46 的原子条件，条件不满足即 0 行）。返回行只用于
	// 判定是否命中（命中即继续入队），入队后的最终行由第 ② 步的 RETURNING 给出。
	_, err = scanDeleteApproval(tx.QueryRowContext(ctx,
		`UPDATE delete_approvals
		    SET status='approved', approved_by=$2, approved_at=now()
		  WHERE id=$1 AND status='pending' AND expires_at > now()
		  RETURNING `+deleteApprovalColumns, id, humanActor))
	if err == nil {
		// ② approved → queued（同一事务；走状态机通用转移语句，前置状态钉死）。
		queued, qerr := d.transitionDeleteApprovalQ(ctx, tx, id, DeleteApprovalApproved, DeleteApprovalQueued)
		if qerr != nil {
			return nil, false, fmt.Errorf("入队删除审批: %w", qerr)
		}
		if cerr := tx.Commit(); cerr != nil {
			return nil, false, fmt.Errorf("提交批准并入队事务: %w", cerr)
		}
		committed = true
		return queued, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("批准删除审批: %w", err)
	}

	// ① 0 行：不是「不可批准」就是「已经批准过」。读台账分类（只影响理由与是否补做
	// 入队，不影响「不重复入队、不产生第二次执行机会」这一事实）。
	status, due, found, qerr := deleteApprovalStateOf(ctx, tx, id)
	if qerr != nil {
		return nil, false, fmt.Errorf("读删除审批状态: %w", qerr)
	}
	if !found {
		return nil, false, ErrDeleteApprovalInvalid
	}
	switch DeleteApprovalStatus(status) {
	case DeleteApprovalPending:
		if due {
			return nil, false, fmt.Errorf("%w: 审批已过期，不能批准", ErrDeleteApprovalExpired)
		}
		return nil, false, ErrDeleteApprovalInvalid // 并发下刚被别处翻面
	case DeleteApprovalExpired:
		return nil, false, fmt.Errorf("%w: 审批已过期，不能批准", ErrDeleteApprovalExpired)
	case DeleteApprovalApproved:
		// 补做合法转移 approved → queued（遗留路径留下的未入队单）；未过期才入队。
		queued, qerr2 := d.transitionDeleteApprovalQ(ctx, tx, id, DeleteApprovalApproved, DeleteApprovalQueued)
		if errors.Is(qerr2, ErrDeleteApprovalIllegalTransition) {
			// 0 行：要么刚被并发入队（幂等），要么已到期。
			if due {
				return nil, false, fmt.Errorf("%w: 审批已过期，不能入队", ErrDeleteApprovalExpired)
			}
			existing, gerr := d.DeleteApprovalByID(ctx, id)
			if gerr != nil {
				return nil, false, gerr
			}
			if existing != nil && (existing.Status == string(DeleteApprovalQueued) ||
				existing.Status == string(DeleteApprovalExecuting)) {
				return existing, false, nil
			}
			return nil, false, ErrDeleteApprovalInvalid
		}
		if qerr2 != nil {
			return nil, false, fmt.Errorf("入队删除审批: %w", qerr2)
		}
		if cerr := tx.Commit(); cerr != nil {
			return nil, false, fmt.Errorf("提交批准并入队事务: %w", cerr)
		}
		committed = true
		return queued, true, nil
	case DeleteApprovalQueued, DeleteApprovalExecuting:
		// 幂等：这张单已被批准并入队过（HTTP 重试）。返回既有结果，不重复入队。
		existing, gerr := d.DeleteApprovalByID(ctx, id)
		if gerr != nil {
			return nil, false, gerr
		}
		return existing, false, nil
	default: // denied / consumed / failed / 表外值
		return nil, false, ErrDeleteApprovalInvalid
	}
}

// DenyDelete 把一条 pending 审批裁决为 denied（理由进 result_summary 留痕）。
func (d *DB) DenyDelete(ctx context.Context, id, humanActor, reason string) error {
	if strings.TrimSpace(humanActor) == "" {
		return errors.New("驳回必须留痕操作人（humanActor 必填）")
	}
	// AUTO-56：拒绝与凭证销毁同一条语句（CTE）；只有真的翻面才销毁。
	destroyCTE, err := destroyCredentialsForFlipped(DeleteApprovalCredentialDestroyedDenied)
	if err != nil {
		return err
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return err
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`WITH flipped AS (
		    UPDATE delete_approvals
		      SET status='denied', approved_by=$2, approved_at=now(),
		          result_summary=$3
		    WHERE id=$1 AND status='pending'
		    RETURNING id
		 ), `+destroyCTE+`
		 SELECT count(*) FROM flipped`,
		id, humanActor, reason).Scan(&n); err != nil {
		return fmt.Errorf("驳回删除审批: %w", err)
	}
	if n == 0 {
		return ErrDeleteApprovalInvalid
	}
	return nil
}

// ClaimDeleteApprovalForExecution 是**执行器认领**的唯一入口（AUTO-57）：
// 把一条已入队且未过期的单原子翻到 executing，返回认领到的行。
//
//   - 单条带条件的原子更新：`WHERE id=$1 AND status='queued' AND expires_at > now()`，
//     不做「先查再改」；并发/重复触发只有一方命中（另一方 0 行）⇒ 幂等且不产生
//     第二次执行机会；
//   - queued 之外的状态（pending / approved / executing / 终态）一律不可认领；
//     过期不可认领（0 行时按「已过期」与「状态不符/不存在」给不同理由，都包住
//     ErrDeleteApprovalInvalid，调用方映射不变）；
//   - **认领不销毁凭证**：回放凭证正是执行器认领后要读的那一份；
//   - 本函数不做任何工具调用，也不核销——核销只发生在闸门回放路径里
//     （ConsumeDeleteApproval），执行器不得自行改状态绕过闸门。
//
// 认领后 status 停在 executing ⟹ 闸门从未核销 ⟹ 工具确定未被调用（这是 AUTO-57
// 滞留口径的判据：没有 claimed_at 列，到期前不自动处置）。
func (d *DB) ClaimDeleteApprovalForExecution(ctx context.Context, id string) (*DeleteApproval, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配")
	}
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("%w: 审批 id 为空", ErrDeleteApprovalInvalid)
	}
	row, err := scanDeleteApproval(d.QueryRowContext(ctx,
		`UPDATE delete_approvals SET status='executing'
		  WHERE id=$1 AND status='queued' AND expires_at > now()
		  RETURNING `+deleteApprovalColumns, id))
	if errors.Is(err, sql.ErrNoRows) {
		status, due, found, qerr := d.deleteApprovalState(ctx, id)
		if qerr != nil {
			return nil, fmt.Errorf("读删除审批状态: %w", qerr)
		}
		if !found {
			return nil, fmt.Errorf("%w: 审批不存在", ErrDeleteApprovalInvalid)
		}
		if due {
			return nil, fmt.Errorf("%w: 审批已过期，不能认领", ErrDeleteApprovalExpired)
		}
		return nil, fmt.Errorf("%w: 当前状态 %s 不可认领（只有 queued 且未过期的单可被认领）",
			ErrDeleteApprovalInvalid, status)
	}
	if err != nil {
		return nil, fmt.Errorf("认领删除审批: %w", err)
	}
	return row, nil
}

// DeleteApprovalBinding 是核销时必须与台账**逐项精确匹配**的全绑定（AUTO-47）。
// 任何一项不符 ⇒ 条件更新 0 行 ⇒ 凭证无效（fail-closed）：
//   - TaskID / ToolName / Digest：跨任务、换工具、改参数一律失配；
//   - SessionID：精确相等（任务内运行两边都是空串即匹配；不许「为空则跳过」）；
//   - TargetRefs：按 JSONB 精确相等比对（顺序敏感；任何一边为空都不跳过）；
//   - AgentKey / IntentID / WorkingDir（AUTO-59 建单侧运行面身份三面）：精确相等。
//     三者把「同一份 argv」升格为「同一批文件」（相对路径按同一基目录解析）并禁止
//     交叉意图借用同一张单；存量行三列为 NULL ⇒ 与任何值都不相等 ⇒ 核销必失败。
type DeleteApprovalBinding struct {
	TaskID     int64
	SessionID  string
	ToolName   string
	TargetRefs []string
	Digest     string
	AgentKey   string
	IntentID   int64
	WorkingDir string
}

// ConsumeDeleteApproval 宿主回放时一次性核销：**单条带条件的原子更新**（不做
// 「先查再改」）——条件同时钉住 id / status='executing' / task_id / tool_name /
// session_id / target_refs / action_digest / 未过期，命中才翻 consumed；0 行一律
// 按「凭证无效」返回包装的 ErrDeleteApprovalInvalid（不区分是哪一项不符，避免把
// 绑定面泄露给 agent）。基础设施错误原样透传。
//
// AUTO-48：条件里再加一条 scope_version 比对——审批绑定的范围版本必须等于
// **当前**任务范围版本，且当前版本在**本条语句内**用子查询取（见
// consumeScopeVersionPredicate），不在 Go 侧预读：范围一旦变更，旧审批失效、
// 要求重新审批；范围在「预读」与「核销」之间变更也不会被漏判（TOCTOU）。
// 任一侧读不到版本（任务行不存在 / 该列缺失）⇒ 条件不成立或语句报错 ⇒ 拒绝。
//
// AUTO-57：核销前置状态由 approved 改为 **executing**——只有被宿主回放执行器认领
// （ClaimDeleteApprovalForExecution）过的单才可核销；approved / queued / pending
// 一律不可核销（生产批准路径已原子推到 queued，若前置仍是 approved 则生产上不存在
// 可核销的行，回放闭环不可达）。其余条件（全绑定、scope_version 子查询、未过期、
// 一次性、并发单赢家）**一律不放宽**。
//
// AUTO-59：条件**末尾追加**三条运行面身份谓词（agent_key=$7 / intent_id=$8 /
// working_dir=$9）。它们只做精确相等、**不删不挪任何既有谓词、不 OR 放宽**：既有九面
// （id / status / task_id / tool_name / session_id / target_refs / action_digest /
// expires_at / scope_version 子查询）逐字保持，参数序号 $1..$6 与
// consumeScopeVersionPredicate 里的 $2 一律不变。存量行三列是 NULL ⇒ 三值逻辑下
// 条件不成立 ⇒ 0 行 ⇒ 凭证无效（fail-closed，不回填存量行）。
//
// 一次性与并发：条件更新在库里对同一行加行锁，且 status='executing' 是前置条件，
// 并发核销只有一方命中（另一方 0 行），已 consumed 的行不再满足条件。过期判定用
// 库内 now()，与批准/翻面语句同一时钟（AUTO-46 口径不回归）。
func (d *DB) ConsumeDeleteApproval(ctx context.Context, id string, bind DeleteApprovalBinding) (*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	targets, err := json.Marshal(orEmptySlice(bind.TargetRefs))
	if err != nil {
		return nil, fmt.Errorf("序列化目标引用: %w", err)
	}
	// AUTO-56：核销与凭证销毁在**同一条语句**里完成（CTE）——不存在「已核销但
	// 凭证还在」的中间态；0 行（绑定失配/已核销/已过期）时 flipped 为空 ⇒ 不销毁。
	destroyCTE, err := destroyCredentialsForFlipped(DeleteApprovalCredentialDestroyedConsumed)
	if err != nil {
		return nil, err
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return nil, err
	}
	row, err := scanDeleteApproval(d.QueryRowContext(ctx,
		`WITH flipped AS (
		    UPDATE delete_approvals
		      SET status='consumed', consumed_at=now()
		    WHERE id=$1 AND status='executing' AND task_id=$2 AND tool_name=$3
		      AND session_id=$4 AND target_refs=$5::jsonb AND action_digest=$6
		      AND expires_at > now()
		      AND `+consumeScopeVersionPredicate+`
		      AND agent_key=$7 AND intent_id=$8 AND working_dir=$9
		    RETURNING `+deleteApprovalColumns+`
		 ), `+destroyCTE+`
		 SELECT `+deleteApprovalColumns+` FROM flipped`,
		id, bind.TaskID, bind.ToolName, bind.SessionID, string(targets), bind.Digest,
		bind.AgentKey, bind.IntentID, bind.WorkingDir))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: 凭证无效（不存在/状态不符/绑定失配/运行面身份失配/已核销/已过期/范围已变更）", ErrDeleteApprovalInvalid)
	}
	if err != nil {
		return nil, fmt.Errorf("核销审批: %w", err)
	}
	return row, nil
}

// deleteApprovalColumns 是台账读面的统一列序（SELECT 与 RETURNING 共用）。
// 含 AUTO-48 的 scope_version 与 AUTO-59 的运行面身份三列 —— 所有读面必须走这一份，
// 避免新列漏扫（列序与 scanDeleteApproval 的扫描顺序**严格一致**，缺/错序即 42703
// 或错位取值）。三列可空：存量行读回零值（"" / 0 / ""）。
const deleteApprovalColumns = `id, task_id, session_id, tool_name, target_refs, action_payload,
	       action_digest, reason, status, requested_at, expires_at,
	       approved_by, approved_at, consumed_at, result_summary, scope_version,
	       agent_key, intent_id, working_dir`

// consumeScopeVersionPredicate 是核销语句里「审批绑定的范围版本必须等于**当前**
// 任务范围版本」的条件片段（AUTO-48）。
//
// 当前版本在**核销这一条语句里**用子查询取（读 task_scope_version，任务行不存在
// ⇒ 子查询无行 ⇒ 比较结果为 NULL ⇒ 条件不成立），不在 Go 侧预读：范围若在
// 「预读」与「核销」之间变更，Go 侧比对会漏判（TOCTOU），语句内取则不会。
// 版本语义与 db.ScopeVersionOf 一致：任务存在但无版本行（范围自迁移以来从未变更）
// ⇒ 0；任务行不存在 ⇒ 读不到 ⇒ 拒绝（fail-closed，不与 0 混同）。
// ⚠️ 片段里的 $2 是核销语句的 task_id 绑定参数，调用点不得改变该序号。
const consumeScopeVersionPredicate = `scope_version = (
	         SELECT COALESCE((SELECT v.version FROM task_scope_version v WHERE v.task_id = $2), 0)
	           FROM tasks t WHERE t.id = $2)`

// deleteApprovalRowScanner 兼容 *sql.Row 与 *sql.Rows。
type deleteApprovalRowScanner interface{ Scan(dest ...any) error }

// scanDeleteApproval 按 deleteApprovalColumns 的列序扫一行。
func scanDeleteApproval(sc deleteApprovalRowScanner) (*DeleteApproval, error) {
	row := &DeleteApproval{}
	var targetRefs, payload []byte
	// AUTO-59：身份三列可空，用 Null* 中转后折成零值（结构体保持值类型，不引入指针）。
	// NULL（存量行）⇒ "" / 0 / "" ⇒ 与任何核销绑定都不相等 ⇒ 核销必失败（fail-closed）。
	var agentKey, workingDir sql.NullString
	var intentID sql.NullInt64
	if err := sc.Scan(&row.ID, &row.TaskID, &row.SessionID, &row.ToolName, &targetRefs, &payload,
		&row.ActionDigest, &row.Reason, &row.Status, &row.RequestedAt, &row.ExpiresAt,
		&row.ApprovedBy, &row.ApprovedAt, &row.ConsumedAt, &row.ResultSummary,
		&row.ScopeVersion, &agentKey, &intentID, &workingDir); err != nil {
		return nil, err
	}
	row.TargetRefs = scanStringSlice(targetRefs)
	row.ActionPayload = payload
	row.AgentKey = agentKey.String
	row.IntentID = intentID.Int64
	row.WorkingDir = workingDir.String
	return row, nil
}

// ExpireDeleteApprovals 把过期 pending 批量翻 expired，返回**本次翻面**的行
// （AUTO-46）。
//
//   - 一条 UPDATE ... RETURNING 原子完成判定与翻面：条件是 status='pending'
//     AND expires_at <= $1，非 pending 的单一律不碰，重复执行幂等（已翻面的
//     不再被选中 ⇒ 第二轮返回空集，调用方据此不会重复通知）；
//   - limit 是单轮水位（<=0 表示不限批）：子查询按 expires_at 升序取前 limit
//     条并 FOR UPDATE SKIP LOCKED——不阻塞正在批准的事务，被锁住的行下一轮
//     再扫；外层再复判一次 status/expires_at，保证子查询与更新之间状态变了也
//     不会误翻。
func (d *DB) ExpireDeleteApprovals(ctx context.Context, now time.Time, limit int) ([]*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	const updatePrefix = `UPDATE delete_approvals SET status='expired'
	  WHERE id IN (SELECT id FROM delete_approvals
	                WHERE status='pending' AND expires_at <= $1`
	const updateSuffix = `)
	    AND status='pending' AND expires_at <= $1
	  RETURNING ` + deleteApprovalColumns
	q := updatePrefix
	args := []any{now}
	if limit > 0 {
		q += ` ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED`
		args = append(args, limit)
	} else {
		q += ` FOR UPDATE`
	}
	q += updateSuffix
	// AUTO-56：批量翻面与凭证销毁同一条语句（CTE）——本次翻面的每一行都销毁凭证，
	// 未被选中的行（已翻面/未到期/被锁住）一律不碰。
	destroyCTE, err := destroyCredentialsForFlipped(DeleteApprovalCredentialDestroyedExpired)
	if err != nil {
		return nil, err
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return nil, err
	}
	full := `WITH flipped AS (` + q + `), ` + destroyCTE + `
	 SELECT ` + deleteApprovalColumns + ` FROM flipped`
	rows, err := d.QueryContext(ctx, full, args...)
	if err != nil {
		return nil, fmt.Errorf("翻面过期审批: %w", err)
	}
	defer rows.Close()
	var out []*DeleteApproval
	for rows.Next() {
		row, err := scanDeleteApproval(rows)
		if err != nil {
			return nil, fmt.Errorf("扫描翻面审批行: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读翻面结果: %w", err)
	}
	return out, nil
}

// ExpireDeleteApprovalIfDue 原子把**单条**已过期的 pending 审批翻 expired，
// 返回 true 表示「本次调用翻面成功」。幂等：已非 pending（含已被扫描器翻过
// 的 expired）一律返回 false 且不动那一行。批准路径在拿到
// ErrDeleteApprovalExpired 后调用它——只有翻面成功的一方负责通知。
func (d *DB) ExpireDeleteApprovalIfDue(ctx context.Context, id string) (bool, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return false, err
	}
	// AUTO-56：单条翻面与凭证销毁同一条语句（CTE）；未翻面（0 行）⇒ 不销毁。
	destroyCTE, err := destroyCredentialsForFlipped(DeleteApprovalCredentialDestroyedExpired)
	if err != nil {
		return false, err
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return false, err
	}
	var n int
	if err := d.QueryRowContext(ctx,
		`WITH flipped AS (
		    UPDATE delete_approvals SET status='expired'
		    WHERE id=$1 AND status='pending' AND expires_at <= now()
		    RETURNING id
		 ), `+destroyCTE+`
		 SELECT count(*) FROM flipped`, id).Scan(&n); err != nil {
		return false, fmt.Errorf("翻面过期审批: %w", err)
	}
	return n > 0, nil
}

// flipStrandedDeleteApprovals 是 AUTO-57 滞留处置的共用执行面：把 from 状态里
// **已到期**的单原子翻到 to，并**同一条语句**销毁凭证（reason 来自封闭枚举）。
//
// 口径：
//   - 只碰 status=from 且 expires_at <= now 的行；未到期的**一律不碰**
//     （executing 到期前不自动处置：没有 claimed_at 列，区分不了刚认领与已崩溃；
//     而停在 executing ⟹ 闸门从未核销 ⟹ 工具确定未被调用）；
//   - limit 是单轮水位（<=0 不限批），子查询按 expires_at 升序 + FOR UPDATE SKIP
//     LOCKED（不阻塞正在认领/核销的事务），外层再复判一次 status/expires_at；
//   - 返回**本次翻面**的行 ⇒ 调用方据此做到「只有翻面成功的那一次才通知」，
//     重复执行幂等。
func (d *DB) flipStrandedDeleteApprovals(ctx context.Context, now time.Time, limit int,
	from, to DeleteApprovalStatus, reason DeleteApprovalCredentialDestroyReason) ([]*DeleteApproval, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配")
	}
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	if !ValidDeleteApprovalTransition(string(from), string(to)) {
		return nil, fmt.Errorf("%w: %s → %s 不在状态机转移表内", ErrDeleteApprovalIllegalTransition, from, to)
	}
	destroyCTE, err := destroyCredentialsForFlipped(reason)
	if err != nil {
		return nil, err
	}
	if err := d.EnsureDeleteApprovalCredentialsSchema(); err != nil {
		return nil, err
	}
	q := `UPDATE delete_approvals SET status=$3
	  WHERE id IN (SELECT id FROM delete_approvals
	                WHERE status=$2 AND expires_at <= $1`
	args := []any{now, string(from), string(to)}
	if limit > 0 {
		q += ` ORDER BY expires_at LIMIT $4 FOR UPDATE SKIP LOCKED`
		args = append(args, limit)
	} else {
		q += ` FOR UPDATE`
	}
	q += `)
	    AND status=$2 AND expires_at <= $1
	  RETURNING ` + deleteApprovalColumns
	full := `WITH flipped AS (` + q + `), ` + destroyCTE + `
	 SELECT ` + deleteApprovalColumns + ` FROM flipped`
	rows, err := d.QueryContext(ctx, full, args...)
	if err != nil {
		return nil, fmt.Errorf("处置滞留删除审批（%s → %s）: %w", from, to, err)
	}
	defer rows.Close()
	var out []*DeleteApproval
	for rows.Next() {
		row, serr := scanDeleteApproval(rows)
		if serr != nil {
			return nil, fmt.Errorf("扫描滞留处置结果: %w", serr)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ExpireQueuedDeleteApprovals 把**已到期仍无人认领**的 queued 单原子翻 expired，
// 并与凭证销毁同语句（AUTO-57 补的 queued → expired 专用边）。
//
// 已入队却到期无人认领的单不能永远停在 queued：凭证还在、仍可被认领。翻面后
// 凭证销毁（原因 expired），调用方对**本次翻面**的行发 DELETE_EXPIRED 通知。
func (d *DB) ExpireQueuedDeleteApprovals(ctx context.Context, now time.Time, limit int) ([]*DeleteApproval, error) {
	return d.flipStrandedDeleteApprovals(ctx, now, limit,
		DeleteApprovalQueued, DeleteApprovalExpired, DeleteApprovalCredentialDestroyedExpired)
}

// FailStrandedExecutingDeleteApprovals 把**已到期仍停在 executing** 的单原子翻
// failed，并与凭证销毁同语句（AUTO-57 滞留口径）。
//
// executing 滞留 = 执行器认领后崩溃或未跑完。到期前**不处置**（无 claimed_at 列）；
// 到期后翻 failed（终态不重试）+ 凭证销毁（原因 failed）。停在 executing ⟹ 闸门
// 从未核销 ⟹ 工具确定未被调用，因此到期翻 failed 不会掩盖一次已发生的执行。
func (d *DB) FailStrandedExecutingDeleteApprovals(ctx context.Context, now time.Time, limit int) ([]*DeleteApproval, error) {
	return d.flipStrandedDeleteApprovals(ctx, now, limit,
		DeleteApprovalExecuting, DeleteApprovalFailed, DeleteApprovalCredentialDestroyedFailed)
}

// ListDeleteApprovals 按状态列出审批台账（空串=全部；非法状态报错）。
func (d *DB) ListDeleteApprovals(ctx context.Context, status string) ([]*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	if status != "" && !ValidDeleteApprovalStatus(status) {
		return nil, fmt.Errorf("非法状态过滤值 %q", status)
	}
	q := `SELECT ` + deleteApprovalColumns + ` FROM delete_approvals`
	args := []any{}
	if status != "" {
		q += ` WHERE status=$1 ORDER BY requested_at DESC LIMIT 200`
		args = append(args, status)
	} else {
		q += ` ORDER BY requested_at DESC LIMIT 200`
	}
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("查询删除审批: %w", err)
	}
	defer rows.Close()
	var out []*DeleteApproval
	for rows.Next() {
		row, err := scanDeleteApproval(rows)
		if err != nil {
			return nil, fmt.Errorf("扫描审批行: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// DeleteApprovalByID 读单条审批（AUTO-26 的 DELETE_DENIED 通知面用：deny 后
// 取 task/tool/目标构造会话镜像播报；不存在返回 nil, nil——ExceptionByID 同款）。
func (d *DB) DeleteApprovalByID(ctx context.Context, id string) (*DeleteApproval, error) {
	if err := d.ensureDeleteApprovalsSchema(); err != nil {
		return nil, err
	}
	row, err := scanDeleteApproval(d.QueryRowContext(ctx,
		`SELECT `+deleteApprovalColumns+` FROM delete_approvals WHERE id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读删除审批: %w", err)
	}
	return row, nil
}

// ensureDeleteApprovalsSchema 是访问层的幂等入口：台账本体 + scope_version 列 +
// 八值状态约束 + 运行面身份三列都要就位（读面统一列序已含这些列，缺列会在运行期报
// 42703；状态约束没扩到八值时 queued/executing/failed 会被 23514 拒）。
func (d *DB) ensureDeleteApprovalsSchema() error {
	if err := d.EnsureDeleteApprovalsSchema(); err != nil {
		return err
	}
	if err := d.EnsureDeleteApprovalScopeVersionSchema(); err != nil {
		return err
	}
	if err := d.EnsureDeleteApprovalRunIdentitySchema(); err != nil {
		return err
	}
	return d.EnsureDeleteApprovalStatesSchema()
}

// orEmptySlice 把 nil 切片折成空切片（JSONB 列落 '[]' 而非 NULL）。
func orEmptySlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// scanStringSlice 把 JSONB 数组字节流解成 []string（NULL/空 → 空切片）。
func scanStringSlice(b []byte) []string {
	out := []string{}
	if len(b) == 0 {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

// redactedMarker 是**统一**的脱敏标记（键名脱敏与值级脱敏共用同一个标记，
// 不带类型/长度/来源线索，替换后不可逆）。
const redactedMarker = "[REDACTED]"

// redactSecrets 递归走 JSON 值，把 secret 形键（键名含敏感词，大小写不
// 敏感）的值替换为 [REDACTED]；数组逐项处理；非对象/数组原样返回；解析
// 失败原样返回（payload 本应最小化，脱敏是纵深防御不是唯一防线）。
//
// AUTO-50 补**值级脱敏**：键名脱敏之外，每个字符串值本身再过一遍
// redactStringSecrets——值内嵌的秘密（命令行内联口令、URL 内嵌口令、Bearer /
// JWT、私钥块、已知凭据前缀、高熵串）一律替换成 redactedMarker。
//
// 边界（别让后来人误以为它改了什么）：
//   - 只作用于落库的**展示面** action_payload；**不碰 action_digest**（digest 由
//     闸门侧 actionpolicy.InputDigest 在**原始入参**上算，本层看不到原始入参，
//     也不改它的任何字节）；
//   - 不碰 target_refs / reason（目标引用是必须逐条展示的精确删除清单）；
//   - 不碰回放凭证（AUTO-56 封的仍是原始入参，TTL / AAD / 销毁一律不动）。
func redactSecrets(input json.RawMessage) (json.RawMessage, error) {
	if len(input) == 0 {
		return input, nil
	}
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return input, nil
	}
	out, err := json.Marshal(redactValue(v))
	if err != nil {
		return input, nil
	}
	return out, nil
}

// secretKeyMarkers 是 secret 形键的标记词（键名小写化后包含即命中——宁可
// 多脱不漏脱）。
var secretKeyMarkers = []string{
	"password", "passwd", "secret", "token", "api_key", "apikey",
	"authorization", "cookie", "private_key", "credential", "auth",
}

// redactValue 是 redactSecrets 的递归体。
func redactValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isSecretKey(k) {
				out[k] = redactedMarker
				continue
			}
			out[k] = redactValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = redactValue(item)
		}
		return out
	case string:
		// AUTO-50 值级脱敏：键名不敏感的值里也可能内嵌秘密（command 里的
		// token、URL 内嵌口令、私钥块……）。顶层裸字符串同样走这条腿。
		return redactStringSecrets(t)
	default:
		return v
	}
}

// isSecretKey 判定键名是否 secret 形。
func isSecretKey(k string) bool {
	lk := strings.ToLower(k)
	for _, m := range secretKeyMarkers {
		if strings.Contains(lk, m) {
			return true
		}
	}
	return false
}

// ── 值级脱敏（AUTO-50）─────────────────────────────────────────────────
//
// 覆盖的形状（每一条都对应一个可复现的落库/展示泄露场景）：
//  1. 私钥块       -----BEGIN … PRIVATE KEY----- … -----END … PRIVATE KEY-----
//  2. URL 内嵌口令  scheme://user:pass@host
//  3. JWT          eyJ….….…（三段 base64url）
//  4. 授权头       Bearer … / Basic …
//  5. 命令行内联    --password=xxx / --token xxx（flag 名含敏感词）
//  6. 环境变量形    TOKEN=xxx / export API_KEY=xxx（键名含敏感词）
//  7. 已知凭据前缀  ghp_ / xoxb- / AKIA / sk- / AIza / ya29. / glpat- …
//  8. 高熵串        独立 token，长度 + 字符类 + 香农熵三重判据（阈值见下）
//
// 统一标记 redactedMarker，替换后**不可逆**：不留前缀、不留后缀、不留长度，
// 也不留「截断了多少」这类线索（截断式脱敏仍泄露前缀，本卡不用）。
var (
	privateKeyBlockRe = regexp.MustCompile(`(?s)-----BEGIN [A-Za-z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Za-z0-9 ]*PRIVATE KEY-----|\z)`)
	urlCredentialRe   = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://)([^\s/:@]+):([^\s/@]+)@`)
	jwtRe             = regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{6,}`)
	bearerRe          = regexp.MustCompile(`(?i)\b(bearer|basic)([ \t]+)([A-Za-z0-9._\-+/=]{8,})`)
	flagSecretRe      = regexp.MustCompile(`(?i)(--?[A-Za-z0-9_\-]*(?:password|passwd|secret|token|api[_-]?key|apikey|authorization|cookie|private[_-]?key|credential)[A-Za-z0-9_\-]*)(\s*=\s*|[ \t]+)(?:("[^"]*")|('[^']*')|([^\s"'-][^\s"']*))`)
	envSecretRe       = regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(?:password|passwd|secret|token|api[_-]?key|apikey|authorization|cookie|private[_-]?key|credential)[A-Za-z0-9_]*)(\s*=\s*)([^\s"';&|]+)`)
	knownPrefixRe     = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}|xox[abprs]-[A-Za-z0-9\-]{10,}|A[KS]IA[0-9A-Z]{16}|(?:sk|pk)_live_[A-Za-z0-9]{16,}|sk-[A-Za-z0-9_\-]{20,}|AIza[0-9A-Za-z_\-]{20,}|ya29\.[0-9A-Za-z_\-]{20,}|glpat-[A-Za-z0-9_\-]{16,}|npm_[A-Za-z0-9]{20,}|shpat_[A-Za-z0-9]{16,}|dop_v1_[A-Za-z0-9]{20,})`)
	uuidShapeRe       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	hexOnlyRe         = regexp.MustCompile(`^[0-9a-fA-F]+$`)
)

// redactStringSecrets 对单个字符串值做值级脱敏。顺序钉死：先整块形状（私钥块 /
// URL 口令 / JWT / 授权头），再上下文形状（命令行 flag / 环境变量 / 已知前缀），
// 最后才是无上下文的高熵扫描——前面的规则会把秘密整段吃掉，后面的规则不会把
// 已经变成标记的文本再改一次（替换结果对同一规则幂等）。
func redactStringSecrets(s string) string {
	if s == "" {
		return s
	}
	out := privateKeyBlockRe.ReplaceAllString(s, redactedMarker)
	out = urlCredentialRe.ReplaceAllString(out, "${1}${2}:"+redactedMarker+"@")
	out = jwtRe.ReplaceAllString(out, redactedMarker)
	out = bearerRe.ReplaceAllString(out, "${1}${2}"+redactedMarker)
	out = flagSecretRe.ReplaceAllString(out, "${1}${2}"+redactedMarker)
	out = envSecretRe.ReplaceAllString(out, "${1}${2}"+redactedMarker)
	out = knownPrefixRe.ReplaceAllString(out, redactedMarker)
	return redactHighEntropyRuns(out)
}

// 高熵串阈值（AUTO-50）。选值理由（实测数据钉在 db/delete_approvals_test.go 的
// 正反例用例里）：
//   - 长度 ≥32：24 字符的串经验香农熵上限只有 log2(24)≈4.58，与阈值区间重叠，
//     分不开「随机串」与「长标识符」；32 起的随机 base62 实测均值 4.54。
//   - 熵 ≥4.2 bit/char：把长标识符挡在外面——实测
//     delete_approval_credentials_table_v2 3.72、
//     my-very-long-identifier-name-1234 3.98、
//     workspace-artifacts-2026-12-13-final-v2 4.12（全部 <4.2 ⇒ 不脱敏），
//     而 base64 凭据 4.61、ghp_… 5.17、sk-live-… 4.79（全部 ≥4.2 ⇒ 脱敏）。
//   - 字符类 ≥3：排除纯小写+数字、纯大写+数字这类更像编号/标识符的形态。
//   - **纯 hex 与 UUID 形状显式排除**：sha256 / git sha / UUID 是标识符不是秘密，
//     靠长度与字符类根本分不开，只能显式让路（已知边界：纯 hex 形态的秘密只被
//     上下文形状与已知前缀规则覆盖，不由高熵规则覆盖）。
//   - 已知边界（不是漏判，是刻意的取舍）：长度 24–31 的高熵串、以及紧贴 URL /
//     路径分隔符的 token 不走高熵规则——它们要么靠上下文形状（flag / 环境变量 /
//     授权头 / 已知前缀）覆盖，要么按「正常长路径与长 URL 不误伤」让路。
const (
	highEntropyMinLen       = 32
	highEntropyMinBits      = 4.2
	highEntropyMinCharClass = 3
)

// entropyRunBoundary 是**不参与**高熵扫描的边界字符：token 两侧出现它们即判定
// 该 token 是 URL / 路径 / 邮箱 / 查询串的一部分（不是独立 token），一律不脱敏。
// 这条边界就是「正常长路径、长 URL、邮箱不被误伤」的落点。
const entropyRunBoundary = "/.:@?&#\\%~"

// redactHighEntropyRuns 扫描字符串里的独立 token（[A-Za-z0-9_-+] 连续段），
// 命中高熵判据的整段替换为 redactedMarker（整段替换，不留任何前后缀）。
func redactHighEntropyRuns(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if !isEntropyRunByte(s[i]) {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && isEntropyRunByte(s[j]) {
			j++
		}
		run := s[i:j]
		if isHighEntropySecret(run, entropyBoundaryAllows(s, i-1), entropyBoundaryAllows(s, j)) {
			b.WriteString(redactedMarker)
		} else {
			b.WriteString(run)
		}
		i = j
	}
	return b.String()
}

// entropyBoundaryAllows 报告 s[idx] 处的字符是否允许作为独立 token 的边界
// （越界=串首/串尾，视为允许）。
func entropyBoundaryAllows(s string, idx int) bool {
	if idx < 0 || idx >= len(s) {
		return true
	}
	return !strings.ContainsRune(entropyRunBoundary, rune(s[idx]))
}

// isEntropyRunByte 报告 c 是否属于高熵扫描的 token 字符集。
func isEntropyRunByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case c == '_', c == '-', c == '+':
		return true
	}
	return false
}

// isHighEntropySecret 是高熵串判据（长度 + 显式排除 + 字符类 + 香农熵）。
func isHighEntropySecret(run string, okBefore, okAfter bool) bool {
	if !okBefore || !okAfter || len(run) < highEntropyMinLen {
		return false
	}
	if hexOnlyRe.MatchString(run) || uuidShapeRe.MatchString(run) {
		return false
	}
	var upper, lower, digit, symbol bool
	for i := 0; i < len(run); i++ {
		switch c := run[i]; {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		default:
			symbol = true
		}
	}
	classes := 0
	for _, on := range []bool{upper, lower, digit, symbol} {
		if on {
			classes++
		}
	}
	if classes < highEntropyMinCharClass {
		return false
	}
	return shannonBitsPerByte(run) >= highEntropyMinBits
}

// shannonBitsPerByte 算字符串的经验香农熵（bit/字符）。
func shannonBitsPerByte(s string) float64 {
	if s == "" {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var h float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		h -= p * math.Log2(p)
	}
	return h
}
