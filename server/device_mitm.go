package server

// ARCH-2.3：设备 HTTP 流量并入同一 MITM 中心（任务令牌注入转发端）。
//
// Android 的全局 HTTP 代理（settings put global http_proxy）只接受 host:port，
// 无法携带 Proxy-Authorization；若直接连项目 MITM 代理，流量会落在「未归属
// 项目范围通道」（egress_task_id=0），与「带 task 归属」的验收口径有缺口。
// 本转发端只监听 127.0.0.1（由 adb reverse 映射到设备 127.0.0.1:<port>），
// 唯一拨号目标是同一项目 MITM 代理（mitmRun.addr），从不直连目标站：
//   - 出网前剥离设备自带的 Proxy-Authorization / X-Artex-Task-Token，
//     再以 Proxy-Authorization: Basic base64(签名任务令牌:) 注入；
//   - 因而不放宽任何出网闸/范围判定，反而比项目范围通道更严（单任务范围）；
//   - 项目 MITM 代理按 egress_task_id 录制 exchanges，设备流量进入同一 traffic
//     索引并带 task 归属；device_captures.task_id 同时作为归属桥。
//   - HTTPS CONNECT 同样先向项目 MITM 代理发带令牌的 CONNECT，成功后再双向转发，
//     不解密、不触碰 TLS（CA 信任仍在设备侧，未装 CA 即 TLS 失败 = fail-closed）。

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/device"
	"github.com/Autumn-27/artex/traffic"
)

var (
	errDeviceMitmBadRequest = errors.New("设备 MITM 代理入参不合法")
	errDeviceMitmNotRunning = errors.New("项目 MITM 代理未运行")
	errDeviceMitmNotBound   = errors.New("设备未挂载 MITM 代理")
	errDeviceMitmScope      = errors.New("设备 MITM 代理任务/范围判定未通过（fail-closed）")
	errDeviceMitmCaptureID  = errors.New("生成 MITM 归属桥 captureID 失败")
)

const (
	deviceProxyMaxHeaderLines = 256
	deviceProxyMaxHeaderBytes = 256 << 10
	deviceProxyHeaderTimeout  = 30 * time.Second
)

var deviceProxyErrAddr = errors.New("设备代理唯一出口必须是回环项目 MITM 代理")

// deviceProxyForwarder 是单设备、单任务的受控代理转发端。
type deviceProxyForwarder struct {
	deviceID  string
	projectID int64
	taskID    int64
	addr      string // 本转发端监听地址 127.0.0.1:<port>（设备侧通过 adb reverse 触达）
	mitmAddr  string // 同一项目 MITM 代理地址 127.0.0.1:<port>（唯一拨号目标）
	auth      string // "Basic " + base64("t<taskID>.<hmac>:")
	ln        net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

var deviceProxies = struct {
	mu   sync.Mutex
	byID map[string]*deviceProxyForwarder // key = manager pointer + deviceID
}{byID: map[string]*deviceProxyForwarder{}}

func deviceProxyKey(m *Manager, deviceID string) string {
	return fmt.Sprintf("%p:%s", m, deviceID)
}

// deviceProxyOf 查设备当前绑定的受控转发端。
func (m *Manager) deviceProxyOf(deviceID string) (*deviceProxyForwarder, bool) {
	deviceProxies.mu.Lock()
	defer deviceProxies.mu.Unlock()
	f, ok := deviceProxies.byID[deviceProxyKey(m, deviceID)]
	return f, ok
}

// deviceProxyAttach 启动（或替换）设备的受控转发端，返回设备侧应指向的回环地址。
func (m *Manager) deviceProxyAttach(deviceID string, projectID, taskID int64, mitmAddr, token string) (string, error) {
	if !validLoopbackAddr(mitmAddr) || token == "" || deviceID == "" || taskID <= 0 || projectID <= 0 {
		return "", deviceProxyErrAddr
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("设备代理转发端监听失败: %w", err)
	}
	f := &deviceProxyForwarder{
		deviceID:  deviceID,
		projectID: projectID,
		taskID:    taskID,
		addr:      ln.Addr().String(),
		mitmAddr:  mitmAddr,
		auth:      "Basic " + base64.StdEncoding.EncodeToString([]byte(token+":")),
		ln:        ln,
		conns:     map[net.Conn]struct{}{},
	}
	key := deviceProxyKey(m, deviceID)
	deviceProxies.mu.Lock()
	old := deviceProxies.byID[key]
	deviceProxies.byID[key] = f
	deviceProxies.mu.Unlock()
	if old != nil {
		old.close()
	}
	go f.serve()
	return f.addr, nil
}

// deviceProxyDetach 关闭并摘除设备的受控转发端（幂等）。
func (m *Manager) deviceProxyDetach(deviceID string) {
	key := deviceProxyKey(m, deviceID)
	deviceProxies.mu.Lock()
	f := deviceProxies.byID[key]
	delete(deviceProxies.byID, key)
	deviceProxies.mu.Unlock()
	if f != nil {
		f.close()
	}
}

func validLoopbackAddr(addr string) bool {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || (host != "127.0.0.1" && host != "localhost") {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

func (f *deviceProxyForwarder) close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	conns := make([]net.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	_ = f.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (f *deviceProxyForwarder) track(c net.Conn) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false
	}
	f.conns[c] = struct{}{}
	return true
}

func (f *deviceProxyForwarder) untrack(c net.Conn) {
	f.mu.Lock()
	delete(f.conns, c)
	f.mu.Unlock()
	_ = c.Close()
}

func (f *deviceProxyForwarder) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		if !f.track(c) {
			_ = c.Close()
			return
		}
		go func(conn net.Conn) {
		defer serverRecover("device_mitm")()
			defer f.untrack(conn)
			f.handleClient(conn)
		}(c)
	}
}

// readHead 读请求行与头行（有界且带超时），返回首行与去身份后的头行。
func readProxyHead(r *bufio.Reader) (string, []string, error) {
	_, _ = r.Peek(1) // 触发首次读，保证超时设置生效
	reqLine, err := r.ReadString('\n')
	if err != nil {
		return "", nil, err
	}
	if len(reqLine) > 16<<10 {
		return "", nil, errors.New("代理请求行过长")
	}
	var headers []string
	total := len(reqLine)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", nil, err
		}
		total += len(line)
		if total > deviceProxyMaxHeaderBytes || len(headers) > deviceProxyMaxHeaderLines {
			return "", nil, errors.New("代理请求头超限")
		}
		if line == "\r\n" || line == "\n" {
			break
		}
		lower := strings.ToLower(line)
		// 剥离设备自带的全部出网身份头（与 webfuzz API / traffic.stripEgressIdentity
		// 同口径），防令牌或意图伪造绕过 chosenTask 的范围判定与归属。
		if strings.HasPrefix(lower, "proxy-authorization:") ||
			strings.HasPrefix(lower, "x-artex-task-token:") ||
			strings.HasPrefix(lower, "x-artex-intent-id:") {
			continue
		}
		headers = append(headers, strings.TrimRight(line, "\r\n"))
	}
	return strings.TrimRight(reqLine, "\r\n"), headers, nil
}

func (f *deviceProxyForwarder) handleClient(client net.Conn) {
	reader := bufio.NewReader(client)
	for {
		_ = client.SetDeadline(time.Now().Add(deviceProxyHeaderTimeout))
		reqLine, headers, err := readProxyHead(reader)
		if err != nil {
			return
		}
		fields := strings.Fields(reqLine)
		if len(fields) < 3 || !strings.HasPrefix(fields[2], "HTTP/1.") {
			return
		}
		// 唯一出口：同一项目 MITM 代理；绝不根据 Host 直连目标。
		upstream, err := net.DialTimeout("tcp", f.mitmAddr, 5*time.Second)
		if err != nil {
			return
		}
		var b strings.Builder
		b.WriteString(reqLine)
		b.WriteString("\r\n")
		for _, h := range headers {
			b.WriteString(h)
			b.WriteString("\r\n")
		}
		b.WriteString("Proxy-Authorization: ")
		b.WriteString(f.auth)
		b.WriteString("\r\n\r\n")
		if _, err := io.WriteString(upstream, b.String()); err != nil {
			_ = upstream.Close()
			return
		}
		if strings.EqualFold(fields[1], "CONNECT") {
			f.tunnelConnect(client, reader, upstream)
			return
		}
		_ = client.SetDeadline(time.Time{})
		_ = upstream.SetDeadline(time.Time{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = io.Copy(upstream, reader); closeWrite(upstream) }()
		go func() { defer wg.Done(); _, _ = io.Copy(client, upstream); closeWrite(client) }()
		wg.Wait()
		closeWrite(client)
		return
	}
}

// tunnelConnect：先读 MITM 对 CONNECT 的应答（含范围/出网闸判定），200 才做双向隧道。
func (f *deviceProxyForwarder) tunnelConnect(client net.Conn, reader *bufio.Reader, upstream net.Conn) {
	defer upstream.Close()
	ur := bufio.NewReader(upstream)
	_ = upstream.SetDeadline(time.Now().Add(deviceProxyHeaderTimeout))
	status, err := ur.ReadString('\n')
	if err != nil {
		return
	}
	var b strings.Builder
	b.WriteString(status)
	if !strings.Contains(status, " 200") {
		for {
			line, err := ur.ReadString('\n')
			if err != nil {
				break
			}
			b.WriteString(line)
			if line == "\r\n" || line == "\n" {
				break
			}
		}
		_, _ = io.WriteString(client, b.String())
		return
	}
	_, _ = io.WriteString(client, b.String())
	for {
		line, err := ur.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = io.WriteString(client, line)
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	_ = client.SetDeadline(time.Time{})
	_ = upstream.SetDeadline(time.Time{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(upstream, reader); closeWrite(upstream) }()
	go func() { defer wg.Done(); _, _ = io.Copy(client, ur); closeWrite(client) }()
	wg.Wait()
}

func closeWrite(c net.Conn) {
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
}

// deviceMitmAttach 闸门顺序：平台 → 参数 → 项目代理运行 → 任务委派 → 范围非空
// → 令牌签发 → 本地转发端 → 设备侧代理配置下发 → 归属桥落库。任一失败均
// fail-closed（清代理地址、留原因与审计，绝不留半截旁路）。
func (s *Server) deviceMitmAttach(ctx context.Context, row *db.DeviceRow, req deviceCallReq) (any, error) {
	pg := s.m.pg
	fail := func(reason string, err error) (any, error) {
		_ = pg.FailDeviceMITM(row.ID, reason)
		s.auditDeviceEvent("device.mitm.attach.rejected", reason, "device_test", map[string]any{
			"device_id": row.ID, "platform": row.Platform, "task_id": req.TaskID, "project_id": req.ProjectID,
		})
		return nil, err
	}
	// iOS 继续 fail-closed：不降级到 pcap 旁路，也不下发代理配置。
	if row.Platform != device.PlatformAndroid {
		return fail("iOS 代理配置与抓包均未标定（fail-closed）",
			fmt.Errorf("%w: iOS 代理配置下发未标定（fail-closed）", device.ErrToolMissing))
	}
	if req.ProjectID <= 0 || req.TaskID <= 0 {
		return fail("mitm_attach 必须带 project_id 与 task_id", errDeviceMitmBadRequest)
	}
	run, ok := s.m.mitmGet(req.ProjectID)
	if !ok {
		return fail(errDeviceMitmNotRunning.Error(), errDeviceMitmNotRunning)
	}
	tasks, err := mitmProjectTasks(pg, req.ProjectID)
	if err != nil {
		return fail("读取项目委派任务失败: "+err.Error(), err)
	}
	delegated := false
	for _, id := range tasks {
		if id == req.TaskID {
			delegated = true
			break
		}
	}
	if !delegated {
		return fail("task_id 不是该项目的委派任务（禁止跨任务借用出网身份）", errDeviceMitmScope)
	}
	hosts, err := pg.TrafficScopeHosts(req.TaskID)
	if err != nil || len(hosts) == 0 {
		return fail("任务范围为空或不可用（出网闸 fail-closed）", errDeviceMitmScope)
	}
	bridge, err := device.BridgeFor(row.Platform)
	if err != nil {
		return fail(err.Error(), err)
	}
	if d, ok := bridge.(*device.DroidBridge); ok && s.m != nil && s.m.dir != "" {
		if abs, absErr := filepath.Abs(filepath.Join(s.m.dir, "device_captures")); absErr == nil {
			d.CaptureDir = abs
		}
	}
	// P2-49：与 WebFuzz 同口径解析当前任务唯一 running intent 并签进令牌，
	// 使设备流量 exchanges 带 (egress_task_id, intent_id) 归属；歧义/无意图为 0。
	intentTask, intentID := s.m.pg.ActiveIntentForTasks(ctx, []int64{req.TaskID})
	if intentTask != req.TaskID {
		intentID = 0
	}
	token := traffic.SignEgressToken(req.TaskID, intentID)
	addr, err := s.m.deviceProxyAttach(row.ID, req.ProjectID, req.TaskID, run.addr, token)
	if err != nil {
		return fail(err.Error(), err)
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		s.m.deviceProxyDetach(row.ID)
		return fail("转发端地址不可解析", errDeviceMitmBadRequest)
	}
	if err := bridge.AttachHTTPProxy(ctx, row.ID, port); err != nil {
		s.m.deviceProxyDetach(row.ID)
		return fail("设备侧代理配置下发失败: "+err.Error(), err)
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		_ = bridge.DetachHTTPProxy(ctx, row.ID, port)
		s.m.deviceProxyDetach(row.ID)
		return fail(errDeviceMitmCaptureID.Error(), errDeviceMitmCaptureID)
	}
	captureID := hex.EncodeToString(raw[:])
	if err := pg.StartDeviceMITMCapture(captureID, row.ID, req.TaskID, req.ProjectID); err != nil {
		_ = bridge.DetachHTTPProxy(ctx, row.ID, port)
		s.m.deviceProxyDetach(row.ID)
		return fail("落 MITM 归属桥会话失败: "+err.Error(), err)
	}
	if err := pg.SetDeviceMITMBinding(row.ID, req.ProjectID, req.TaskID, captureID, addr); err != nil {
		_, _ = pg.Exec(`DELETE FROM device_captures WHERE id=$1`, captureID)
		_ = bridge.DetachHTTPProxy(ctx, row.ID, port)
		s.m.deviceProxyDetach(row.ID)
		return fail("记录设备 MITM 代理归属失败: "+err.Error(), err)
	}
	s.auditDeviceEvent("device.mitm.attached", "设备 HTTP 流量并入项目 MITM 中心", "device_test", map[string]any{
		"device_id": row.ID, "platform": row.Platform, "task_id": req.TaskID,
		"project_id": req.ProjectID, "capture_id": captureID, "proxy_addr": addr,
	})
	return map[string]any{
		"mitm_project_id": req.ProjectID, "mitm_task_id": req.TaskID,
		"mitm_capture_id": captureID, "mitm_proxy_addr": addr, "mitm_state": "attached",
	}, nil
}

// deviceMitmDetach 撤销设备侧代理配置、转发端与归属桥会话。
func (s *Server) deviceMitmDetach(ctx context.Context, row *db.DeviceRow) (any, error) {
	pg := s.m.pg
	b, err := pg.DeviceMITMBinding(row.ID)
	if err != nil {
		return nil, err
	}
	if b.State != "attached" || b.ProxyAddr == "" {
		return nil, errDeviceMitmNotBound
	}
	_, port, err := net.SplitHostPort(b.ProxyAddr)
	if err != nil {
		return nil, errDeviceMitmBadRequest
	}
	bridge, err := device.BridgeFor(row.Platform)
	if err != nil {
		return nil, err
	}
	bridgeErr := bridge.DetachHTTPProxy(ctx, row.ID, port)
	// 不论设备侧清理是否报错，先摘转发端，避免继续转发带任务身份的流量。
	s.m.deviceProxyDetach(row.ID)
	if b.CaptureID != "" {
		_ = pg.FinishDeviceCapture(b.CaptureID, "stopped", "")
	}
	if err := pg.ClearDeviceMITMBinding(row.ID); err != nil {
		return nil, err
	}
	s.auditDeviceEvent("device.mitm.detached", "设备 MITM 代理归属已撤销", "device_test", map[string]any{
		"device_id": row.ID, "platform": row.Platform, "capture_id": b.CaptureID,
	})
	if bridgeErr != nil {
		return nil, bridgeErr
	}
	return map[string]any{"mitm_state": "off"}, nil
}
