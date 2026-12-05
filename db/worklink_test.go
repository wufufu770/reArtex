package db

// K-04（0.15.230）工作链接只读聚合层的测试：三段拼装形状、范围三态（任务/公司/
// 平台）、软删除任务不可见、截断与无悬空边、时间窗、纯只读。
//
// db 包测试库是每次执行派生的独立库，但同一次执行内各用例共享——夹具一律带
// 唯一后缀并在结束时清行，断言只针对本用例的具名节点（不做全表绝对计数）。

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/internal/scopepolicy"
)

type worklinkFixture struct {
	suffix                        string
	task                          *Task
	inAsset, outAsset, findingID  int64
	hallID, memberID              int64
	agentKey, inDomain, outDomain string
}

// newWorklinkFixture 造一条「大厅会话/成员会话 → 任务 → 探索 → 发现 → 资产」链：
// 发现锚在两个子域资产上，但任务范围只声明了其中一个。
func newWorklinkFixture(t *testing.T, d *DB) *worklinkFixture {
	t.Helper()
	s := strconv.FormatInt(time.Now().UnixNano(), 10)
	f := &worklinkFixture{suffix: s[len(s)-9:]}
	f.inDomain = "k04-in-" + f.suffix + ".example.com"
	f.outDomain = "k04-out-" + f.suffix + ".example.com"
	f.agentKey = "k04_agent_" + f.suffix

	var err error
	if f.task, err = d.CreateTask("K-04 工作链接 "+f.suffix, "验证只读聚合", nil, 0, 0); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	if f.inAsset, err = d.Assets().UpsertSubdomain(UpsertSubdomainReq{Domain: f.inDomain, TaskID: f.task.ID}); err != nil {
		t.Fatalf("建范围内资产: %v", err)
	}
	if f.outAsset, err = d.Assets().UpsertSubdomain(UpsertSubdomainReq{Domain: f.outDomain, TaskID: f.task.ID}); err != nil {
		t.Fatalf("建范围外资产: %v", err)
	}
	// 任务范围只声明 in：out 留作「越界节点不返回」的反例。
	if _, err := d.Assets().AddManualScope(f.task.ID, "subdomain", f.inDomain, "K-04 夹具范围"); err != nil {
		t.Fatalf("声明任务范围: %v", err)
	}
	if f.findingID, err = d.AddFinding(f.task.ID, 0, "xss", "K-04 夹具发现 "+f.suffix, "high", "摘要", "证据", "worker",
		[]int64{f.inAsset, f.outAsset}); err != nil {
		t.Fatalf("建发现: %v", err)
	}
	hall, err := d.CreateConversation("auto", "K-04 大厅 "+f.suffix, nil)
	if err != nil {
		t.Fatalf("建大厅会话: %v", err)
	}
	f.hallID = hall.ID
	member, err := d.CreateConversation(f.agentKey, "K-04 成员 "+f.suffix, nil)
	if err != nil {
		t.Fatalf("建成员会话: %v", err)
	}
	f.memberID = member.ID
	a, err := d.CreateAgent(f.agentKey, "K-04 夹具 agent "+f.suffix, "")
	if err != nil {
		t.Fatalf("建夹具 agent: %v", err)
	}
	gid, err := d.CreateChatGroup(&ChatGroup{ConversationID: f.hallID, TaskID: f.task.ID, Name: "K-04 群 " + f.suffix})
	if err != nil {
		t.Fatalf("建任务大厅群: %v", err)
	}
	if err := d.AddChatGroupMember(gid, a.Key, &f.memberID, "member"); err != nil {
		t.Fatalf("加群成员: %v", err)
	}

	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM companies WHERE nkey=$1`, "k04-company-"+f.suffix)
		_ = d.DeleteConversation(f.memberID) // 群随大厅会话级联
		_ = d.DeleteConversation(f.hallID)
		_, _ = d.DeleteTaskCascade(f.task.ID, false, true)
		_, _ = d.Assets().DeleteByIDs([]int64{f.inAsset, f.outAsset})
		_ = d.DeleteAgent(f.agentKey)
	})
	return f
}

var worklinkZero = time.Time{}

func wlIndex(g *WorklinkGraph) (map[string]*WorklinkNode, map[string]bool) {
	nodes := map[string]*WorklinkNode{}
	for _, n := range g.Nodes {
		nodes[n.ID] = n
	}
	edges := map[string]bool{}
	for _, e := range g.Edges {
		edges[e.From+"-"+e.Rel+"->"+e.To] = true
	}
	return nodes, edges
}

// worklinkAssertInvariants 钉住卡面枚举与图的基本健康：类型不越界、无悬空边、
// 节点不超上限、标签非空。
func worklinkAssertInvariants(t *testing.T, g *WorklinkGraph) {
	t.Helper()
	if len(g.Nodes) > g.Limit {
		t.Fatalf("节点数 %d 超过上限 %d", len(g.Nodes), g.Limit)
	}
	nodes, _ := wlIndex(g)
	for id, n := range nodes {
		if n.ID != id || !WorklinkKinds[n.Kind] {
			t.Fatalf("节点类型越界或 id 不一致: %+v", n)
		}
		if strings.TrimSpace(n.Label) == "" {
			t.Fatalf("节点标签为空: %+v", n)
		}
	}
	for _, e := range g.Edges {
		if !WorklinkRels[e.Rel] {
			t.Fatalf("边类型越界: %+v", e)
		}
		if nodes[e.From] == nil || nodes[e.To] == nil {
			t.Fatalf("悬空边（端点不在图里）: %+v", e)
		}
	}
}

func wlCountKind(g *WorklinkGraph, kind string) int {
	n := 0
	for _, x := range g.Nodes {
		if x.Kind == kind {
			n++
		}
	}
	return n
}

// 卡面验收 1（数据面）：选一个任务 → 任务节点、其会话节点、produces → finding 边。
func TestWorklinkGraphTaskShape(t *testing.T) {
	d := openTestDB(t)
	f := newWorklinkFixture(t, d)
	g, err := d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatalf("聚合: %v", err)
	}
	worklinkAssertInvariants(t, g)
	nodes, edges := wlIndex(g)

	task := worklinkID(WorklinkKindTask, f.task.ID)
	expl := worklinkID(WorklinkKindExploration, f.task.ExplorationID)
	finding := worklinkID(WorklinkKindFinding, f.findingID)
	inAsset := worklinkID(WorklinkKindAsset, f.inAsset)
	outAsset := worklinkID(WorklinkKindAsset, f.outAsset)

	for _, id := range []string{task, expl, finding, inAsset,
		worklinkID(WorklinkKindSession, f.hallID), worklinkID(WorklinkKindSession, f.memberID)} {
		if nodes[id] == nil {
			t.Fatalf("图里应有节点 %s: %v", id, g.Nodes)
		}
	}
	// 范围外资产不返回、不以脱敏节点占位。
	if nodes[outAsset] != nil {
		t.Fatalf("任务范围外的资产不应出现在图中: %+v", nodes[outAsset])
	}
	want := []string{
		"session:" + strconv.FormatInt(f.hallID, 10) + "-derives->" + task,
		"session:" + strconv.FormatInt(f.memberID, 10) + "-derives->" + task,
		task + "-owns->" + expl,
		task + "-produces->" + finding,
		finding + "-anchors->" + inAsset,
	}
	for _, e := range want {
		if !edges[e] {
			t.Fatalf("图里应有边 %s: %v", e, g.Edges)
		}
	}
	if g.Truncated || g.Hint != "" || g.Limit != 500 || len(g.Nodes) != 6 || len(g.Edges) != 5 {
		t.Fatalf("小图不应截断且形状应恰为 6 节点 5 边: truncated=%v hint=%q limit=%d nodes=%d edges=%d",
			g.Truncated, g.Hint, g.Limit, len(g.Nodes), len(g.Edges))
	}
	if role := nodes[worklinkID(WorklinkKindSession, f.hallID)].Extra["role"]; role != "hall" {
		t.Fatalf("大厅会话角色不符: %v", role)
	}
}

// 卡面「节点可见性复用现有范围规则（任务范围、公司范围）」：范围三态逐态断言。
func TestWorklinkGraphScopeStates(t *testing.T) {
	d := openTestDB(t)
	f := newWorklinkFixture(t, d)
	inAsset := worklinkID(WorklinkKindAsset, f.inAsset)
	outAsset := worklinkID(WorklinkKindAsset, f.outAsset)

	// ① 任务范围：只有任务声明范围内的资产可见。
	g, err := d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := wlIndex(g)
	if nodes[inAsset] == nil || nodes[outAsset] != nil {
		t.Fatalf("任务范围态不符: in=%v out=%v", nodes[inAsset] != nil, nodes[outAsset] != nil)
	}

	// ② 公司范围（无任务、显式 company）：公司名下资产可见，与任务范围无关。
	var companyID int64
	if err := d.QueryRow(`INSERT INTO companies(name, nkey) VALUES ($1,$2) RETURNING id`,
		"K-04 公司 "+f.suffix, "k04-company-"+f.suffix).Scan(&companyID); err != nil {
		t.Fatalf("建公司: %v", err)
	}
	if _, err := d.Exec(`UPDATE assets SET company_id=$1, company_source='explicit' WHERE id=$2`, companyID, f.outAsset); err != nil {
		t.Fatalf("挂公司: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`UPDATE assets SET company_id=NULL WHERE id=$1`, f.outAsset) })
	g, err = d.WorklinkGraph(0, companyID, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	worklinkAssertInvariants(t, g)
	nodes, _ = wlIndex(g)
	if nodes[outAsset] == nil {
		t.Fatal("公司范围态应包含公司名下资产")
	}
	if nodes[inAsset] != nil {
		t.Fatal("公司范围态不应包含公司之外的资产")
	}

	// ③ 平台范围（无任务无公司）：绝不「全部」——由 scopepolicy 的平台模式决定。
	old := scopepolicy.Policy.PlatformScopeMode
	t.Cleanup(func() { scopepolicy.Policy.PlatformScopeMode = old })
	if _, err := d.Exec(`UPDATE assets SET company_id=NULL, origin='platform' WHERE id=$1`, f.outAsset); err != nil {
		t.Fatal(err)
	}
	scopepolicy.Policy.PlatformScopeMode = scopepolicy.ScopePlatformOwned
	g, err = d.WorklinkGraph(0, 0, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ = wlIndex(g)
	if nodes[outAsset] == nil || nodes[inAsset] != nil {
		t.Fatal("平台范围态应只含平台自有资产（origin=platform）")
	}
	scopepolicy.Policy.PlatformScopeMode = scopepolicy.ScopeEmpty
	g, err = d.WorklinkGraph(0, 0, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	worklinkAssertInvariants(t, g)
	if n := wlCountKind(g, WorklinkKindAsset); n != 0 {
		t.Fatalf("fail-closed 平台模式下不应有任何资产节点: %d", n)
	}
	if wlCountKind(g, WorklinkKindFinding) == 0 || wlCountKind(g, WorklinkKindTask) == 0 {
		t.Fatal("平台模式下任务与发现仍应可见（范围规则只约束资产）")
	}
}

// 卡面验收 2 后半：无权限任务的节点不出现在图中——软删除任务直接取回 404 语义，
// 总览里也不出现。
func TestWorklinkGraphDeletedTaskInvisible(t *testing.T) {
	d := openTestDB(t)
	f := newWorklinkFixture(t, d)
	if _, err := d.Exec(`UPDATE tasks SET deleted_at=now() WHERE id=$1`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 500); !errors.Is(err, ErrWorklinkTaskNotFound) {
		t.Fatalf("软删除任务应回 ErrWorklinkTaskNotFound，实际: %v", err)
	}
	g, err := d.WorklinkGraph(0, 0, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := wlIndex(g)
	for _, id := range []string{
		worklinkID(WorklinkKindTask, f.task.ID),
		worklinkID(WorklinkKindFinding, f.findingID),
		worklinkID(WorklinkKindSession, f.hallID),
		worklinkID(WorklinkKindExploration, f.task.ExplorationID),
	} {
		if nodes[id] != nil {
			t.Fatalf("软删除任务的节点 %s 不应出现在总览里", id)
		}
	}
}

// 卡面验收 2 前半：节点数超上限 → truncated=true + 缩小范围提示，且不留悬空边。
func TestWorklinkGraphTruncated(t *testing.T) {
	d := openTestDB(t)
	f := newWorklinkFixture(t, d)
	for i := 0; i < 12; i++ {
		if _, err := d.AddFinding(f.task.ID, 0, "sqli", "K-04 截断发现 "+strconv.Itoa(i), "low", "摘要", "证据", "worker", nil); err != nil {
			t.Fatal(err)
		}
	}
	g, err := d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 10)
	if err != nil {
		t.Fatal(err)
	}
	worklinkAssertInvariants(t, g)
	if !g.Truncated {
		t.Fatal("节点超上限应置 truncated")
	}
	if !strings.Contains(g.Hint, "截断") || !strings.Contains(g.Hint, "缩小") {
		t.Fatalf("截断应带缩小范围提示: %q", g.Hint)
	}
	// 上限放宽到 500：13 条发现全部可见且不截断（截断只来自上限，不是数据问题）。
	g2, err := d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	worklinkAssertInvariants(t, g2)
	if g2.Truncated || wlCountKind(g2, WorklinkKindFinding) != 13 {
		t.Fatalf("上限 500 时 13 条发现应全部可见且不截断: truncated=%v findings=%d", g2.Truncated, wlCountKind(g2, WorklinkKindFinding))
	}

	// 预算要用满才截断：0 资产的任务不该把一半预算空着就报截断（真实栈上抓到的
	// 缺陷——520 条发现、0 资产的任务曾只返回 251 个节点就 truncated）。
	bare, err := d.CreateTask("K-04 无资产截断 "+f.suffix, "验证预算用满", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.DeleteTaskCascade(bare.ID, false, true) })
	for i := 0; i < 520; i++ {
		if _, err := d.AddFinding(bare.ID, 0, "info", "K-04 无资产发现 "+strconv.Itoa(i), "low", "摘要", "证据", "worker", nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, lim := range []int{10, 500} {
		gb, err := d.WorklinkGraph(bare.ID, 0, worklinkZero, worklinkZero, lim)
		if err != nil {
			t.Fatal(err)
		}
		worklinkAssertInvariants(t, gb)
		if !gb.Truncated || len(gb.Nodes) != lim {
			t.Fatalf("上限 %d 时应恰好用满预算再截断: truncated=%v nodes=%d", lim, gb.Truncated, len(gb.Nodes))
		}
	}
}

// 单任务视图里 from/to 过滤发现（长任务按时间切片）；总览里 from/to 过滤任务。
func TestWorklinkGraphTimeWindow(t *testing.T) {
	d := openTestDB(t)
	f := newWorklinkFixture(t, d)
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)

	// 任务视图：from 在未来 → 没有发现，但任务/探索/会话骨架仍在。
	g, err := d.WorklinkGraph(f.task.ID, 0, future, worklinkZero, 500)
	if err != nil {
		t.Fatal(err)
	}
	worklinkAssertInvariants(t, g)
	if wlCountKind(g, WorklinkKindFinding) != 0 || wlCountKind(g, WorklinkKindTask) != 1 || wlCountKind(g, WorklinkKindSession) != 2 {
		t.Fatalf("未来窗口应无发现但骨架仍在: %+v", g.Nodes)
	}
	// to 在过去 → 空图（非截断），且 JSON 里是 [] 不是 null。
	g, err = d.WorklinkGraph(0, 0, worklinkZero, past, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) != 0 || g.Truncated || g.Nodes == nil || g.Edges == nil {
		t.Fatalf("过去之前不应有任务: %+v", g)
	}
	raw, _ := json.Marshal(g)
	if !strings.Contains(string(raw), `"nodes":[]`) || !strings.Contains(string(raw), `"edges":[]`) {
		t.Fatalf("空图应序列化为空数组: %s", raw)
	}
	// 覆盖现在的窗口：总览含夹具任务。
	g, err = d.WorklinkGraph(0, 0, past, future, 500)
	if err != nil {
		t.Fatal(err)
	}
	worklinkAssertInvariants(t, g)
	nodes, _ := wlIndex(g)
	if nodes[worklinkID(WorklinkKindTask, f.task.ID)] == nil {
		t.Fatal("覆盖当前时间的窗口应包含夹具任务")
	}
	// limit 钳制：≤0 与超上限都取 WorklinkMaxNodes。
	g, err = d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 0)
	if err != nil || g.Limit != WorklinkMaxNodes {
		t.Fatalf("limit≤0 应取上限: err=%v limit=%d", err, g.Limit)
	}
	g, err = d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, WorklinkMaxNodes*3)
	if err != nil || g.Limit != WorklinkMaxNodes {
		t.Fatalf("limit 超上限应被钳制: err=%v limit=%d", err, g.Limit)
	}
}

// 卡面验收 3：纯只读——取图前后各事实表行数不变。
func TestWorklinkGraphReadOnly(t *testing.T) {
	d := openTestDB(t)
	f := newWorklinkFixture(t, d)
	tables := []string{"tasks", "findings", "assets", "explorations", "conversations", "chat_groups", "chat_group_members", "task_scope", "audit_events"}
	count := func() map[string]int64 {
		out := map[string]int64{}
		for _, tb := range tables {
			var n int64
			if err := d.QueryRow(`SELECT count(*) FROM ` + tb).Scan(&n); err != nil {
				t.Fatalf("计数 %s: %v", tb, err)
			}
			out[tb] = n
		}
		return out
	}
	before := count()
	for _, call := range []func() (*WorklinkGraph, error){
		func() (*WorklinkGraph, error) { return d.WorklinkGraph(f.task.ID, 0, worklinkZero, worklinkZero, 500) },
		func() (*WorklinkGraph, error) { return d.WorklinkGraph(0, 0, worklinkZero, worklinkZero, 500) },
		func() (*WorklinkGraph, error) {
			return d.WorklinkGraph(f.task.ID, 0, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 50)
		},
		func() (*WorklinkGraph, error) { return d.WorklinkGraph(999999999, 0, worklinkZero, worklinkZero, 500) },
	} {
		if _, err := call(); err != nil && !errors.Is(err, ErrWorklinkTaskNotFound) {
			t.Fatalf("聚合: %v", err)
		}
	}
	after := count()
	for _, tb := range tables {
		if before[tb] != after[tb] {
			t.Fatalf("取图不应写任何事实表：%s 前 %d 后 %d", tb, before[tb], after[tb])
		}
	}
}
