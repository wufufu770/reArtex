package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
	actool "github.com/Autumn-27/norma/tool"
)

func (s *Server) seedFindingWorkflowTools() {
	const hostSearchDescriptionFlag = "finding_workflow_tools_v3_host_search_description"
	if value, _, _ := s.m.pg.GetSetting(hostSearchDescriptionFlag); value != "true" {
		// Only replace the original built-in text. A user-edited description is
		// authoritative and must survive upgrades.
		legacy := "查询记录代理已抓取的目标流量（必须指定 host，可再按 URL 子串或正文关键词过滤）。body_contains 会在已抓取的请求/响应头与正文中做全文搜索，支持任意子串和中文（至少 3 个字符），可用来找响应里的密码、密钥、报错、内网地址等。仅返回极轻量索引(id/method/url/status/resp_len)，不含任何响应内容。默认只返回 3 条、每页最多 10 条；结果多时用 page 翻页（page=0 起）；要看某条的请求/响应原文用 traffic_get(id)。回看已访问资源、找端点先用它，避免重复 curl 同一 URL。"
		if _, err := s.m.pg.Exec(`UPDATE tools SET description=$1,updated_at=now() WHERE key='traffic_search' AND system AND description=$2`, traffic.TrafficSearchDescription, legacy); err != nil {
			// Log and leave the flag unset so the next startup retries; do not
			// return, or a transient error here would also skip the reporter
			// migration below — the two are independent.
			log.Printf("[evidence] upgrade traffic_search description: %v", err)
		} else {
			_ = s.m.pg.SetSetting(hostSearchDescriptionFlag, "true")
		}
	}
	const flag = "finding_workflow_tools_v2_reporter"
	if value, _, _ := s.m.pg.GetSetting(flag); value == "true" {
		return
	}
	for _, key := range []string{"report_finding", "add_hint", "add_task_hint"} {
		row, err := s.m.pg.GetTool(key)
		if err != nil {
			log.Printf("[evidence] load %s: %v", key, err)
			return
		}
		if row == nil || !row.System {
			continue
		}
		var schema map[string]any
		if err := json.Unmarshal(row.Schema, &schema); err != nil {
			log.Printf("[evidence] invalid schema for %s: %v", key, err)
			return
		}
		if schema == nil {
			log.Printf("[evidence] missing object schema for %s", key)
			return
		}
		props := objectProperty(schema, "properties")
		if key == "report_finding" {
			if _, exists := props["evidence_hint_id"]; !exists {
				props["evidence_hint_id"] = map[string]any{"type": "integer", "description": "可选：本任务中对应此漏洞的 hint ID；读取该提示保存的 traffic_refs 一并绑定，无提示时省略"}
			}
		} else {
			if _, exists := props["traffic_refs"]; !exists {
				props["traffic_refs"] = agent.HintTrafficSchema()
			}
			hints := objectProperty(props, "hints")
			if _, exists := hints["type"]; !exists {
				hints["type"] = "array"
			}
			items := objectProperty(hints, "items")
			if _, ok := items["type"]; !ok {
				items["type"] = "object"
			}
			itemProps := objectProperty(items, "properties")
			for name, value := range map[string]any{"text": strParam("提示内容"), "asset_ids": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, "traffic_refs": agent.HintTrafficSchema()} {
				if _, exists := itemProps[name]; !exists {
					itemProps[name] = value
				}
			}
		}
		raw, _ := json.Marshal(schema)
		// JSONB-B2（0.18.130）：写 tools.schema 前清洗；失败跳过本次升级（非致命）。
		cleaned, cerr := db.CleanJSONB(raw)
		if cerr != nil {
			log.Printf("[evidence] upgrade %s: schema 不可写: %v", key, cerr)
			return
		}
		result, err := s.m.pg.Exec(`UPDATE tools SET schema=$2::jsonb,updated_at=now() WHERE key=$1 AND system AND schema=$3::jsonb`, key, string(cleaned), string(row.Schema))
		if err != nil {
			log.Printf("[evidence] upgrade %s: %v", key, err)
			return
		}
		n, err := result.RowsAffected()
		if err != nil {
			// RowsAffected 读失败是 DB 错误，不是并发编辑；显式上抛中止本次迁移，
			// 不写一次性 flag，留待下次启动重试。
			log.Printf("[evidence] upgrade %s: 读取 RowsAffected 失败（中止迁移）: %v", key, err)
			return
		}
		if n != 1 {
			return
		} // preserve concurrent user edits
	}
	// Upgrade only the original default binding. Customized lists and enabled
	// flags survive; the one-time flag also preserves future user unbinding.
	readers := `["worker","reporter"]`
	for _, key := range []string{"traffic_search", "traffic_get", "traffic_blob"} {
		if _, err := s.m.pg.Exec(`UPDATE tools SET agents=$2::jsonb WHERE key=$1 AND system AND (agents='["worker"]'::jsonb OR (agents @> '["worker","planner","mainagent","auto","pentest"]'::jsonb AND jsonb_array_length(agents)=5))`, key, readers); err != nil {
			return
		}
	}
	if _, err := s.m.pg.Exec(`UPDATE tools SET agents=$1::jsonb WHERE key='get_finding_traffic' AND system AND agents @> '["auto","reporter"]'::jsonb AND jsonb_array_length(agents)=2`, `["auto","reporter","worker","planner","mainagent","pentest"]`); err != nil {
		return
	}
	// Replace the previous code default only; preserve customized binding lists.
	if _, err := s.m.pg.Exec(`UPDATE tools SET agents='["reporter"]'::jsonb WHERE key='bind_finding_traffic' AND system AND agents @> '["worker","planner","mainagent","auto","pentest"]'::jsonb AND jsonb_array_length(agents)=5`); err != nil {
		return
	}
	if err := s.m.pg.AddAgentToToolBinding("reporter", []string{"bind_finding_traffic"}); err != nil {
		return
	}
	_ = s.m.pg.SetSetting(flag, "true")
}

func objectProperty(parent map[string]any, key string) map[string]any {
	value, ok := parent[key].(map[string]any)
	if !ok {
		value = map[string]any{}
		parent[key] = value
	}
	return value
}

func (s *Server) agentFindingTrafficAccess(ctx context.Context, id int64, write bool) error {
	if id <= 0 {
		return errors.New("finding_id 必须为独立漏洞记录 ID；不是探索节点 ID")
	}
	// 范围校验：原来这里只看「有没有任务上下文」，有上下文就直接放行、没上下文
	// 也照常返回 —— 等于「谁都能读任何漏洞的流量」。
	//
	// 现在改成真正的范围判定：
	//   · 没有任务上下文 → 没有授权边界 → 直接拒绝（fail-closed），并且这个检查
	//     必须排在查库之前，否则调用方可以靠「有漏洞 / 没漏洞」两种报错把别人的
	//     漏洞探出来；
	//   · 有任务上下文 → 按漏洞归属判定（findings.task_id，含直接来源任务），
	//     归属不符即拒绝。
	ri := agent.RunInfoFrom(ctx)
	if ri.TaskID <= 0 {
		return errors.New("缺少任务上下文：读写漏洞流量必须绑定到具体任务")
	}
	f, err := s.m.pg.GetFinding(id)
	if err != nil {
		return err
	}
	if f == nil {
		return fmt.Errorf("%w：finding_id=%d。证据工具使用独立漏洞记录 ID，请从 list_task_findings / get_task_node_detail 的 finding_id 字段读取；不要传 id / finding_node_id", db.ErrFindingNotFound, id)
	}
	task := s.m.ResolveTask(strconv.FormatInt(ri.TaskID, 10))
	if task == nil {
		return errors.New("任务不存在")
	}
	_, inherited, allowed := findingProvenanceInTask(task, f.TaskID)
	if !allowed {
		return errors.New("当前任务不可读取该漏洞")
	}
	if write && inherited {
		return errors.New("继承漏洞的流量证据只读，请到来源任务修改")
	}
	return nil
}

// trafficScopeGate 把「本次调用的任务上下文」翻译成「可读的 host 集合」。
//
// 流量库全局共享，而流量里装着目标的真实凭据（Cookie / Authorization）。所以读
// 流量必须先落到「这个调用者能碰哪些 host」上 —— 判定复用平台唯一的范围入口
// （db.AssetStore.ScopeFragmentFor，见 db.DB.TrafficScopeHosts），不在这里另写
// 一套范围逻辑。
type trafficScopeGate struct {
	pg *db.DB
}

// TaskID implements traffic.TaskScopeGate：把调用上下文里的任务身份交给
// traffic_blob 做 (task_id, blob_hash) 归属校验（任务 1.1）。
func (g trafficScopeGate) TaskID(ctx context.Context) (int64, error) {
	ri := agent.RunInfoFrom(ctx)
	if ri.TaskID <= 0 {
		return 0, errors.New("缺少任务上下文：读取流量必须绑定到具体任务")
	}
	return ri.TaskID, nil
}

// AllowedHosts implements traffic.ScopeGate.
func (g trafficScopeGate) AllowedHosts(ctx context.Context) ([]string, error) {
	taskID, err := g.TaskID(ctx)
	if err != nil {
		return nil, err
	}
	return g.pg.TrafficScopeHosts(taskID)
}

var _ traffic.ScopeGate = trafficScopeGate{}
var _ traffic.TaskScopeGate = trafficScopeGate{}

func (s *Server) toolBindFindingTraffic() actool.CoreTool {
	return wrTool("bind_finding_traffic", "为已登记漏洞补绑经核实的真实 HTTP 流量。finding_id 使用独立漏洞记录 ID；不要传探索节点 ID。同批引用全部成功或全部失败，重复引用不覆盖已有说明。可选 step_index 显式指定 1 基复现步骤号（不猜测、不自动推断）。补绑会使已有报告标记待更新；不要为补包重新探测或重复创建漏洞。",
		objSchema(map[string]any{
			"finding_id":   strParam("独立漏洞记录 ID，从 list_task_findings / get_task_node_detail 的 finding_id 字段读取"),
			"traffic_refs": agent.HintTrafficSchema(),
			"step_index":   map[string]any{"type": "integer", "description": "可选：1 基复现步骤号；仅按明确给出的编号映射，不猜测"},
		}, "finding_id", "traffic_refs"),
		func(ctx context.Context, raw json.RawMessage) (actool.Result, error) {
			if !s.m.pg.GetBool(settingAgentTrafficBinding, false) {
				return actool.Errorf("Agent 自动绑定流量已关闭；请在系统设置开启，或使用页面人工绑定。"), nil
			}
			var args struct {
				FindingID json.RawMessage `json:"finding_id"`
				Refs      []db.TrafficRef `json:"traffic_refs"`
				StepIndex *int            `json:"step_index"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if args.StepIndex != nil && (*args.StepIndex < 0 || *args.StepIndex > db.MaxReproSteps) {
				return actool.Errorf(fmt.Sprintf("step_index 必须在 0..%d", db.MaxReproSteps)), nil
			}
			if args.StepIndex != nil {
				for i := range args.Refs {
					if args.Refs[i].StepIndex == 0 {
						args.Refs[i].StepIndex = *args.StepIndex
					}
				}
			}
			id := parseProfileID(args.FindingID)
			if err := s.agentFindingTrafficAccess(ctx, id, true); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if len(args.Refs) == 0 {
				return actool.Errorf("补绑需要至少一条已核实的 traffic_refs；无流量无需调用此工具"), nil
			}
			list, err := s.evidenceStore().Bind(ctx, id, args.Refs)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(trafficSummary(list))
		})
}
