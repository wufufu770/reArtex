package server

import (
	"fmt"
	"log"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// 攻击链续跳派发器（D-08-W2，0.15.138）——finding confirmed 后查表→去重→
// 派意图→写血缘→Notify。**确定性派发，无 LLM，绝不执行任何动作**（卡面安全
// 要求）：本文件只建意图节点；续跳意图与其他意图一样走 claimNext 全链
//（D-03 Gate/SoD/出网/Tier 判定），不因续跳身份获得任何执行特权。
//
// 触发点（全量清单见交付报告；卡面假定路径与实况不符的两点校正）：
//  1. validate_finding 工具（agent/verifier.go）verdict=confirmed 成功路径 →
//     db.NotifyChainHop（db/chain_hops.go 的 nil 安全回调）→ 本派发器
//     OnFindingConfirmedByNode——验证态状态机的 confirmed（pending→confirmed）。
//  2. 人工分诊处理器（server.go）SetFindingStatusWithNotify 设 confirmed →
//     本派发器 OnFindingConfirmed——分诊状态机的 confirmed。
// 卡面假定的「report_finding 写路径」出生态是 pending（finding_traffic.go
// 「出生态是 pending，不是 confirmed」），candidate 不触发——不是触发点；
// 「复测升 confirmed」路径不存在（E-05 未实施，finding_retests.go 只判 fixed）。
//
// 两套 confirmed 状态机的边界：验证态（节点 state）与分诊态（findings.status）
// 平行（ValidateFinding 不改 findings.status，分诊不改节点 state）。派发器的
// confirmed 判定 = 触发点语义保证——两个入口都只在各自的 confirmed 转移发生
// 时被调用（candidate 天然不经过这两个入口）。

// ChainHopper 是 per-Manager 的确定性派发器。
type ChainHopper struct {
	m *Manager
}

// OnFindingConfirmedByNode 是 validate_finding 回调入口：按 finding 图节点
// 解析 finding 行后派发。best-effort——任何失败只记日志，不影响验证流程。
func (h *ChainHopper) OnFindingConfirmedByNode(findingNodeID int64) {
	if h == nil || h.m == nil || h.m.pg == nil || findingNodeID <= 0 {
		return
	}
	f, err := h.m.pg.ChainHopFindingByNode(findingNodeID)
	if err != nil {
		log.Printf("[chain-hop] finding 节点 #%d 读取失败（跳过）: %v", findingNodeID, err)
		return
	}
	if f == nil {
		return // findings 行不存在（历史节点/独立记录）——无类别无严重度，无可派发
	}
	h.dispatch(f)
}

// OnFindingConfirmed 是人工分诊入口（findings.id）：读 finding 行后派发。
// best-effort 同上。
func (h *ChainHopper) OnFindingConfirmed(findingID int64) {
	if h == nil || h.m == nil || h.m.pg == nil || findingID <= 0 {
		return
	}
	f, err := h.m.pg.GetFinding(findingID)
	if err != nil {
		log.Printf("[chain-hop] finding #%d 读取失败（跳过）: %v", findingID, err)
		return
	}
	if f == nil {
		return
	}
	h.dispatch(&db.ChainHopFinding{
		ID: f.ID, TaskID: derefI64(f.TaskID), NodeID: derefI64(f.NodeID),
		VulnClass: f.VulnClass, Name: f.Name, Summary: f.Summary,
		Severity: f.Severity, ImpactLevel: f.ImpactLevel, Status: f.Status,
	})
}

// derefI64 把 *int64 转成 0 基准的 int64（NULL → 0，即「无任务/无图节点」）。
func derefI64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// dispatch 查表→逐跳去重→派意图→写血缘→Notify。单条失败不阻塞其他跳（卡面⑥）。
// 派发落点按任务行直接解析探索（不依赖任务在内存运行——已确认但停着的任务的
// finding 照样派发，意图入 frontier 等恢复后可领）；Notify 只对在内存的任务
// best-effort 唤醒。
func (h *ChainHopper) dispatch(f *db.ChainHopFinding) {
	if f.TaskID <= 0 || f.NodeID <= 0 {
		return // 无任务上下文/无图节点：没有派发落点，静默跳过
	}
	pt, err := h.m.pg.GetTask(f.TaskID)
	if err != nil || pt == nil {
		log.Printf("[chain-hop] finding #%d 的任务 %d 读取失败（跳过）: %v", f.ID, f.TaskID, err)
		return
	}
	store := h.m.pg.Exploration(pt.ExplorationID)
	if store == nil {
		return
	}
	tid := fmt.Sprintf("%d", f.TaskID)

	category := chainHopCategory(f.VulnClass)
	if category == "" {
		return // 词汇表认不出 → 不派发（fail-closed，W1 登记的归一方案）
	}
	hops, err := store.ListChainHops(category)
	if err != nil {
		log.Printf("[chain-hop] task %s 类别 %q 映射读取失败（跳过）: %v", tid, category, err)
		return
	}
	if len(hops) == 0 {
		return
	}
	depth, err := store.HopDepthOf(f.NodeID)
	if err != nil {
		log.Printf("[chain-hop] task %s finding 节点 #%d 链深读取失败（跳过）: %v", tid, f.NodeID, err)
		return
	}

	dispatched := 0
	for _, hop := range hops {
		// ① 严重度闸：min_severity（种子=high，critical 自动包含）。
		if chainSeverityRank(f.Severity) < chainSeverityRank(hop.MinSeverity) {
			continue
		}
		// ③ 防环：hop_depth ≥ max_hops 停止。
		if depth >= hop.MaxHops {
			continue
		}
		// ② 去重：同一 (finding, to_kind) 只派一次。
		if dup, err := store.HopDispatched(f.NodeID, hop.ToKind); err != nil {
			log.Printf("[chain-hop] task %s finding #%d → %s 去重查询失败（跳过该跳）: %v", tid, f.NodeID, hop.ToKind, err)
			continue
		} else if dup {
			continue
		}
		// 影响层级推进：L→min(L+1,4)（卡面「层级推进」）。
		target := f.ImpactLevel + 1
		if target > 4 {
			target = 4
		}
		payload := map[string]any{
			"text":    renderHopTemplate(hop.ToTemplate, f),
			"kind":    hop.ToKind,
			"summary": fmt.Sprintf("续跳[%s→%s] %s", f.VulnClass, hop.ToKind, chainHopSubject(f)),
			// hop 标记 = 去重查询的 payload 面（与血缘边一起构成 (finding,to_kind)
			// 已派发的两半证据，见 db.HopDispatched）。
			"hop": map[string]any{
				"to_kind":       hop.ToKind,
				"from_finding":  f.ID,
				"from_category": category,
				"hop_depth":     depth + 1,
			},
			"hop_depth":           depth + 1,
			"target_impact_level": target,
			"source_finding_id":   f.ID,
		}
		// ⑤ L4（数据·资金）的续跳意图强制 Tier3 标注——执行面（D-03 Gate）据此
		// 强制人工；派发器本身不执行任何 Tier3 动作。
		if target >= 4 {
			payload["tier3_required"] = true
		}
		id, err := store.AddNodeInScope(f.TaskID, db.KindIntent, payload, chainHopPriority(f.Severity), "open", "chain-hop", nil)
		if err != nil {
			// ⑥ 单条失败不阻塞其他跳（锚点越界等确定性失败只记日志）。
			log.Printf("[chain-hop] task %s 续跳意图派发失败（finding #%d → %s）: %v", tid, f.ID, hop.ToKind, err)
			continue
		}
		// 血缘边：finding 节点 --derived_from--> 续跳意图（可审计 + 去重查询的
		// 边面）。写失败不回滚意图（⑥），但去重标记缺一半——记 error 级日志。
		if err := store.Link(f.NodeID, db.RelDerivedFrom, id); err != nil {
			log.Printf("[chain-hop] task %s 血缘边写入失败（finding 节点 #%d → 意图 #%d，该跳去重标记不完整）: %v",
				tid, f.NodeID, id, err)
		}
		dispatched++
	}
	if dispatched > 0 {
		// ⑦ 派发后唤醒（best-effort：任务不在内存=停着的任务，意图已在
		// frontier，恢复后即可领）。Notify 唤醒规划面；NotifyWorkers 广播 worker。
		if task, ok := h.m.Task(tid); ok && task != nil && task.Store != nil {
			task.Notify()
			task.NotifyWorkers()
		}
	}
}

// chainHopCategory 把 finding 的 vulnclass（模型自由文本）归一到映射表词表
// （W1 交付报告登记的归一方案落实现）。确定性：小写+去空白 → 精确词表 →
// 保守别名（认不出 → 空 = 不派发任何跳，fail-closed）。别名刻意收窄：只收
// 无歧义词（含「xss」即 xss；「sql」+「注入」同现才归 sqli——避免把命令注入/
// XXE 误归）；认不出绝不猜测。
func chainHopCategory(vulnclass string) string {
	v := strings.ToLower(strings.Join(strings.Fields(vulnclass), ""))
	switch v {
	case "sqli", "upload", "xss", "ssrf", "idor":
		return v
	}
	switch {
	case strings.Contains(v, "xss"):
		return "xss"
	case strings.Contains(v, "sql") && strings.Contains(v, "注入"):
		return "sqli"
	case strings.Contains(v, "sqlinjection") || v == "sqlinject" || strings.HasSuffix(v, "injection") && strings.Contains(v, "sql"):
		return "sqli"
	case strings.Contains(v, "ssrf") || strings.Contains(v, "请求伪造"):
		return "ssrf"
	case strings.Contains(v, "upload") || strings.Contains(v, "上传"):
		return "upload"
	}
	return ""
}

// chainSeverityRank 是续跳严重度闸的排序口径（critical > high > medium >
// low > info）——min_severity=high 时 critical 与 high 放行，medium 及以下
// 不派发（卡面①）。
func chainSeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	case "info":
		return 0
	}
	return -1 // 未知严重度不派发（fail-closed）
}

// chainHopPriority 续跳意图优先级（卡面④）：critical→90、high→70；其余
// 到不了这里（闸在外层）。
func chainHopPriority(sev string) int {
	if strings.EqualFold(strings.TrimSpace(sev), "critical") {
		return 90
	}
	return 70
}

// renderHopTemplate 渲染映射模板的占位符：{asset}=漏洞名称（通常含目标位置）、
// {param}=漏洞类别；并追加源 finding 血缘行（worker 据此用 list_findings 读
// 完整上下文）。找不到的占位符原样保留（模板可读性优先于静默擦除）。
func renderHopTemplate(tmpl string, f *db.ChainHopFinding) string {
	out := strings.ReplaceAll(tmpl, "{asset}", chainHopSubject(f))
	out = strings.ReplaceAll(out, "{param}", f.VulnClass)
	out += fmt.Sprintf("（源 finding #%d：%s）", f.ID, chainHopSubject(f))
	return out
}

// chainHopSubject 取 finding 的展示主体：名称优先（通常含目标位置），空则退
// vulnclass，再空则截断摘要首段。
func chainHopSubject(f *db.ChainHopFinding) string {
	if s := strings.TrimSpace(f.Name); s != "" {
		return s
	}
	if s := strings.TrimSpace(f.VulnClass); s != "" {
		return s
	}
	s := strings.TrimSpace(f.Summary)
	if i := strings.IndexAny(s, "\n；;。"); i > 0 {
		s = s[:i]
	}
	return truncateRunes(s, 80)
}
