package db

// K-04（0.15.230）工作链接浏览器（work-link explorer）的只读聚合层。
//
// 纪律（卡面口径）：
//   - 全部复用现成表，**不新建事实表、不写任何事实表**——本文件只有 SELECT
//     （任务 db/tasks.go、探索图 db/exploration.go、发现 db/findings.go、资产
//     db/assets.go、会话 db/conversation.go）；
//   - 节点类型限 session|task|exploration|finding|asset，边类型限
//     owns|produces|anchors|derives——枚举外的类型在构造处即不可能出现；
//   - **节点可见性复用各实体的现有范围规则，不新造一套授权**：
//       · 任务：未软删除（与 ListTasks/GetTask 同口径；软删除任务的范围 CTE
//         天然为空集——fail-closed）；
//       · 资产：ScopeFragmentFor（全平台唯一的 scope 判定入口）——范围三态与
//         ListBizGraphScoped 逐字一致：taskID>0=任务范围；无任务但给了
//         companyID=公司范围；两者皆无=平台范围（绝不是「全部」）；
//       · 会话/探索/发现：经由其所属任务进入（会话 = 任务大厅两表里与该任务
//         绑定的大厅会话与成员会话——仓内唯一结构化的会话↔任务事实；
//         spawn_task 只记任务→任务的 parent_ref，不构成会话关联）。
//     越界的节点不返回、不以脱敏节点占位；
//   - 节点数上限（防前端卡死）：超限截断并置 Truncated + 缩小范围提示；截断后
//     不留悬空边（两端都在图里才连边）。
//
// 边的语义（三段拼装）：
//
//	session --derives--> task --owns--> exploration
//	                        \--produces--> finding --anchors--> asset

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// WorklinkMaxNodes 是一次返回的节点上限（卡面：如 500）。
const WorklinkMaxNodes = 500

// WorklinkMaxEdges 是一次返回的边上限（节点有界，边也不该无界——一个发现锚在
// 几十个资产上时，边数仍受此封顶）。
const WorklinkMaxEdges = 2000

// ErrWorklinkTaskNotFound：按 task_id 取图但该任务不存在或已软删除。调用方
// 应回 404——与 GetTask 对软删除任务的行为一致，不回空图冒充「没有数据」。
var ErrWorklinkTaskNotFound = errors.New("任务不存在或已删除")

// WorklinkNode 是图上的一个节点。
type WorklinkNode struct {
	ID    string         `json:"id"`   // 类型前缀 + 原 id，如 task:123
	Kind  string         `json:"kind"` // session | task | exploration | finding | asset
	Label string         `json:"label"`
	Extra map[string]any `json:"extra,omitempty"`
}

// WorklinkEdge 是图上的一条边。
type WorklinkEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Rel  string `json:"rel"` // owns | produces | anchors | derives
}

// WorklinkGraph 是一次聚合查询的结果。
type WorklinkGraph struct {
	Nodes     []*WorklinkNode `json:"nodes"`
	Edges     []*WorklinkEdge `json:"edges"`
	Truncated bool            `json:"truncated"`
	// Hint 是截断时的缩小范围提示（卡面：「超限返回截断标志与缩小范围提示」）。
	Hint string `json:"hint,omitempty"`
	// Limit 是本次生效的节点上限。
	Limit int `json:"limit"`
}

// 节点类型与边类型（卡面枚举）。
const (
	WorklinkKindSession     = "session"
	WorklinkKindTask        = "task"
	WorklinkKindExploration = "exploration"
	WorklinkKindFinding     = "finding"
	WorklinkKindAsset       = "asset"

	WorklinkRelOwns     = "owns"     // task → exploration
	WorklinkRelProduces = "produces" // task → finding
	WorklinkRelAnchors  = "anchors"  // finding → asset
	WorklinkRelDerives  = "derives"  // session → task
)

// WorklinkKinds / WorklinkRels 是卡面枚举的集合形态（接口与测试据此校验）。
var (
	WorklinkKinds = map[string]bool{
		WorklinkKindSession: true, WorklinkKindTask: true, WorklinkKindExploration: true,
		WorklinkKindFinding: true, WorklinkKindAsset: true,
	}
	WorklinkRels = map[string]bool{
		WorklinkRelOwns: true, WorklinkRelProduces: true, WorklinkRelAnchors: true, WorklinkRelDerives: true,
	}
)

func worklinkID(kind string, id int64) string { return kind + ":" + strconv.FormatInt(id, 10) }

// worklinkLabel 取首个非空标题并截到 max 个 rune（图上标签不能是一段描述）。
func worklinkLabel(max int, cands ...string) string {
	for _, c := range cands {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		r := []rune(c)
		if len(r) > max {
			return string(r[:max]) + "…"
		}
		return c
	}
	return ""
}

// worklinkAnchorJoin 把「发现 → asset_ids 元素 → 范围内资产」的连接写成可复用
// 片段：资产预留的计数与后面的取数必须同口径。资产子查询里只有 assets 一张
// 表，范围谓词里的裸 `id` 不产生歧义；非数字/超长元素在转 bigint **之前**被
// 滤掉（子查询里先过滤再 JOIN）——一行坏数据不该让整张图 500。
// 占位符 %s 处填范围谓词（fragment.Predicate）。
const worklinkAnchorJoin = `
JOIN LATERAL (
  SELECT y.aid::bigint AS asset_id
  FROM jsonb_array_elements_text(f.asset_ids) AS y(aid)
  WHERE y.aid ~ '^[0-9]{1,18}$'
) x ON TRUE
JOIN (SELECT id FROM assets WHERE %s) a ON a.id = x.asset_id`

// worklinkBuilder 在节点预算内登记节点与边：超出预算或段内份额的节点不进图并
// 置截断；两端都在图里才连边；边去重。
type worklinkBuilder struct {
	g     *WorklinkGraph
	seen  map[string]bool
	edges map[string]bool
}

func newWorklinkBuilder(limit int) *worklinkBuilder {
	return &worklinkBuilder{
		g:     &WorklinkGraph{Nodes: []*WorklinkNode{}, Edges: []*WorklinkEdge{}, Limit: limit},
		seen:  map[string]bool{},
		edges: map[string]bool{},
	}
}

func (b *worklinkBuilder) remaining() int { return b.g.Limit - len(b.g.Nodes) }

// segCap 返回某一段本次最多取几个节点：不超过该段自己的份额，也不超过剩余预算。
func (b *worklinkBuilder) segCap(share int) int {
	n := share
	if n > b.remaining() {
		n = b.remaining()
	}
	if n < 0 {
		n = 0
	}
	return n
}

// add 登记一个节点。已在图里的节点原样返回 true（会话可能既是大厅又是成员）；
// 预算用尽返回 false 并置截断。
func (b *worklinkBuilder) add(n *WorklinkNode) bool {
	if b.seen[n.ID] {
		return true
	}
	if b.remaining() <= 0 {
		b.g.Truncated = true
		return false
	}
	b.seen[n.ID] = true
	b.g.Nodes = append(b.g.Nodes, n)
	return true
}

// addEdge 在两端都在图里时连一条边（去重；超过边上限置截断）。
func (b *worklinkBuilder) addEdge(from, to, rel string) {
	if !b.seen[from] || !b.seen[to] {
		return // 截断后不留悬空边
	}
	key := from + "|" + rel + "|" + to
	if b.edges[key] {
		return
	}
	if len(b.g.Edges) >= WorklinkMaxEdges {
		b.g.Truncated = true
		return
	}
	b.edges[key] = true
	b.g.Edges = append(b.g.Edges, &WorklinkEdge{From: from, To: to, Rel: rel})
}

// setHint 在截断时给出缩小范围提示。
func (b *worklinkBuilder) setHint(scopeIsTask bool) {
	if !b.g.Truncated {
		return
	}
	if scopeIsTask {
		b.g.Hint = fmt.Sprintf("节点数超过上限 %d，结果已截断——请用时间范围（from/to）缩小窗口", b.g.Limit)
		return
	}
	b.g.Hint = fmt.Sprintf("节点数超过上限 %d，结果已截断——请选择具体任务或缩小时间范围", b.g.Limit)
}

// ph 往参数表尾部追加一个实参，回它的占位符（$n）。范围 fragment 的实参排在
// 最前（$1..$k），其余参数一律经此追加——不手写占位符编号。
func ph(args *[]any, v any) string {
	*args = append(*args, v)
	return "$" + strconv.Itoa(len(*args))
}

// worklinkAssetFragment 给出本次调用的资产范围片段（三态，口径与
// ListBizGraphScoped 逐字一致：不回退全局）。
func (d *DB) worklinkAssetFragment(taskID, companyID int64) (ScopeFragment, error) {
	if taskID > 0 {
		return d.Assets().ScopeFragmentFor(taskID)
	}
	if companyID > 0 {
		// company_id 本身就是授权上下文（页面级公司视图）。
		return ScopeFragment{
			CTE:       `target AS (SELECT id FROM assets WHERE company_id=$1)`,
			Args:      []any{companyID},
			Predicate: "id IN (SELECT id FROM target)",
		}, nil
	}
	return d.Assets().ScopeFragmentFor(0)
}

// worklinkMissingTable 判定是否「表不存在」（42P01）。
func worklinkMissingTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// WorklinkGraph 聚合出工作链接图。只读。
//
//   - taskID>0：该任务（及其大厅/成员会话、探索、发现、范围内的锚定资产）；
//     from/to 此时过滤**发现**（按 created_at），让长任务能按时间切片；
//     任务不存在或已软删除 → ErrWorklinkTaskNotFound。
//   - taskID<=0：时间窗内的未删除任务（from/to 过滤**任务**）及各自的下游。
//   - to 是开区间上界（零值=不设上界）；from 零值=不设下界。
//   - limit ≤0 或 >WorklinkMaxNodes 一律取 WorklinkMaxNodes。
//
// 预算分法：骨架（任务/探索/会话）先进图；发现与资产**按实际数据分剩余预算**
// ——先数候选发现锚定的范围内不同资产作为资产预留（至多占剩余一半），其余给
// 发现。机械对半分会让「0 资产、520 条发现」的任务只拿到一半预算就报截断。
func (d *DB) WorklinkGraph(taskID, companyID int64, from, to time.Time, limit int) (*WorklinkGraph, error) {
	if limit <= 0 || limit > WorklinkMaxNodes {
		limit = WorklinkMaxNodes
	}
	b := newWorklinkBuilder(limit)
	scopeIsTask := taskID > 0

	// window 给候选发现追加时间窗（只在单任务视图生效：总览的窗口已经作用在任务上）。
	window := func(args *[]any, col string) string {
		q := ""
		if scopeIsTask {
			if !from.IsZero() {
				q += ` AND ` + col + `>=` + ph(args, from)
			}
			if !to.IsZero() {
				q += ` AND ` + col + `<` + ph(args, to)
			}
		}
		return q
	}

	// ── ① 任务 ─────────────────────────────────────────────────────────────
	taskShare := limit / 5
	if scopeIsTask {
		taskShare = 1
	}
	type taskRef struct{ id, explorationID int64 }
	var tasks []taskRef
	{
		args := []any{}
		q := `SELECT t.id, COALESCE(NULLIF(t.name,''), t.description), COALESCE(t.status,''),
       COALESCE(t.company_id,0), t.exploration_id, t.created_at
FROM tasks t WHERE t.deleted_at IS NULL`
		if scopeIsTask {
			q += ` AND t.id=` + ph(&args, taskID)
		} else {
			if !from.IsZero() {
				q += ` AND t.created_at>=` + ph(&args, from)
			}
			if !to.IsZero() {
				q += ` AND t.created_at<` + ph(&args, to)
			}
		}
		seg := b.segCap(taskShare)
		q += ` ORDER BY t.id DESC LIMIT ` + ph(&args, seg+1)
		rows, err := d.Query(q, args...)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			n++
			if n > seg { // 多读的一行 = 这一段超份额
				b.g.Truncated = true
				break
			}
			var (
				t           taskRef
				title, stat string
				company     int64
				created     time.Time
			)
			if err := rows.Scan(&t.id, &title, &stat, &company, &t.explorationID, &created); err != nil {
				rows.Close()
				return nil, err
			}
			if !b.add(&WorklinkNode{
				ID: worklinkID(WorklinkKindTask, t.id), Kind: WorklinkKindTask,
				Label: worklinkLabel(40, title, fmt.Sprintf("任务 #%d", t.id)),
				Extra: map[string]any{
					"task_id": t.id, "status": stat, "company_id": company,
					"created_at": created.UTC().Format(time.RFC3339),
				},
			}) {
				break
			}
			tasks = append(tasks, t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	if scopeIsTask && len(tasks) == 0 {
		return nil, ErrWorklinkTaskNotFound
	}
	if len(tasks) == 0 {
		return b.g, nil // 时间窗内没有任务：空图（非截断）
	}
	taskIDs := make([]int64, 0, len(tasks))
	explorationIDs := make([]int64, 0, len(tasks))
	taskOfExploration := map[int64]int64{}
	for _, t := range tasks {
		taskIDs = append(taskIDs, t.id)
		explorationIDs = append(explorationIDs, t.explorationID)
		taskOfExploration[t.explorationID] = t.id
	}

	// ── ② 探索（任务 1:1 拥有）──────────────────────────────────────────
	{
		share := limit / 5
		if scopeIsTask {
			share = 1
		}
		args := []any{}
		p := ph(&args, explorationIDs)
		seg := b.segCap(share)
		rows, err := d.Query(`SELECT e.id, COALESCE(e.description,''), COALESCE(e.goal,''), COALESCE(e.status,'')
FROM explorations e WHERE e.id = ANY(`+p+`) ORDER BY e.id LIMIT `+ph(&args, seg+1), args...)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			n++
			if n > seg {
				b.g.Truncated = true
				break
			}
			var id int64
			var desc, goal, stat string
			if err := rows.Scan(&id, &desc, &goal, &stat); err != nil {
				rows.Close()
				return nil, err
			}
			owner := taskOfExploration[id]
			// 探索的 description 是建任务时从任务描述拷来的——拿它当标签会和任务节点
			// 同名（真实栈上目检到）。标签固定「探索 #id」，描述/目标进详情字段。
			if !b.add(&WorklinkNode{
				ID: worklinkID(WorklinkKindExploration, id), Kind: WorklinkKindExploration,
				Label: fmt.Sprintf("探索 #%d", id),
				Extra: map[string]any{
					"exploration_id": id, "task_id": owner,
					"description": worklinkLabel(120, desc), "goal": worklinkLabel(120, goal), "status": stat,
				},
			}) {
				break
			}
			b.addEdge(worklinkID(WorklinkKindTask, owner), worklinkID(WorklinkKindExploration, id), WorklinkRelOwns)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	// ── ③ 会话（任务大厅：大厅会话 + 成员会话）────────────────────────────
	{
		share := limit / 10 // 大厅、成员两段各自的份额
		sessionRows := func(q string, args []any, role string) error {
			seg := b.segCap(share)
			rows, err := d.Query(q+` LIMIT `+ph(&args, seg+1), args...)
			if err != nil {
				if worklinkMissingTable(err) {
					return nil // 任务大厅表尚未建（惰性 DDL）= 没有会话节点，不当失败
				}
				return err
			}
			defer rows.Close()
			n := 0
			for rows.Next() {
				n++
				if n > seg {
					b.g.Truncated = true
					break
				}
				var id, task int64
				var title, agent string
				if err := rows.Scan(&id, &title, &agent, &task); err != nil {
					return err
				}
				if !b.add(&WorklinkNode{
					ID: worklinkID(WorklinkKindSession, id), Kind: WorklinkKindSession,
					Label: worklinkLabel(40, title, fmt.Sprintf("会话 #%d", id)),
					Extra: map[string]any{
						"conversation_id": id, "task_id": task, "agent_key": agent, "role": role,
					},
				}) {
					break
				}
				b.addEdge(worklinkID(WorklinkKindSession, id), worklinkID(WorklinkKindTask, task), WorklinkRelDerives)
			}
			return rows.Err()
		}
		// 大厅会话（人在这里布置任务——「会话派生任务」）。
		args := []any{}
		p := ph(&args, taskIDs)
		if err := sessionRows(`SELECT c.id, COALESCE(c.title,''), c.agent_key, g.task_id
FROM chat_groups g JOIN conversations c ON c.id=g.conversation_id
WHERE g.task_id = ANY(`+p+`) ORDER BY c.id`, args, "hall"); err != nil {
			return nil, err
		}
		// 成员会话（各成员 agent 的独立会话，共享该任务的探索图）。
		args = []any{}
		p = ph(&args, taskIDs)
		if err := sessionRows(`SELECT c.id, COALESCE(c.title,''), c.agent_key, g.task_id
FROM chat_group_members m
JOIN chat_groups g ON g.id=m.group_id
JOIN conversations c ON c.id=m.conversation_id
WHERE g.task_id = ANY(`+p+`) AND m.conversation_id IS NOT NULL
ORDER BY c.id`, args, "member"); err != nil {
			return nil, err
		}
	}

	// ── ④ 资产预留：数候选发现锚定的范围内不同资产（上限），据此给发现定额 ──
	fragment, err := d.worklinkAssetFragment(taskID, companyID)
	if err != nil {
		return nil, err
	}
	assetReserve := 0
	{
		args := append([]any{}, fragment.Args...)
		p := ph(&args, taskIDs)
		q := `WITH ` + fragment.CTE + `
SELECT count(DISTINCT a.id) FROM findings f` + fmt.Sprintf(worklinkAnchorJoin, fragment.Predicate) + `
WHERE f.task_id = ANY(` + p + `)` + window(&args, "f.created_at")
		var n int64
		if err := d.QueryRow(q, args...).Scan(&n); err != nil {
			return nil, err
		}
		assetReserve = int(n)
		if half := b.remaining() / 2; assetReserve > half {
			assetReserve = half // 资产至多预留一半：发现永远拿得到另一半
		}
	}

	// ── ⑤ 发现（剩余预算减去资产预留，全给发现）──────────────────────────
	type findingRef struct {
		id     int64
		taskID int64
	}
	var findings []findingRef
	{
		share := b.remaining() - assetReserve
		args := []any{}
		q := `SELECT f.id, f.task_id, COALESCE(NULLIF(f.name,''), NULLIF(f.vulnclass,''), ''),
       COALESCE(f.vulnclass,''), COALESCE(f.severity,''), COALESCE(f.status,'pending')
FROM findings f WHERE f.task_id = ANY(` + ph(&args, taskIDs) + `)` + window(&args, "f.created_at")
		seg := b.segCap(share)
		q += ` ORDER BY f.id DESC LIMIT ` + ph(&args, seg+1)
		rows, err := d.Query(q, args...)
		if err != nil {
			return nil, err
		}
		n := 0
		for rows.Next() {
			n++
			if n > seg {
				b.g.Truncated = true
				break
			}
			var (
				f       findingRef
				title   string
				vc, sev string
				st      string
			)
			if err := rows.Scan(&f.id, &f.taskID, &title, &vc, &sev, &st); err != nil {
				rows.Close()
				return nil, err
			}
			if !b.add(&WorklinkNode{
				ID: worklinkID(WorklinkKindFinding, f.id), Kind: WorklinkKindFinding,
				Label: worklinkLabel(48, title, fmt.Sprintf("发现 #%d", f.id)),
				Extra: map[string]any{
					"finding_id": f.id, "task_id": f.taskID, "vulnclass": vc,
					"severity": sev, "status": st,
				},
			}) {
				break
			}
			findings = append(findings, f)
			b.addEdge(worklinkID(WorklinkKindTask, f.taskID), worklinkID(WorklinkKindFinding, f.id), WorklinkRelProduces)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	// ── ⑥ 资产（图里已有的发现锚定 + 范围内才可见）────────────────────────
	if len(findings) > 0 && b.remaining() > 0 {
		findingIDs := make([]int64, 0, len(findings))
		for _, f := range findings {
			findingIDs = append(findingIDs, f.id)
		}
		args := append([]any{}, fragment.Args...)
		pf := ph(&args, findingIDs)
		rows, err := d.Query(`WITH `+fragment.CTE+`
SELECT f.id, a.id, z.type, COALESCE(z.domain,''), COALESCE(z.ip,''), COALESCE(z.url,''), COALESCE(z.company_id,0)
FROM findings f`+fmt.Sprintf(worklinkAnchorJoin, fragment.Predicate)+`
JOIN assets z ON z.id = a.id
WHERE f.id = ANY(`+pf+`)
ORDER BY a.id, f.id LIMIT `+ph(&args, WorklinkMaxEdges+1), args...)
		if err != nil {
			return nil, err
		}
		seenAsset := map[int64]bool{}
		pairs := 0
		for rows.Next() {
			var fid, aid, company int64
			var typ, domain, ip, url string
			if err := rows.Scan(&fid, &aid, &typ, &domain, &ip, &url, &company); err != nil {
				rows.Close()
				return nil, err
			}
			pairs++
			if pairs > WorklinkMaxEdges {
				b.g.Truncated = true
				break
			}
			if !seenAsset[aid] {
				if !b.add(&WorklinkNode{
					ID: worklinkID(WorklinkKindAsset, aid), Kind: WorklinkKindAsset,
					Label: worklinkLabel(48, domain, ip, url, fmt.Sprintf("资产 #%d", aid)),
					Extra: map[string]any{"asset_id": aid, "type": typ, "company_id": company},
				}) {
					break // 节点预算用尽：剩余锚定对不再展开
				}
				seenAsset[aid] = true
			}
			b.addEdge(worklinkID(WorklinkKindFinding, fid), worklinkID(WorklinkKindAsset, aid), WorklinkRelAnchors)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}

	b.setHint(scopeIsTask)
	return b.g, nil
}
