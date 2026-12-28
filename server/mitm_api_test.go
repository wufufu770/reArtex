package server

// L-04（0.15.242）MITM 中心 + WebFuzz 工作台：真实路由表 + 真代理 + 真目标的两门
// HTTP 测试。验收口径：
//   * 项目代理启停（同项目幂等；未知项目 404；停止后 flows 404 / replay 409）；
//   * 未归属浏览器流量：范围内放行并录制（项目范围通道），范围外拒绝；
//   * 重放：范围内真实打到目标、状态码/响应长度如实落 replay_flows；范围外 403
//     且无发包记录；代理未运行 409；无委派任务 = 无范围 = 403；
//   * CA 只发公钥证书，私钥下载接口不存在（404）；
//   * 录制观察者（SSE 的数据源）：每落一条流量推一条元数据。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

type mitmFixture struct {
	s         *Server
	request   func(method, path, body string) *httptest.ResponseRecorder
	projectID int64
	taskID    int64
	target    *httptest.Server
}

func newMitmFixture(t *testing.T) *mitmFixture {
	t.Helper()
	// 本用例的目标跑在回环上（httptest + 项目代理都在 127.0.0.1）。出网守卫默认
	// 拒绝环回地址（SSRF 防线，与 agent 工具同一套 netguard 判据），测试显式
	// 打开这条逃生口；「默认拒绝环回」的行为由 netguard 自己的测试覆盖。
	t.Setenv("ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK", "1")
	s, _, request := trafficEvidenceServer(t)
	pg := s.m.pg

	// 项目 + 委派任务 + 范围资产（IP 127.0.0.1 —— 回环目标可真实拨号）。
	projectID, err := pg.CreatePersonalProject("MITM 测试项目", "L-04 两门测试", nil)
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.m.CreateTask("MITM 委派任务", "范围与令牌来源", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO assets(type,ip,root_domain,last_seen) VALUES ('ip','127.0.0.1','127.0.0.1',now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var assetID int64
	if err := pg.QueryRow(`SELECT id FROM assets WHERE ip='127.0.0.1' ORDER BY id DESC LIMIT 1`).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO task_scope(task_id, kind, asset_id, source, reason) VALUES ($1,'asset',$2,'manual','L-04 测试范围')`, taskID, assetID); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.CreateDelegation(&projectID, &taskID, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM replay_flows WHERE project_id=$1`, projectID)
		_, _ = pg.Exec(`DELETE FROM delegations WHERE project_id=$1`, projectID)
		_, _ = pg.Exec(`DELETE FROM task_scope WHERE task_id=$1`, taskID)
		_ = pg.DeleteTask(taskID)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, projectID)
	})

	// 真目标：回环上的固定应答。重放与浏览器路径都按 Host 判范围（127.0.0.1）。
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "webfuzz-target-ok-42")
	}))
	t.Cleanup(target.Close)

	return &mitmFixture{s: s, request: request, projectID: projectID, taskID: taskID, target: target}
}

type mitmStartResponse struct {
	ProjectID int64           `json:"project_id"`
	ProxyAddr string          `json:"proxy_addr"`
	CAURL     string          `json:"ca_url"`
	Running   bool            `json:"running"`
	Tasks     []mitmTaskToken `json:"tasks"`
}

// startProxy 走真实路由表启动项目代理，并等监听真正可连（Start 是异步绑定）。
func (f *mitmFixture) startProxy(t *testing.T) (*mitmStartResponse, func()) {
	t.Helper()
	rec := f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/start", f.projectID), "")
	if rec.Code != 200 {
		t.Fatalf("start 失败 %d: %s", rec.Code, rec.Body)
	}
	var st mitmStartResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Running || st.ProxyAddr == "" || st.CAURL == "" || len(st.Tasks) != 1 ||
		st.Tasks[0].TaskID != f.taskID || st.Tasks[0].Token == "" {
		t.Fatalf("start 响应形状异常: %+v", st)
	}
	proxyURL, err := url.Parse("http://" + st.ProxyAddr) // ProxyAddr 是 host:port，无 scheme
	if err != nil || proxyURL.Port() == "" {
		t.Fatalf("代理地址不可解析: %q", st.ProxyAddr)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if c, err := net.DialTimeout("tcp", proxyURL.Host, time.Second); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("代理监听 5s 内未就绪: %s", st.ProxyAddr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	stop := func() {
		if c := f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/stop", f.projectID), "").Code; c != 200 {
			t.Logf("停止项目代理返回 %d（可能已被用例先停）", c)
		}
	}
	t.Cleanup(stop)
	return &st, stop
}

func (f *mitmFixture) proxyClient(proxyAddr string) *http.Client {
	u, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		return nil
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}, Timeout: 15 * time.Second}
}

// waitForFlows 轮询项目流量索引直到出现 want 条指定 host 的记录（录制是异步落库）。
func waitForFlows(t *testing.T, run *mitmRun, host string, want int) []traffic.ExchangeMeta {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		items, err := run.tr.Search(host, 0, 50)
		if err == nil && len(items) >= want {
			return items
		}
		if time.Now().After(deadline) {
			t.Fatalf("flows 5s 内未出现 %d 条 host=%s 的记录", want, host)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestMitmProjectProxyLifecycleHTTP(t *testing.T) {
	f := newMitmFixture(t)

	// 校验面：未知项目 404 / 非法 id 400。
	if c := f.request(http.MethodPost, "/api/mitm/projects/999999/start", "").Code; c != 404 {
		t.Fatalf("未知项目 start 应 404: %d", c)
	}
	if c := f.request(http.MethodPost, "/api/mitm/projects/abc/start", "").Code; c != 400 {
		t.Fatalf("非法 id start 应 400: %d", c)
	}
	if c := f.request(http.MethodGet, "/api/mitm/projects/999999", "").Code; c != 404 {
		t.Fatalf("未知项目 status 应 404: %d", c)
	}

	st, _ := f.startProxy(t)
	proxyURL, err := url.Parse("http://" + st.ProxyAddr)
	if err != nil {
		t.Fatalf("代理地址不可解析: %v", err)
	}

	// 重复启动幂等：同实例同地址（卡面「同一项目不许两个代理并存」）。
	rec := f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/start", f.projectID), "")
	if rec.Code != 200 {
		t.Fatalf("重复 start 失败 %d: %s", rec.Code, rec.Body)
	}
	var st2 mitmStartResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &st2)
	if st2.ProxyAddr != st.ProxyAddr {
		t.Fatalf("重复启动应幂等返回同一实例: %q vs %q", st2.ProxyAddr, st.ProxyAddr)
	}

	// 状态端点。
	rec = f.request(http.MethodGet, fmt.Sprintf("/api/mitm/projects/%d", f.projectID), "")
	if rec.Code != 200 {
		t.Fatalf("status 失败 %d: %s", rec.Code, rec.Body)
	}

	run, ok := f.s.m.mitmGet(f.projectID)
	if !ok {
		t.Fatal("启动后注册表里应有该项目代理")
	}

	// 未归属浏览器流量（无任务身份头）：目标在项目 scope 内 → 项目范围通道放行
	// 并录制。这条模拟的就是「装 CA 后浏览器走代理访问目标」的验收路径。
	client := f.proxyClient(st.ProxyAddr)
	resp, err := client.Get(f.target.URL + "/")
	if err != nil {
		t.Fatalf("范围内未归属请求应放行: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "webfuzz-target-ok-42") {
		t.Fatalf("范围内未归属请求应真实到达目标: %d %q", resp.StatusCode, string(body))
	}
	waitForFlows(t, run, "127.0.0.1", 1)

	// 范围外：代理 403（egress 闸，未归属且不在项目范围）。既有 A-01 留痕口径：
	// 被拒的探测按 decision=deny 落一条 403 的流量记录——这正是「探测发生过」的
	// 证据，断言它存在且状态码是 403。
	resp, err = client.Get("http://evil.example/anything")
	if err != nil {
		t.Fatalf("范围外请求应被代理以 403 应答而非连接错误: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("范围外未归属请求应 403: %d", resp.StatusCode)
	}
	if items := waitForFlows(t, run, "evil.example", 1); items[0].Status != 403 {
		t.Fatalf("范围外探测应留下 403 拒绝留痕: %d", items[0].Status)
	}

	// CA 公钥证书：启动后轮询可下载（go-mitmproxy 首次启动异步生成 CA）。
	deadline := time.Now().Add(10 * time.Second)
	var caBody []byte
	for {
		rec := f.request(http.MethodGet, fmt.Sprintf("/api/mitm/projects/%d/ca.pem", f.projectID), "")
		if rec.Code == 200 {
			caBody = rec.Body.Bytes()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ca.pem 10s 内未可下载（最后一次 %d）", rec.Code)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !bytes.HasPrefix(caBody, []byte("-----BEGIN CERTIFICATE-----")) {
		t.Fatalf("ca.pem 应是公钥证书 PEM: %q", string(caBody[:min(40, len(caBody))]))
	}
	// 卡面红线：私钥下载接口不存在（认证请求直打，404 = 路由从未注册）。
	if c := f.request(http.MethodGet, fmt.Sprintf("/api/mitm/projects/%d/ca.key", f.projectID), "").Code; c != 404 {
		t.Fatalf("CA 私钥下载接口不应存在: %d", c)
	}

	// 停止：监听关、注册摘除；flows/replay 随之不可用；重复停止 404。
	if c := f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/stop", f.projectID), "").Code; c != 200 {
		t.Fatalf("stop 失败: %d", c)
	}
	if c := f.request(http.MethodGet, fmt.Sprintf("/api/mitm/projects/%d/flows", f.projectID), "").Code; c != 404 {
		t.Fatalf("停止后 flows 应 404: %d", c)
	}
	if _, ok := f.s.m.mitmGet(f.projectID); ok {
		t.Fatal("停止后注册表不应再有该项目代理")
	}
	if c := f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/stop", f.projectID), "").Code; c != 404 {
		t.Fatalf("重复 stop 应 404: %d", c)
	}
	// CA 证书绑定项目数据目录、不随代理进程消失：停止后仍可下载（装浏览器
	// 不需要代理在线），私钥路由依旧不存在。
	rec2 := f.request(http.MethodGet, fmt.Sprintf("/api/mitm/projects/%d/ca.pem", f.projectID), "")
	if rec2.Code != 200 || !strings.HasPrefix(rec2.Body.String(), "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("停止后 ca.pem 应仍可下载（200+PEM）: %d body=%q", rec2.Code, rec2.Body.String()[:min(60, rec2.Body.Len())])
	}
	if c := f.request(http.MethodGet, fmt.Sprintf("/api/mitm/projects/%d/ca.key", f.projectID), "").Code; c != 404 {
		t.Fatalf("停止后 CA 私钥下载接口仍不应存在: %d", c)
	}
	// 停止后端口不再接受连接。
	deadline = time.Now().Add(3 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", proxyURL.Host, time.Second)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatalf("停止后代理端口 %s 仍可连接（验收：停止后新请求不再被录制）", proxyURL.Host)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestWebfuzzReplayScopedEgressHTTP(t *testing.T) {
	f := newMitmFixture(t)

	// 代理未运行：409（重放永远不绕开受控出口直连）。
	body := fmt.Sprintf(`{"project_id":%d,"request":"GET / HTTP/1.1\r\nHost: %s\r\n\r\n"}`,
		f.projectID, strings.TrimPrefix(f.target.URL, "http://"))
	if rec := f.request(http.MethodPost, "/api/webfuzz/replay", body); rec.Code != 409 {
		t.Fatalf("代理未运行 replay 应 409: %d", rec.Code)
	}

	st, _ := f.startProxy(t)
	run, ok := f.s.m.mitmGet(f.projectID)
	if !ok {
		t.Fatal("启动后注册表里应有该项目代理")
	}
	_ = st.ProxyAddr // 代理监听就绪已由 startProxy 等待；此处只需注册表快照

	// 订阅流量总线（SSE 的数据源）：先订阅后发包，事件不丢。
	ch, unsub := run.flows.subscribe()
	defer unsub()

	// 校验面：缺 project_id / 缺 request / 坏请求原文。
	if rec := f.request(http.MethodPost, "/api/webfuzz/replay", `{"request":"x"}`); rec.Code != 400 {
		t.Fatalf("缺 project_id 应 400: %d", rec.Code)
	}
	if rec := f.request(http.MethodPost, "/api/webfuzz/replay", fmt.Sprintf(`{"project_id":%d,"request":""}`, f.projectID)); rec.Code != 400 {
		t.Fatalf("缺 request 应 400: %d", rec.Code)
	}
	if rec := f.request(http.MethodPost, "/api/webfuzz/replay", fmt.Sprintf(`{"project_id":%d,"request":"not-http"}`, f.projectID)); rec.Code != 400 {
		t.Fatalf("坏请求原文应 400: %d", rec.Code)
	}

	// 范围内重放：真实打到回环目标，状态码/响应长度如实落 replay_flows。
	hostPort := strings.TrimPrefix(f.target.URL, "http://")
	reqText := "GET / HTTP/1.1\r\nHost: " + hostPort + "\r\nUser-Agent: webfuzz-test\r\n\r\n"
	body = fmt.Sprintf(`{"project_id":%d,"flow_id":"","manual":true,"request":%s}`, f.projectID, mitmJSONString(reqText))
	rec := f.request(http.MethodPost, "/api/webfuzz/replay", body)
	if rec.Code != 200 {
		t.Fatalf("范围内 replay 失败 %d: %s", rec.Code, rec.Body)
	}
	var rep webfuzzReplay
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.ID <= 0 || rep.StatusCode != 200 {
		t.Fatalf("重放结果异常: %+v", rep)
	}
	if rep.RespLen != len("webfuzz-target-ok-42") {
		t.Fatalf("resp_len 应与真实响应一致: %d", rep.RespLen)
	}

	// 历史：一条记录，请求原文保真。
	rec = f.request(http.MethodGet, fmt.Sprintf("/api/webfuzz/replays?project_id=%d", f.projectID), "")
	if rec.Code != 200 {
		t.Fatalf("历史读取失败 %d: %s", rec.Code, rec.Body)
	}
	var list struct {
		Items []replayFlowRow `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Request != reqText || list.Items[0].StatusCode != 200 {
		t.Fatalf("历史不符: %d 行", len(list.Items))
	}

	// 代理侧录制：重放经 egress 闸走真代理，流量索引应出现这条（带任务归属）。
	waitForFlows(t, run, "127.0.0.1", 1)
	// 总线事件（录制观察者 → SSE 数据源）应在几秒内到达。
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("录制观察者 5s 内未推送事件（SSE 数据源断线）")
	}

	// 范围外重放：403 且无发包记录（历史仍只有一条）。
	body = fmt.Sprintf(`{"project_id":%d,"request":"GET / HTTP/1.1\r\nHost: evil.example\r\n\r\n"}`, f.projectID)
	if rec := f.request(http.MethodPost, "/api/webfuzz/replay", body); rec.Code != 403 {
		t.Fatalf("范围外 replay 应 403: %d %s", rec.Code, rec.Body)
	}
	rec = f.request(http.MethodGet, fmt.Sprintf("/api/webfuzz/replays?project_id=%d", f.projectID), "")
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Items) != 1 {
		t.Fatalf("范围外 403 不应落发包记录: %d 行", len(list.Items))
	}

	// 无委派任务 = 无范围 = 403（装了 CA 也走不出去是设计不是缺陷）。
	p3, err := f.s.m.pg.CreatePersonalProject("MITM 空范围项目", "无委派", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.s.m.pg.Exec(`DELETE FROM replay_flows WHERE project_id=$1`, p3)
		_, _ = f.s.m.pg.Exec(`DELETE FROM personal_projects WHERE id=$1`, p3)
	})
	if rec := f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/start", p3), ""); rec.Code != 200 {
		t.Fatalf("空范围项目 start 失败 %d: %s", rec.Code, rec.Body)
	}
	t.Cleanup(func() { f.request(http.MethodPost, fmt.Sprintf("/api/mitm/projects/%d/stop", p3), "") })
	body = fmt.Sprintf(`{"project_id":%d,"request":"GET / HTTP/1.1\r\nHost: %s\r\n\r\n"}`, p3, hostPort)
	if rec := f.request(http.MethodPost, "/api/webfuzz/replay", body); rec.Code != 403 {
		t.Fatalf("无委派任务 replay 应 403: %d %s", rec.Code, rec.Body)
	}
}

type replayFlowRow struct {
	ID           int64  `json:"id"`
	FlowID       string `json:"flow_id"`
	Request      string `json:"request"`
	StatusCode   int    `json:"status_code"`
	ResponseHead string `json:"response_head"`
	RespLen      int    `json:"resp_len"`
	CapturePNG   string `json:"capture_png"`
}

func mitmJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestWebfuzzCapturePNG 出证据图（playwright 可用时真渲染，不可用跳过——能力
// 探测报错是环境事实，不出空白图假装成功）。
func TestWebfuzzCapturePNG(t *testing.T) {
	f := newMitmFixture(t)
	_, _ = f.startProxy(t)

	hostPort := strings.TrimPrefix(f.target.URL, "http://")
	body := fmt.Sprintf(`{"project_id":%d,"manual":true,"request":"GET / HTTP/1.1\r\nHost: %s\r\nUser-Agent: webfuzz-cap\r\n\r\n"}`,
		f.projectID, hostPort)
	rec := f.request(http.MethodPost, "/api/webfuzz/replay", body)
	if rec.Code != 200 {
		t.Fatalf("replay 失败 %d: %s", rec.Code, rec.Body)
	}
	var rep webfuzzReplay
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)

	rec = f.request(http.MethodPost, fmt.Sprintf("/api/webfuzz/replays/%d/capture", rep.ID), "")
	if rec.Code == 503 {
		t.Skipf("playwright 渲染器不可用，跳过真渲染: %s", rec.Body)
	}
	if rec.Code != 200 {
		t.Fatalf("capture 失败 %d: %s", rec.Code, rec.Body)
	}
	var cap struct {
		CapturePNG string `json:"capture_png"`
		URL        string `json:"url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cap); err != nil {
		t.Fatal(err)
	}
	if cap.CapturePNG == "" {
		t.Fatal("capture_png 哈希为空")
	}
	// 幂等：重复出图返回同一哈希（内容寻址）。
	rec = f.request(http.MethodPost, fmt.Sprintf("/api/webfuzz/replays/%d/capture", rep.ID), "")
	if rec.Code != 200 {
		t.Fatalf("重复 capture 失败 %d", rec.Code)
	}
	var cap2 struct {
		CapturePNG string `json:"capture_png"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &cap2)
	if cap2.CapturePNG != cap.CapturePNG {
		t.Fatalf("重复出图应幂等: %q vs %q", cap2.CapturePNG, cap.CapturePNG)
	}
	// 下载：PNG magic + 历史行里可读回。
	rec = f.request(http.MethodGet, fmt.Sprintf("/api/webfuzz/replays/%d/capture.png", rep.ID), "")
	if rec.Code != 200 || !bytes.HasPrefix(rec.Body.Bytes(), []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("capture.png 下载异常: %d", rec.Code)
	}
	rec = f.request(http.MethodGet, fmt.Sprintf("/api/webfuzz/replays?project_id=%d", f.projectID), "")
	var list struct {
		Items []replayFlowRow `json:"items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Items) != 1 || list.Items[0].CapturePNG != cap.CapturePNG {
		t.Fatalf("历史行的 capture_png 未回写: %+v", list.Items)
	}
}
