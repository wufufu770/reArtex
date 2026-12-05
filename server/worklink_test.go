package server

// K-04（0.15.230）GET /api/worklink 的路由测试：走**真实路由表**（s.Handler()）——
// 全量注册不冲突、鉴权面内（无 token 401）、参数错误码、线上 JSON 形状逐字段
// 对齐前端页面的 TS 类型。夹具带唯一后缀并在结束时清行——同库残留纪律。

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// worklinkWire 逐字段镜像 web/src/app/(main)/worklink/page.tsx 的 TS 类型——改
// 其一必须改其二。
type worklinkWire struct {
	Nodes []struct {
		ID    string         `json:"id"`
		Kind  string         `json:"kind"`
		Label string         `json:"label"`
		Extra map[string]any `json:"extra"`
	} `json:"nodes"`
	Edges []struct {
		From string `json:"from"`
		To   string `json:"to"`
		Rel  string `json:"rel"`
	} `json:"edges"`
	Truncated bool   `json:"truncated"`
	Hint      string `json:"hint"`
	Limit     int    `json:"limit"`
}

func (w *worklinkWire) hasNode(id string) bool {
	for _, n := range w.Nodes {
		if n.ID == id {
			return true
		}
	}
	return false
}

func (w *worklinkWire) hasEdge(from, rel, to string) bool {
	for _, e := range w.Edges {
		if e.From == from && e.Rel == rel && e.To == to {
			return true
		}
	}
	return false
}

func worklinkGet(t *testing.T, s *Server, tok, query string) (int, worklinkWire) {
	t.Helper()
	rec := mcpRealDo(s.Handler(), tok, http.MethodGet, "/api/worklink"+query, "")
	var w worklinkWire
	if rec.Body.Len() > 0 && rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &w); err != nil {
			t.Fatalf("worklink 响应解析: %v — %s", err, rec.Body.String())
		}
	}
	return rec.Code, w
}

// worklinkServerFixture 与 db 包夹具同形（大厅/成员会话 → 任务 → 探索 → 发现 →
// 两个资产，其中只有一个在任务范围内）。
type worklinkServerFixture struct {
	task                          *db.Task
	inAsset, outAsset, findingID  int64
	hallID, memberID              int64
	agentKey, inDomain, outDomain string
}

func newWorklinkServerFixture(t *testing.T, pg *db.DB) *worklinkServerFixture {
	t.Helper()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	suffix = suffix[len(suffix)-9:]
	f := &worklinkServerFixture{
		agentKey:  "k04s_agent_" + suffix,
		inDomain:  "k04s-in-" + suffix + ".example.com",
		outDomain: "k04s-out-" + suffix + ".example.com",
	}
	var err error
	if f.task, err = pg.CreateTask("K-04 服务端夹具 "+suffix, "验证只读聚合", nil, 0, 0); err != nil {
		t.Fatalf("建任务: %v", err)
	}
	if f.inAsset, err = pg.Assets().UpsertSubdomain(db.UpsertSubdomainReq{Domain: f.inDomain, TaskID: f.task.ID}); err != nil {
		t.Fatalf("建范围内资产: %v", err)
	}
	if f.outAsset, err = pg.Assets().UpsertSubdomain(db.UpsertSubdomainReq{Domain: f.outDomain, TaskID: f.task.ID}); err != nil {
		t.Fatalf("建范围外资产: %v", err)
	}
	if _, err = pg.Assets().AddManualScope(f.task.ID, "subdomain", f.inDomain, "K-04 夹具范围"); err != nil {
		t.Fatalf("声明任务范围: %v", err)
	}
	if f.findingID, err = pg.AddFinding(f.task.ID, 0, "xss", "K-04 服务端夹具发现 "+suffix, "high", "摘要", "证据", "worker",
		[]int64{f.inAsset, f.outAsset}); err != nil {
		t.Fatalf("建发现: %v", err)
	}
	hall, err := pg.CreateConversation("auto", "K-04 大厅 "+suffix, nil)
	if err != nil {
		t.Fatalf("建大厅会话: %v", err)
	}
	f.hallID = hall.ID
	member, err := pg.CreateConversation(f.agentKey, "K-04 成员 "+suffix, nil)
	if err != nil {
		t.Fatalf("建成员会话: %v", err)
	}
	f.memberID = member.ID
	a, err := pg.CreateAgent(f.agentKey, "K-04 服务端夹具 agent "+suffix, "")
	if err != nil {
		t.Fatalf("建夹具 agent: %v", err)
	}
	gid, err := pg.CreateChatGroup(&db.ChatGroup{ConversationID: f.hallID, TaskID: f.task.ID, Name: "K-04 群 " + suffix})
	if err != nil {
		t.Fatalf("建任务大厅群: %v", err)
	}
	if err = pg.AddChatGroupMember(gid, a.Key, &f.memberID, "member"); err != nil {
		t.Fatalf("加群成员: %v", err)
	}
	t.Cleanup(func() {
		_ = pg.DeleteConversation(f.memberID) // 群随大厅会话级联
		_ = pg.DeleteConversation(f.hallID)
		_, _ = pg.DeleteTaskCascade(f.task.ID, false, true)
		_, _ = pg.Assets().DeleteByIDs([]int64{f.inAsset, f.outAsset})
		_ = pg.DeleteAgent(f.agentKey)
	})
	return f
}

// 鉴权面 + 参数错误码：无 token 401（路由在 requireAuth 内，404 才说明没进）；
// 坏参数 400；不存在的任务 404。
func TestWorklinkRouteAuthAndParams(t *testing.T) {
	s, _ := taskHallTestServer(t)
	h := s.Handler() // 全量注册不冲突（冲突即 panic）
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("签 token: %v", err)
	}
	if rec := mcpRealDo(h, "", http.MethodGet, "/api/worklink", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401: %d %s", rec.Code, rec.Body.String())
	}
	for _, q := range []string{
		"?task_id=abc", "?task_id=-1", "?company_id=x", "?from=not-a-date", "?to=2026-13-40",
		"?limit=abc", "?from=2026-12-07&to=2026-12-06", // to 不晚于 from
	} {
		if code, _ := worklinkGet(t, s, tok, q); code != http.StatusBadRequest {
			t.Fatalf("坏参数 %s 应 400: %d", q, code)
		}
	}
	if code, _ := worklinkGet(t, s, tok, "?task_id=999999999"); code != http.StatusNotFound {
		t.Fatalf("不存在的任务应 404: %d", code)
	}
}

// 卡面验收 1/2（接口面）：选任务 → 任务/会话节点 + produces→finding 边；范围外
// 资产不返回；超限 truncated+hint；limit 被服务端钳到 500。
func TestWorklinkRouteTaskGraph(t *testing.T) {
	s, pg := taskHallTestServer(t)
	f := newWorklinkServerFixture(t, pg)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("签 token: %v", err)
	}
	task := "task:" + strconv.FormatInt(f.task.ID, 10)
	expl := "exploration:" + strconv.FormatInt(f.task.ExplorationID, 10)
	finding := "finding:" + strconv.FormatInt(f.findingID, 10)
	hall := "session:" + strconv.FormatInt(f.hallID, 10)
	member := "session:" + strconv.FormatInt(f.memberID, 10)
	inAsset := "asset:" + strconv.FormatInt(f.inAsset, 10)
	outAsset := "asset:" + strconv.FormatInt(f.outAsset, 10)

	code, w := worklinkGet(t, s, tok, "?task_id="+strconv.FormatInt(f.task.ID, 10))
	if code != http.StatusOK {
		t.Fatalf("worklink 应 200: %d", code)
	}
	if w.Truncated || w.Hint != "" || w.Limit != db.WorklinkMaxNodes {
		t.Fatalf("小图不应截断: truncated=%v hint=%q limit=%d", w.Truncated, w.Hint, w.Limit)
	}
	for _, id := range []string{task, expl, finding, hall, member, inAsset} {
		if !w.hasNode(id) {
			t.Fatalf("图里应有节点 %s: %+v", id, w.Nodes)
		}
	}
	if w.hasNode(outAsset) {
		t.Fatal("任务范围外的资产不应出现在图中")
	}
	for _, e := range [][3]string{{hall, "derives", task}, {member, "derives", task}, {task, "owns", expl}, {task, "produces", finding}, {finding, "anchors", inAsset}} {
		if !w.hasEdge(e[0], e[1], e[2]) {
			t.Fatalf("图里应有边 %s -%s-> %s: %+v", e[0], e[1], e[2], w.Edges)
		}
	}
	for _, n := range w.Nodes {
		if !db.WorklinkKinds[n.Kind] || n.Label == "" {
			t.Fatalf("节点类型越界或标签为空: %+v", n)
		}
	}
	// extra 是钻取要用的字段（发现带 task_id/finding_id，会话带 conversation_id）。
	for _, n := range w.Nodes {
		switch n.Kind {
		case "finding":
			if n.Extra["finding_id"] == nil || n.Extra["task_id"] == nil {
				t.Fatalf("发现节点 extra 应带钻取字段: %+v", n)
			}
		case "session":
			if n.Extra["conversation_id"] == nil {
				t.Fatalf("会话节点 extra 应带 conversation_id: %+v", n)
			}
		}
	}

	// 日期粒度时间窗：当天（to 取到当天结束）——夹具发现落在窗口内。
	today := time.Now().UTC().Format(worklinkDateOnlyLayout)
	code, w = worklinkGet(t, s, tok, "?task_id="+strconv.FormatInt(f.task.ID, 10)+"&from="+today+"&to="+today)
	if code != http.StatusOK || !w.hasNode(finding) {
		t.Fatalf("日期窗口应包含当天的发现: code=%d has=%v", code, w.hasNode(finding))
	}

	// 总览（无任务）：含夹具任务；范围外资产仍不可见（平台范围 fail-closed 或仅平台自有）。
	code, w = worklinkGet(t, s, tok, "")
	if code != http.StatusOK || !w.hasNode(task) || w.hasNode(outAsset) {
		t.Fatalf("总览应含任务且不含越界资产: code=%d task=%v out=%v", code, w.hasNode(task), w.hasNode(outAsset))
	}

	// 超限：节点上限 5 → truncated + 提示。
	code, w = worklinkGet(t, s, tok, "?task_id="+strconv.FormatInt(f.task.ID, 10)+"&limit=5")
	if code != http.StatusOK || !w.Truncated || w.Hint == "" || len(w.Nodes) > 5 {
		t.Fatalf("超限应截断并提示: code=%d truncated=%v hint=%q nodes=%d", code, w.Truncated, w.Hint, len(w.Nodes))
	}
	// 上限是服务端纪律：客户端给再大也被钳到 500。
	code, w = worklinkGet(t, s, tok, "?limit=99999")
	if code != http.StatusOK || w.Limit != db.WorklinkMaxNodes {
		t.Fatalf("limit 应被钳到 %d: code=%d limit=%d", db.WorklinkMaxNodes, code, w.Limit)
	}
}
