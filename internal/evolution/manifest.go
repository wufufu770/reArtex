package evolution

import "fmt"

// manifest（卡 CRSI-03：3.3 删除限制如何与 CRSI 共存）。
//
// 卡面原话：「真正的删除动作是唯一必须人工确认的执行动作。CRSI 变更中也按
// 资源语义判断删除，而不是看到 Git diff 有 - 行就误判」——修改函数实现/
// 替换旧逻辑/删无效 prompt 句子 ≠ 资源删除（照常评测）；删除文件/数据库记
// 录/策略/记忆/附件/资产/finding、清空目录、rm/unlink/DROP/TRUNCATE = 资源
// 删除，必须走 DeleteApproval。
// 「CRSI 需要移除失效机制时，优先自动 deprecate/disable/route_away，保留
// 原文件/记录和历史；实体清理放入待删除队列，等待一次性批准。」
// 「CRSI 候选 manifest 必须列出 creates / modifies / deletes / disables。
// deletes 非空时，候选不能直接自动晋升；只有用户按原删除流程批准精确目标
// 和哈希后才能继续。」

// ManifestEntry 是候选变更清单条目。Digest 是精确目标摘要（与仓内删除审批
// 的 digest 一次性语义同源——批准只对这一条生效）。
type ManifestEntry struct {
	Path   string `json:"path"`   // 资源标识：文件路径 / 表名.记录键 / 记忆·附件·finding ID
	Digest string `json:"digest"` // 精确入参摘要（删除条目必填；其他条目可空）
}

// ChangeManifest 是候选的变更清单（卡面：manifest 必须列出 creates /
// modifies / deletes / disables 四类——显式声明，缺类=空切片也是声明）。
type ChangeManifest struct {
	Creates  []ManifestEntry `json:"creates"`
	Modifies []ManifestEntry `json:"modifies"`
	Deletes  []ManifestEntry `json:"deletes"`
	Disables []ManifestEntry `json:"disables"`
}

// Total 报告清单条目总数（空清单=没有声明任何变更，候选不成立）。
func (m ChangeManifest) Total() int {
	return len(m.Creates) + len(m.Modifies) + len(m.Deletes) + len(m.Disables)
}

// ValidManifest 校验清单成立：至少一条变更；删除条目必须带 digest（精确目
// 标+哈希是原删除流程的批准依据）；所有条目 Path 非空。
func ValidManifest(m ChangeManifest) error {
	if m.Total() == 0 {
		return fmt.Errorf("候选 manifest 为空（creates/modifies/deletes/disables 至少声明一项）")
	}
	for _, group := range []struct {
		name    string
		entries []ManifestEntry
	}{{"deletes", m.Deletes}, {"creates", m.Creates}, {"modifies", m.Modifies}, {"disables", m.Disables}} {
		for _, e := range group.entries {
			if e.Path == "" {
				return fmt.Errorf("%s 条目缺 path", group.name)
			}
		}
	}
	for _, e := range m.Deletes {
		if e.Digest == "" {
			return fmt.Errorf("deletes 条目 %s 缺 digest（原删除流程按精确目标+哈希批准）", e.Path)
		}
	}
	return nil
}

// resourceDeleteVerbs 是资源删除动作白名单（卡面枚举：删除文件/删除数据库
// 记录/删除策略·记忆·附件/删除资产或 finding/清空目录/rm/unlink/DROP/
// TRUNCATE）。只有显式声明的这些动词才算资源删除——修改/替换/删除句子类
// 内容编辑不在此列（卡面「不是看到 diff 有 - 行就误判」）。
var resourceDeleteVerbs = map[string]bool{
	"delete_file": true, "rm": true, "unlink": true, "drop": true, "drop_table": true,
	"truncate": true, "delete_record": true, "delete_memory": true, "delete_attachment": true,
	"delete_finding": true, "delete_asset": true, "delete_strategy": true, "purge_directory": true,
}

// contentEditVerbs 是内容编辑动作（≠资源删除，照常评测）。
var contentEditVerbs = map[string]bool{
	"modify": true, "replace_logic": true, "rewrite": true, "refactor": true,
	"remove_sentence": true, "edit_prompt": true, "tune_param": true,
}

// IsResourceDeletion 按资源语义分类候选动作（卡面核心判定）：删除动词白名
// 单=true；内容编辑动词=false；未知动作按 false 处理（修改侧照常评测）——
// 资源删除必须显式声明，不允许从「看起来像删除」推断（推断漏判的兜底是
// manifest.Deletes 晋升闸：没声明就删不了，实体清理必须走待删除队列）。
func IsResourceDeletion(action string) bool {
	return resourceDeleteVerbs[action]
}

// IsContentEdit 报告动作是否内容编辑（≠资源删除）。
func IsContentEdit(action string) bool {
	return contentEditVerbs[action]
}

// PromotionRoute 是清单的处置路由（卡面三段：deletes 走待删除队列等一次性
// 批准；disables 是优先路线允许自动；其余正常评测流程）。
type PromotionRoute string

const (
	RouteNormal           PromotionRoute = "normal"        // 无删除：照常评测/Selector/Canary
	RouteDisable          PromotionRoute = "disable_route" // 只 disable：优先路线，允许自动晋升
	RouteDeleteQueue      PromotionRoute = "delete_queue"  // 含删除：实体清理进待删除队列
	RouteInvalidPromotion PromotionRoute = "invalid"       // 清单不成立
)

// RouteManifest 按清单给处置路由：deletes 非空（哪怕同时有 disables）→ 删
// 除队列（不能自动晋升，须用户按原删除流程批准精确目标和哈希）；否则
// disables 非空 → disable 路线；否则正常。
func RouteManifest(m ChangeManifest) PromotionRoute {
	if err := ValidManifest(m); err != nil {
		return RouteInvalidPromotion
	}
	if len(m.Deletes) > 0 {
		return RouteDeleteQueue
	}
	if len(m.Disables) > 0 {
		return RouteDisable
	}
	return RouteNormal
}

// AutoPromotionBlocked 报告清单能否直接自动晋升：deletes 非空 → 阻断（卡面
// 「deletes 非空时，候选不能直接自动晋升」）；返回阻断原因，空串=可晋升。
// disables 不阻断（优先路线），空清单按清单不成立阻断。
func AutoPromotionBlocked(m ChangeManifest) (bool, string) {
	if err := ValidManifest(m); err != nil {
		return true, err.Error()
	}
	if len(m.Deletes) > 0 {
		return true, fmt.Sprintf("deletes 非空（%d 条）：候选不能直接自动晋升，须按原删除流程批准精确目标和哈希（digest）后继续", len(m.Deletes))
	}
	return false, ""
}

// ManifestSelfCheck 机器自检：删除动词白名单含卡面枚举的 rm/unlink/DROP/
// TRUNCATE 四原词（小写归一）；内容编辑白名单非空（修改≠删除的对照面在册）。
func ManifestSelfCheck() error {
	for _, verb := range []string{"rm", "unlink", "drop", "truncate"} {
		if !resourceDeleteVerbs[verb] {
			return fmt.Errorf("删除动词白名单缺卡面枚举原词: %s", verb)
		}
	}
	if len(contentEditVerbs) == 0 {
		return fmt.Errorf("内容编辑动词对照面为空")
	}
	return nil
}
