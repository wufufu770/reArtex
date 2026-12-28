// Package events 实现 v2.1 统一架构优化增补 §0.6「统一事件流与反馈闭环」的
// 事件契约与派发控制面（0.15.64 批次 TI-06；0.18.511 事件流重建）。
//
// 三条铁律（§0.6 原文口径）：
//  1. 事件先落库，再异步派发——生产方只把 DomainEvent 投影为 db.DomainEventRecord
//     并经 db.EnqueueEventTx 与状态写入同事务落库（PostgreSQL outbox，单体期不
//     引入 Kafka/NATS），派发由 Dispatcher 周期轮询驱动；
//  2. 事件处理必须幂等、可重试、可观测——派发是 at-least-once：第一道幂等闸是
//     domain_event_consumers 台账，第二道闸是 handler 自身幂等；失败走指数退避
//     重试，超限入 dead（attempts/last_error/next_attempt_at 可观测）；
//  3. 用领域事件连接能力，而不是模块间互相硬编码调用——本包不 import 任何能力
//     模块，消费方通过 Dispatcher.RegisterConsumer 订阅。
//
// 与 db 层的分工：db/events.go 只做存储（消毒门 SanitizeEventPayload、jsonb
// 清洗、event_id 唯一幂等、FOR UPDATE SKIP LOCKED 认领与 60s 租约、状态迁移、
// 消费台账）。退避/dead/消费编排等策略只在本包。审计哈希链 audit_events 是
// 独立的安全判定事实源，绝不与本包事件混用。
package events

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/Autumn-27/artex/db"
)

// EventSchemaV1 是事件契约的当前版本（DomainEvent.SchemaVersion）。
const EventSchemaV1 = 1

// §0.6 事件表（产生方/消费方/作用见方案表格；常量名与事件名一一对应）。
const (
	EventTaskContextUpdated           = "task.context.updated"           // Task Runtime/Graph → Task Intelligence：刷新任务上下文快照
	EventTrafficExchangeRecorded      = "traffic.exchange.recorded"      // Traffic → BizModel、Evidence：从真实请求响应提取行为事实
	EventHypothesisProposed           = "hypothesis.proposed"            // Edge/Main Agent → Main Agent、Validation：进假设队列并评估优先级
	EventBusinessModelUpdated         = "business.model.updated"         // BizModel → Task Intelligence、Main Agent：触发上下文刷新
	EventBusinessModelDeltaDetected   = "business.model.delta_detected"  // BizModel → Main Agent、Edge：生成待验证假设
	EventEvidenceRecorded             = "evidence.recorded"              // Tools/Traffic/Validation → Hypothesis、Finding、BizModel：支持或反驳假设
	EventFindingCreated               = "finding.created"                // Finding Pipeline → Main Agent、Reporting、Knowledge
	EventFindingUpdated               = "finding.updated"                // Finding Pipeline → Main Agent、Reporting、Knowledge
	EventCapabilityExecutionCompleted = "capability.execution.completed" // Capability Runtime → Task Intelligence、Main Agent：汇总输出并决定下一步
	EventTaskGoalEvaluated            = "task.goal_evaluated"            // Goal Gate → Main Agent、Learning：统一任务收口
	EventHarnessRegressionDetected    = "harness.regression.detected"    // Eval/CRSI → SIM/CRSI：仅用于 Harness 改进诊断
)

// 本轮同事务生产接入与外部通道消费接入的事件类型（字面值定义在 db，此处别名
// 以保持单一真相源，同时满足 db 不反向依赖 events 的层边界）。
const (
	EventAssetDiscovered       = db.EventAssetDiscovered       // Enrichment/Worker → Main Agent、Edge、BizModel：更新资产上下文
	EventIntentStateChanged    = db.EventIntentStateChanged    // ExplorationStore CAS → 外部通道唤醒
	EventQuotaReserved         = db.EventQuotaReserved         // ReserveGroupQuota → 预算观测面
	EventTaskCreated           = db.EventTaskCreated           // CreateTaskWithOptions → 外部通道唤醒
	EventTaskInheritanceLinked = db.EventTaskInheritanceLinked // insertTaskRelations → email-intake 任务继承广播
	EventApprovalAskBroadcast  = db.EventApprovalAskBroadcast  // SoD ask pending 广播面 → 飞书桥/企微群
	EventExternalChannelWakeup = db.EventExternalChannelWakeup // 外部通道唤醒（best-effort）
)

// DomainEvent 是 §0.6 事件的统一 envelope。字段与 db.DomainEventRecord 一一
// 对应，0 = 无企业维度 / 未记录范围水位（与库层 NULLIF 口径一致）。
type DomainEvent struct {
	EventID       string          `json:"event_id"`
	Type          string          `json:"type"`
	SchemaVersion int             `json:"schema_version"`
	TaskID        int64           `json:"task_id"`
	CompanyID     int64           `json:"company_id"`
	ExecutionID   string          `json:"execution_id"`
	CorrelationID string          `json:"correlation_id"`
	CausationID   string          `json:"causation_id"`
	ScopeVersion  int64           `json:"scope_version"`
	Payload       json.RawMessage `json:"payload"`
	OccurredAt    time.Time       `json:"occurred_at"`
}

// ValidateEvent 校验事件 envelope：EventID/Type 必填，SchemaVersion 必须等于
// 当前契约版本，payload 必填（无载荷显式传 {}）。
func ValidateEvent(ev DomainEvent) error {
	if ev.EventID == "" {
		return errEvent("事件缺 EventID（幂等键）")
	}
	if ev.Type == "" {
		return errEvent("事件缺 Type")
	}
	if ev.SchemaVersion != EventSchemaV1 {
		return errEventf("事件 schema_version %d 不是当前契约 v%d——请升级生产方", ev.SchemaVersion, EventSchemaV1)
	}
	if len(ev.Payload) == 0 {
		return errEvent("事件 payload 为必填（无载荷请显式传 {}）")
	}
	return nil
}

type errEvent string

func (e errEvent) Error() string { return string(e) }

func errEventf(format string, args ...any) error {
	return errEvent(fmt.Sprintf(format, args...))
}

// ToRecord 把 envelope 投影为 outbox 库行，供生产方经 db.EnqueueEventTx 入队。
// SchemaVersion 为 0 补当前契约版本；payload 为空补 {}。
func ToRecord(ev DomainEvent) *db.DomainEventRecord {
	sv := ev.SchemaVersion
	if sv == 0 {
		sv = EventSchemaV1
	}
	payload := ev.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	return &db.DomainEventRecord{
		EventID:       ev.EventID,
		Type:          ev.Type,
		SchemaVersion: sv,
		TaskID:        ev.TaskID,
		CompanyID:     ev.CompanyID,
		ExecutionID:   ev.ExecutionID,
		CorrelationID: ev.CorrelationID,
		CausationID:   ev.CausationID,
		ScopeVersion:  ev.ScopeVersion,
		Payload:       payload,
		OccurredAt:    ev.OccurredAt,
	}
}

// FromRecord 把库行投影回 envelope（消费者回调收到的统一契约）。
func FromRecord(rec *db.DomainEventRecord) DomainEvent {
	if rec == nil {
		return DomainEvent{}
	}
	return DomainEvent{
		EventID:       rec.EventID,
		Type:          rec.Type,
		SchemaVersion: rec.SchemaVersion,
		TaskID:        rec.TaskID,
		CompanyID:     rec.CompanyID,
		ExecutionID:   rec.ExecutionID,
		CorrelationID: rec.CorrelationID,
		CausationID:   rec.CausationID,
		ScopeVersion:  rec.ScopeVersion,
		Payload:       rec.Payload,
		OccurredAt:    rec.OccurredAt,
	}
}
