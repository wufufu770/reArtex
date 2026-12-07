// Package actionpolicy 是工具效果元数据与语义删除识别的中立包（任务包
// reartex-agent-task-pack-v1 §7.2 / 卡 AUTO-22）。
//
// 放在 internal/ 中立位置：ActionGate（AUTO-23）与宿主管道接线（AUTO-24）
// 都只依赖本包，guard 侧未来消费也只依赖本包，不得反向 import agent——
// 这样新增 ActionGate 不会把 agent 与 guard 绑成循环依赖。
//
// 本包只做「语义效果识别」一件事：
//   - ToolMeta：每个工具的 action metadata（注册时由宿主装配填充）；
//   - ClassifyAction：按元数据 + 输入语义（Shell argv 链 / SQL 前导关键字 /
//     HTTP 方法）识别删除，不做 strings.Contains 一把抓；
//   - ClassifyBatch：批量逐项识别，含删除步骤的 batch 不得当普通批量。
//
// 归档/停用/解除关联不是物理删除：仅改变状态且可恢复的按 write 处理并在
// 审计留痕；不可逆丢失资源或数据的才按 delete。
package actionpolicy

import "encoding/json"

// ToolEffect 是工具注册时声明的静态效果。
type ToolEffect string

const (
	EffectRead    ToolEffect = "read"
	EffectWrite   ToolEffect = "write"
	EffectExecute ToolEffect = "execute"
	EffectDelete  ToolEffect = "delete"
)

// ToolMeta 是工具注册目录中的一条 action metadata（AUTO-24 接线时由
// agent/assembly.go 装配面填充；guard/AutoGate 只消费不生产）。
type ToolMeta struct {
	Name        string     // 工具注册名（真实注册表为准）
	Capability  string     // 归属能力组（如 file/web/db/cloud）
	Effect      ToolEffect // 静态效果；空值按 execute 保守兜底
	ScopeNeeded bool       // 是否需要 scope 授权面
	Description string     // 人类可读描述（审批 UI 用）
}

// ActionClass 是一次具体调用被识别出的语义动作类别。
type ActionClass string

const (
	ActionRead   ActionClass = "read"
	ActionWrite  ActionClass = "write"
	ActionExec   ActionClass = "execute"
	ActionDelete ActionClass = "delete"
)

// BatchItem 是批量调用中的一步（宿主从 agent BatchStep 投影，本包不
// import agent）。
type BatchItem struct {
	Meta  ToolMeta
	Input json.RawMessage
}
