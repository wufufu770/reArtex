package server

// ---------- L-04（0.15.242）MITM 中心：按项目启停显式代理 + 实时流量 ----------
//
// POST /api/mitm/projects/{id}/start   为项目启动专属 MITM 代理（每项目一个实例，
//                                      loopback 随机端口；同项目不并存，重复调用
//                                      幂等返回现状）
// POST /api/mitm/projects/{id}/stop    停止并关闭该项目的代理（监听器+录制索引
//                                      一起收；已落流量随项目目录持久化）
// GET  /api/mitm/projects/{id}         代理现状（地址 / CA 下载地址 / 任务令牌）
// GET  /api/mitm/projects/{id}/flows   分页读本项目流量索引（host 过滤）
// GET  /api/mitm/projects/{id}/flows/stream  SSE 实时推送新流量（SetFlowObserver）
// GET  /api/mitm/projects/{id}/flow    单条流量请求/响应原文（traffic_get 同口径：
//                                      blob 内联预览+@blob 指针，完整正文走 blob）
// GET  /api/mitm/projects/{id}/blob    本项目 blob 分段下载（getTrafficBlob 同口径）
// GET  /api/mitm/projects/{id}/ca.pem  只下发公钥证书；私钥永不出 API（卡面红线）
//
// 出网治理口径（不放宽 A-01 的理由与边界）：
//   * 带任务身份的请求（代理令牌 / X-Artex-Task-Token）走既有 egress 闸：范围
//     外拒绝、判定留痕审计链——与全局代理同一套实现（SetEgressScope 注入）。
//   * 浏览器的人工流量没有任务身份 ⇒ 走本实例专属的「项目范围通道」
//     （SetScopeChannel）：目标 host 在项目委派任务的 scope 并集内才放行，且
//     与平台通道同一条 decision=channel 口径留痕；范围查不到/为空全拒
//     （fail-closed）。全局代理不装这条通道 ⇒ 「未归属默认拒绝」基线不变。
//   * 项目没有任何委派任务 ⇒ 范围恒空 ⇒ 未归属流量全部拒绝（装了 CA 也走不出去，
//     这是设计而非缺陷：先把任务委派给项目）。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

// mitmFlowBus 是项目流量的进程内 pub/sub（SSE 推送用）。与 server/broadcast.go
// 同一套模式（互斥锁+订阅集+非阻塞投递），但不复用 Broadcaster 实例——那边的
// 事件类型是 db.Activity（任务活动语义），流量元数据的形状与语义都对不上；
// 复用模式不复用类型，避免往 Activity 里塞异构载荷。
type mitmFlowBus struct {
	mu   sync.Mutex
	subs map[chan traffic.ExchangeMeta]struct{}
}

func newMitmFlowBus() *mitmFlowBus {
	return &mitmFlowBus{subs: map[chan traffic.ExchangeMeta]struct{}{}}
}

func (b *mitmFlowBus) subscribe() (<-chan traffic.ExchangeMeta, func()) {
	ch := make(chan traffic.ExchangeMeta, 64)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, ch)
			b.mu.Unlock()
			close(ch)
		})
	}
}

func (b *mitmFlowBus) publish(m traffic.ExchangeMeta) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- m:
		default:
		}
	}
}

// mitmRun 是一个运行中的项目代理：traffic 实例 + 监听地址 + 实时推送总线。
type mitmRun struct {
	projectID int64
	tr        *traffic.Traffic
	addr      string // 127.0.0.1:<port>
	startedAt time.Time
	flows     *mitmFlowBus
	tasks     []int64 // 项目委派任务：令牌签发与项目范围通道的数据源
}

// mitmProjectTasks 取项目委派过的任务号（去重升序）。范围与令牌都以此为据：
// 没有委派 = 没有范围 = 未归属流量全拒。
func mitmProjectTasks(pg *db.DB, projectID int64) ([]int64, error) {
	dels, err := pg.ListDelegations(projectID)
	if err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	out := []int64{}
	for _, d := range dels {
		if d.TaskID == nil || *d.TaskID <= 0 || seen[*d.TaskID] {
			continue
		}
		seen[*d.TaskID] = true
		out = append(out, *d.TaskID)
	}
	return out, nil
}

// mitmProjectScopeHosts 是项目范围通道的允许集：各委派任务 scope host 的并集。
// 每次判定现查（CONNECT 是人的操作频率，不值得缓存）；与既有 egressHosts 的
// 10s TTL 缓存不同——这里查不到就拒，宁可慢一点也不能放过。
func mitmProjectScopeHosts(pg *db.DB, taskIDs []int64) ([]string, error) {
	seen := map[string]bool{}
	hosts := []string{}
	for _, id := range taskIDs {
		hs, err := pg.TrafficScopeHosts(id)
		if err != nil {
			return nil, err
		}
		for _, h := range hs {
			if h == "" || seen[h] {
				continue
			}
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	return hosts, nil
}

// MitmProjectDir 返回项目代理的数据目录（流量证据/CA 证书都落在这里）。路径
// 只由项目 id 决定、与代理进程存续无关——停止后 CA 下载端点仍按它取证书。
func (m *Manager) MitmProjectDir(projectID int64) string {
	return filepath.Join(m.dir, "mitm", "project-"+strconv.FormatInt(projectID, 10))
}

// mitmStart 启动（或幂等返回）项目代理。写路径全部持 mitmMu。
func (m *Manager) mitmStart(projectID int64) (*mitmRun, error) {
	m.mitmMu.Lock()
	defer m.mitmMu.Unlock()
	if run, ok := m.mitmRuns[projectID]; ok {
		return run, nil // 同一项目不许两个代理并存（卡面约束）；重复启动 = 幂等
	}
	tasks, err := mitmProjectTasks(m.pg, projectID)
	if err != nil {
		return nil, err
	}
	// loopback 随机端口：先探一个空闲端口再交给代理（探完即关，理论上有
	// TOCTOU 窗口；真撞上时 Start 会立刻报错走下面的失败摘除路径）。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("分配代理端口失败: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	dir := m.MitmProjectDir(projectID)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	tr, err := traffic.Open(dir, addr)
	if err != nil {
		return nil, err
	}
	// 出网治理与全局代理同一套判定入口，逐实例注入：
	tr.SetEgressScope(traffic.DBEgressScope{PG: m.pg})
	tr.SetEgressPortsSource(egressAllowedPortsSource(m.pg))
	chanName := "mitm-project-" + strconv.FormatInt(projectID, 10)
	chanTasks := tasks
	tr.SetScopeChannel(chanName, func() ([]string, error) {
		return mitmProjectScopeHosts(m.pg, chanTasks)
	})
	// 任务 2.2：浏览器通道流量无任务令牌，按项目委派任务的活动轨迹回填
	// task/intent 归属；仅用于 exchanges.intent_id 与入图，不放宽出网闸。
	tr.SetExchangeAssetIngestor(traffic.DBAssetIngestor{PG: m.pg})
	tr.SetExchangeAttributor(func(ctx context.Context) (int64, int64) {
		return m.pg.ActiveIntentForTasks(ctx, chanTasks)
	})
	run := &mitmRun{projectID: projectID, tr: tr, addr: addr,
		startedAt: time.Now(), flows: newMitmFlowBus(), tasks: chanTasks}
	tr.SetFlowObserver(func(meta traffic.ExchangeMeta) { run.flows.publish(meta) })
	m.mitmRuns[projectID] = run
	go func() {
		defer serverRecover("mitm_api")()
		if err := tr.Start(); err != nil {
			log.Printf("[mitm] 项目 %d 代理退出: %v", projectID, err)
			// 意外退出也要摘注册：端口已死，留着只会让 flows/replay 打在空气上。
			m.mitmMu.Lock()
			if m.mitmRuns[projectID] == run {
				delete(m.mitmRuns, projectID)
			}
			m.mitmMu.Unlock()
			_ = tr.Close()
		}
	}()
	log.Printf("[mitm] 项目 %d 代理已启动 %s（委派任务 %d 个；范围通道 %s）",
		projectID, addr, len(chanTasks), chanName)
	return run, nil
}

var errMitmNotRunning = fmt.Errorf("项目代理未运行")

// mitmStop 停止项目代理：先关监听（StopProxy），再收录制索引（Close）。
// 已落流量随项目目录持久化——「归档」就是留在原地，重启代理是同一个库的新会话。
func (m *Manager) mitmStop(projectID int64) (*mitmRun, error) {
	m.mitmMu.Lock()
	run, ok := m.mitmRuns[projectID]
	if ok {
		delete(m.mitmRuns, projectID)
	}
	m.mitmMu.Unlock()
	if !ok {
		return nil, errMitmNotRunning
	}
	if err := run.tr.StopProxy(); err != nil {
		log.Printf("[mitm] 项目 %d 代理监听关闭异常（继续收尾索引）: %v", projectID, err)
	}
	if err := run.tr.Close(); err != nil {
		return run, err
	}
	log.Printf("[mitm] 项目 %d 代理已停止", projectID)
	return run, nil
}

// mitmRun 查询（不带锁的读快照；调用方只读字段）。
func (m *Manager) mitmGet(projectID int64) (*mitmRun, bool) {
	m.mitmMu.Lock()
	defer m.mitmMu.Unlock()
	run, ok := m.mitmRuns[projectID]
	return run, ok
}

// closeMitmRuns 进程收尾：停掉所有项目代理（Manager.Close 调用，先于 pg.Close）。
func (m *Manager) closeMitmRuns() {
	m.mitmMu.Lock()
	runs := make([]*mitmRun, 0, len(m.mitmRuns))
	for _, run := range m.mitmRuns {
		runs = append(runs, run)
	}
	m.mitmRuns = map[int64]*mitmRun{}
	m.mitmMu.Unlock()
	for _, run := range runs {
		if err := run.tr.StopProxy(); err != nil {
			log.Printf("[mitm] 项目 %d 收尾：监听关闭异常 %v", run.projectID, err)
		}
		if err := run.tr.Close(); err != nil {
			log.Printf("[mitm] 项目 %d 收尾：索引关闭异常 %v", run.projectID, err)
		}
	}
}

// ---------- HTTP 面 ----------

type mitmTaskToken struct {
	TaskID int64  `json:"task_id"`
	Token  string `json:"token"`
}

type mitmStatus struct {
	ProjectID int64           `json:"project_id"`
	ProxyAddr string          `json:"proxy_addr"`
	CAURL     string          `json:"ca_url"`
	Running   bool            `json:"running"`
	StartedAt int64           `json:"started_at"`
	Tasks     []mitmTaskToken `json:"tasks"`
}

func mitmStatusOf(run *mitmRun) *mitmStatus {
	st := &mitmStatus{ProjectID: run.projectID, ProxyAddr: run.addr,
		CAURL: fmt.Sprintf("/api/mitm/projects/%d/ca.pem", run.projectID),
		Running: true, StartedAt: run.startedAt.Unix(),
		Tasks: make([]mitmTaskToken, 0, len(run.tasks))}
	for _, id := range run.tasks {
		st.Tasks = append(st.Tasks, mitmTaskToken{TaskID: id, Token: traffic.SignEgressTaskToken(id)})
	}
	return st
}

func mitmProjectID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) mitmStartHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := mitmProjectID(r)
	if !ok {
		writeErr(w, 400, "invalid project id")
		return
	}
	p, err := s.m.pg.GetPersonalProject(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "project not found")
		return
	}
	run, err := s.m.mitmStart(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, mitmStatusOf(run))
}

func (s *Server) mitmStopHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := mitmProjectID(r)
	if !ok {
		writeErr(w, 400, "invalid project id")
		return
	}
	run, err := s.m.mitmStop(id)
	if err != nil {
		if err == errMitmNotRunning {
			writeErr(w, 404, err.Error())
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"project_id": id, "running": false,
		"stopped_at": time.Now().Unix(), "started_at": run.startedAt.Unix()})
}

func (s *Server) mitmStatusHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := mitmProjectID(r)
	if !ok {
		writeErr(w, 400, "invalid project id")
		return
	}
	if p, err := s.m.pg.GetPersonalProject(id); err != nil {
		writeErr(w, 500, err.Error())
		return
	} else if p == nil {
		writeErr(w, 404, "project not found")
		return
	}
	run, ok := s.m.mitmGet(id)
	if !ok {
		writeJSON(w, 200, map[string]any{"project_id": id, "running": false})
		return
	}
	writeJSON(w, 200, mitmStatusOf(run))
}

func (s *Server) mitmRun(w http.ResponseWriter, r *http.Request) (*mitmRun, bool) {
	id, ok := mitmProjectID(r)
	if !ok {
		writeErr(w, 400, "invalid project id")
		return nil, false
	}
	run, ok := s.m.mitmGet(id)
	if !ok {
		writeErr(w, 404, errMitmNotRunning.Error())
		return nil, false
	}
	return run, true
}

// mitmFlowsHandler 分页读本项目流量索引。行与全局流量页同形状（ExchangeMeta，
// 只有索引元数据，不含正文）；正文在详情面按条取。
func (s *Server) mitmFlowsHandler(w http.ResponseWriter, r *http.Request) {
	run, ok := s.mitmRun(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page := atoiDefault(q.Get("page"), 0)
	size := atoiDefault(q.Get("size"), 20)
	items, err := run.tr.Search(strings.TrimSpace(q.Get("host")), page, size)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "page": page, "size": size,
		"proxy_addr": run.addr, "running": true})
}

// mitmFlowDetailHandler 单条流量的请求/响应原文。口径与 /api/traffic/exchange
//（traffic_get）一致：内联正文原样返回，超限正文给预览+@blob 指针，完整正文
// 走本项目 blob 端点分段取。
func (s *Server) mitmFlowDetailHandler(w http.ResponseWriter, r *http.Request) {
	run, ok := s.mitmRun(w, r)
	if !ok {
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeErr(w, 400, "missing id")
		return
	}
	req, resp, err := run.tr.Get(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	taskID, _ := run.tr.ExchangeTaskID(id)
	writeJSON(w, 200, map[string]any{"req": req, "resp": resp, "task_id": taskID})
}

// mitmFlowBlobHandler 本项目 blob 分段下载，口径同 /api/traffic/blob。
func (s *Server) mitmFlowBlobHandler(w http.ResponseWriter, r *http.Request) {
	run, ok := s.mitmRun(w, r)
	if !ok {
		return
	}
	hash := strings.TrimSpace(r.URL.Query().Get("hash"))
	taskID, terr := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("task_id")), 10, 64)
	if hash == "" || terr != nil || taskID <= 0 {
		writeErr(w, 400, "hash 与正整数 task_id 必填")
		return
	}
	owned, oerr := run.tr.BlobOwnedByTask(hash, taskID)
	if oerr != nil {
		writeErr(w, 500, "校验 blob 归属失败")
		return
	}
	if !owned {
		writeErr(w, 403, "blob 不属于指定任务或已无引用")
		return
	}
	f, size, err := run.tr.Blob(hash)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", hash+".bin"))
	if _, err := io.Copy(w, f); err != nil {
		log.Printf("[mitm] 项目 %d blob %s 下载中断：%v", run.projectID, hash, err)
	}
}

// mitmCACertHandler 只下发公钥证书（PEM）。私钥文件（同目录 mitmproxy-ca.pem）
// 没有对应路由也永远不会有——卡面红线：CA 私钥绝不经 API 下发。证书绑定项目
// 数据目录而不是代理进程：代理停着也能取（装浏览器不需要代理在线）；项目从未
// 启动过代理（证书还没生成）时 404 是时序事实不是权限问题。
func (s *Server) mitmCACertHandler(w http.ResponseWriter, r *http.Request) {
	id, ok := mitmProjectID(r)
	if !ok {
		writeErr(w, 400, "invalid project id")
		return
	}
	b, err := os.ReadFile(filepath.Join(s.m.MitmProjectDir(id), "_ca", "mitmproxy-ca-cert.pem"))
	if err != nil {
		writeErr(w, 404, "CA 证书尚未生成（先启动一次项目代理）")
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", "attachment; filename=mitmproxy-ca-cert.pem")
	w.Write(b) //nolint:errcheck // 客户端中断的下载不值得记日志
}

// mitmFlowsStream SSE 实时推送：每落一条流量推一条 ExchangeMeta JSON。首连即
// 订阅（不回放历史——历史走 /flows 分页），15s ping 防中间层断链。
func (s *Server) mitmFlowsStream(w http.ResponseWriter, r *http.Request) {
	run, ok := s.mitmRun(w, r)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := run.flows.subscribe()
	defer unsub()
	send := func(m traffic.ExchangeMeta) {
		b, _ := json.Marshal(m)
		fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	ctx := r.Context()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-ch:
			if !ok {
				return
			}
			send(m)
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
