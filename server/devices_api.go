// K-10（0.15.236）Android/iOS 设备测试：设备登记与能力调用 HTTP 面。
//
// 边界（硬性，任务卡原文口径）：
//   - 授权应用测试，不是后渗透/不是 C2——本文件所有端点只服务已登记
//     设备的授权范围内能力调用，无任何回连/持久化语义。
//   - 未登记设备调用能力一律拒绝并记审计（卡面验收①前半）。
//   - Android 需 root、iOS 需越狱是前置条件：申报面未开启 root/越狱的
//     设备，能力调用直接 403 明确拒绝，不降级偷跑（卡面目标原文）。
//   - scope 闸：抓包外的能力调用，目标路径/包名必须落在设备登记的
//     scope 内（PathInScope/BundleInScope 纯函数闸），shell 命令串额外
//     做 scope 外路径扫描 + 桥接层命令白名单（device.DefaultShellAllow）。
//   - 每次能力调用（成功与拒绝都算）记审计链 AppendAuditEvent，
//     Actor=operator、ToolName=device_test，payload 带设备 id 与任务 id
//     ——「每个工具调用都带 device_id + task_id」的卡面要求对应这里。
//
// 任务类型接线口径（诚实）：本仓任务没有强类型枚举（CreateTask 是
// description/goal 面），「device_test 任务类型」落地为：能力调用显式
// 携带 task_id 并写入审计（审计面即任务关联面）+ 设备能力以
// device_shell/device_file_list/device_capture 等工具名出现在审计
// ToolName。worker 工具自动化接线（LLM 工具面）涉及跨层接口，登记为
// K-10 差异，不悄悄做。
package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/device"
)

// arch23PcapWarning 是设备端 tcpdump 诊断旁路的显式告警（绕过出网闸/范围门）。
const arch23PcapWarning = "pcap 诊断旁路绕过平台 MITM 出网闸与范围判定、不入 traffic 索引，不得作为设备流量入口"

var errDeviceDiagnosticBypassRequired = errors.New("pcap 诊断旁路绕过平台出网闸与范围判定，须显式 diagnostic_bypass=true 确认")

// isDeviceNotRegistered 仅判定「设备确实未登记」这一确定语义。
// GetDevice 的其他错误（DB 连接断开、查询失败等）绝不能当成未登记，
// 否则会返回 404 并写入虚假的「未登记拒绝调用」审计，污染审计链。
func isDeviceNotRegistered(err error) bool {
	return errors.Is(err, db.ErrDeviceNotFound) || errors.Is(err, sql.ErrNoRows)
}

// deviceCallReq 是能力调用请求体。
type deviceCallReq struct {
	TaskID           int64  `json:"task_id"`           // 0=无关联任务（审计里如实记 0）
	ProjectID        int64  `json:"project_id"`        // mitm_attach 用：项目 MITM 代理归属
	DiagnosticBypass bool   `json:"diagnostic_bypass"` // capture_start 用：显式确认 pcap 绕过出网闸
	Capability       string `json:"capability"`        // shell|file_list|capture_start|capture_stop|app_info|debug|mitm_attach|mitm_detach
	Command          string `json:"command"`           // shell 用
	Path             string `json:"path"`              // file_list 用
	Bundle           string `json:"bundle"`            // app_info/debug 用
}

// deviceCapabilityOK 判能力词表。
func deviceCapabilityOK(c string) bool {
	switch c {
	case "shell", "file_list", "capture_start", "capture_stop", "app_info", "debug",
		"mitm_attach", "mitm_detach":
		return true
	}
	return false
}

// auditDeviceEvent 记一条设备审计事件（成功与拒绝统一走这里）。
func (s *Server) auditDeviceEvent(action, reason, tool string, payload map[string]any) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte(`{"payload_marshal_error":true}`)
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{

		Actor:    "operator",
		ToolName: tool,
		Action:   action,
		Reason:   reason,
		Payload:  raw,
		Source:   "device_test",
	}); err != nil {
		// 审计失败不静默吞：能力调用已发生/已拒绝，审计链缺条目必须在
		// 服务日志可见——但 HTTP 结果不再回卷（调用结果本身已确定）。
		log.Printf("[device] 审计写入失败 action=%s: %v", action, err)
	}
}

// devicesListHandler GET /api/devices — 登记列表（含 root/越狱申报与在线状态）。
func (s *Server) devicesListHandler(w http.ResponseWriter, _ *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	rows, err := pg.ListDevices()
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if rows == nil {
		rows = []*db.DeviceRow{}
	}
	writeJSON(w, 200, rows)
}

// devicesRegisterHandler POST /api/devices — 登记设备（operator 面）。
func (s *Server) devicesRegisterHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		ID        string `json:"id"`
		Platform  string `json:"platform"`
		Rooted    bool   `json:"rooted"`
		Scope     string `json:"scope"`
		OSVersion string `json:"os_version"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeErr(w, 400, "设备 id 不能为空")
		return
	}
	if !device.ValidPlatform(req.Platform) {
		writeErr(w, 400, "platform 只允许 android|ios")
		return
	}
	row, err := pg.RegisterDevice(&device.Device{
		ID:        req.ID,
		Platform:  req.Platform,
		Rooted:    req.Rooted,
		Scope:     req.Scope,
		OSVersion: req.OSVersion,
	}, "operator")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.auditDeviceEvent("device.registered", "operator 登记设备", "device_register", map[string]any{
		"device_id": row.ID, "platform": row.Platform, "rooted": row.Rooted, "scope": row.Scope,
	})
	writeJSON(w, 200, row)
}

// devicesDeleteHandler DELETE /api/devices/{id} — 撤销登记（审计）。
func (s *Server) devicesDeleteHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id := r.PathValue("id")
	if _, err := pg.GetDevice(id); err != nil {
		if !isDeviceNotRegistered(err) {
			log.Printf("[device] 删除前查询设备失败 id=%s: %v", id, err)
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		writeErr(w, 404, "设备未登记")
		return
	}
	if err := pg.DeleteDevice(id); err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	s.auditDeviceEvent("device.deleted", "operator 撤销设备登记", "device_register", map[string]any{
		"device_id": id,
	})
	writeJSON(w, 200, map[string]any{"deleted": id})
}

// devicesCallHandler POST /api/devices/{id}/call — device_test 能力调用
// 统一入口。闸门顺序：登记 → 前置条件（root/越狱）→ 能力词表 → scope →
// 桥接（缺工具 fail-closed）。每一步拒绝都记审计。
func (s *Server) devicesCallHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req deviceCallReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	if !deviceCapabilityOK(req.Capability) {
		writeErr(w, 400, "capability 只允许 shell|file_list|capture_start|capture_stop|app_info|debug|mitm_attach|mitm_detach")
		return
	}
	id := r.PathValue("id")
	row, err := pg.GetDevice(id)
	if err != nil {
		if !isDeviceNotRegistered(err) {
			// 一般 DB 错误：503 且绝不写「未登记」拒绝审计（fail-closed，不污染审计链）。
			log.Printf("[device] 查询设备登记失败 id=%s capability=%s: %v", id, req.Capability, err)
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		// 卡面验收①：未登记设备的调用被拒绝**并记审计**。
		s.auditDeviceEvent("device.call.rejected", "未登记设备拒绝调用", "device_test", map[string]any{
			"device_id": id, "capability": req.Capability, "task_id": req.TaskID,
		})
		writeErr(w, 404, "设备未登记：拒绝调用")
		return
	}
	// 前置条件：Android 需 root / iOS 需越狱——不满足明确拒绝，不降级。
	if !row.Rooted {
		s.auditDeviceEvent("device.call.rejected", "未 root/未越狱设备拒绝调用（不降级）", "device_test", map[string]any{
			"device_id": id, "platform": row.Platform, "capability": req.Capability, "task_id": req.TaskID,
		})
		writeErr(w, 403, "设备未 root/未越狱：拒绝调用（前置条件不满足，不降级偷跑）")
		return
	}
	bridge, err := device.BridgeFor(row.Platform)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// D-P2-4：把宿主机 pcap 落点钉在 s.m.dir（绝对化）下的 device_captures，
	// 避免 -data 或相对 data_dir 时 DroidBridge 回退到 config.DataDir()/CWD。
	// 只需注入已导出的 CaptureDir，无需改动 device/bridge.go。
	if d, ok := bridge.(*device.DroidBridge); ok && s.m != nil && s.m.dir != "" {
		if abs, absErr := filepath.Abs(filepath.Join(s.m.dir, "device_captures")); absErr == nil {
			d.CaptureDir = abs
		}
	}
	ctx := r.Context()
	var callErr error
	var result any
	tool := "device_test"
	switch req.Capability {
	case "shell":
		// 实现层白名单（bridge.flatten）+ scope 外路径扫描双闸。
		if err := device.CommandPathsInScope(row.Scope, req.Command); err != nil {
			callErr = err
		} else if _, callErr = bridge.Shell(ctx, id, req.Command); callErr == nil {
			// Shell 输出直接回给 operator（授权测试面），此处不再二次包装。
		}
	case "file_list":
		if !device.PathInScope(row.Scope, req.Path) {
			callErr = device.ErrDeviceOutOfScope
		} else {
			var files []string
			files, callErr = bridge.ListFiles(ctx, id, req.Path)
			result = files
		}
	case "capture_start":
		// ARCH-2.3：设备端 tcpdump pcap 是诊断/取证旁路，绕过出网闸与范围判定，
		// 默认 fail-closed；只有 operator 显式确认诊断旁路才允许启动并留告警审计。
		if !req.DiagnosticBypass {
			callErr = errDeviceDiagnosticBypassRequired
			break
		}
		// P2-7：诊断旁路绕过出网闸与范围判定，必须叠加操作者身份复核（fail-closed）。
		if _, deny := s.peakOperatorSession(r); deny != "" {
			callErr = errors.New("诊断旁路抓包仅限操作者会话：" + deny)
			break
		}
		var cid string
		cid, callErr = bridge.StartCapture(ctx, id)
		if callErr == nil {
			var taskID *int64
			if req.TaskID > 0 {
				t := req.TaskID
				taskID = &t
			}
			if err := pg.StartDeviceCaptureWithWarning(cid, id, taskID, arch23PcapWarning); err != nil {
				callErr = err
			} else {
				s.auditDeviceEvent("device.capture.diagnostic_bypass", arch23PcapWarning, tool, map[string]any{
					"device_id": id, "platform": row.Platform, "capture_id": cid, "task_id": req.TaskID,
				})
				result = map[string]any{"capture_id": cid, "diagnostic_warning": arch23PcapWarning}
			}
		}
	case "capture_stop":
		captureID := strings.TrimSpace(req.Command)
		if captureID == "" {
			callErr = errors.New("capture_id 不能为空")
			break
		}
		// 归属闸在桥接之前：抓包会话必须属于路径设备 {id}，杜绝跨设备 stop
		// 他人抓包或误改别的设备的 pcap 元数据。
		owner, ownerErr := pg.DeviceCaptureOwner(captureID)
		switch {
		case errors.Is(ownerErr, db.ErrDeviceCaptureNotFound):
			callErr = db.ErrDeviceCaptureNotFound
		case ownerErr != nil:
			callErr = ownerErr
		case owner != id:
			callErr = device.ErrDeviceOutOfScope
		default:
			mode, modeErr := pg.DeviceCaptureMode(captureID)
			if modeErr != nil {
				callErr = modeErr
				break
			}
			if mode == "mitm_proxy" {
				callErr = errors.New("MITM 归属会话须用 mitm_detach 收尾，不能用 capture_stop")
				break
			}
			var p string
			p, callErr = bridge.StopCapture(ctx, id, captureID)
			if callErr == nil {
				if err := pg.FinishDeviceCapture(captureID, "stopped", p); err != nil {
					callErr = err
				} else {
					// 只回 capture_id 与文件名：宿主机 pcap 落盘目录属内部部署细节，
					// 不随能力调用回显；DB 内仍保存宿主机路径供运维取证。
					result = captureStopResult(captureID, p)
					result.(map[string]any)["diagnostic_warning"] = arch23PcapWarning
				}
			}
		}
	case "mitm_attach":
		result, callErr = s.deviceMitmAttach(ctx, row, req)
	case "mitm_detach":
		result, callErr = s.deviceMitmDetach(ctx, row)
	case "app_info":
		if req.Bundle != "" && !device.BundleInScope(row.Scope, req.Bundle) {
			callErr = device.ErrDeviceOutOfScope
		} else {
			var info map[string]any
			info, callErr = bridge.AppInfo(ctx, id, req.Bundle)
			result = info
		}
	case "debug":
		if !device.BundleInScope(row.Scope, req.Bundle) {
			callErr = device.ErrDeviceOutOfScope
		} else {
			callErr = bridge.DebugApp(ctx, id, req.Bundle)
		}
	}
	if callErr != nil {
		action := "device.call.failed"
		reason := callErr.Error()
		status := 502
		switch {
		case errors.Is(callErr, device.ErrDeviceOutOfScope),
			errors.Is(callErr, errDeviceDiagnosticBypassRequired),
			errors.Is(callErr, errDeviceMitmScope):
			action = "device.call.rejected"
			status = 403
		case errors.Is(callErr, db.ErrDeviceCaptureNotFound):
			action = "device.call.rejected"
			status = 404
		case errors.Is(callErr, errDeviceMitmNotRunning), errors.Is(callErr, errDeviceMitmNotBound):
			action = "device.call.rejected"
			status = 409
		case errors.Is(callErr, errDeviceMitmBadRequest):
			action = "device.call.rejected"
			status = 400
		case errors.Is(callErr, device.ErrToolMissing):
			status = 503
		}
		s.auditDeviceEvent(action, reason, tool, map[string]any{
			"device_id": id, "platform": row.Platform, "capability": req.Capability, "task_id": req.TaskID,
		})
		writeErr(w, status, reason)
		return
	}
	// 调用成功 → 设备在线状态翻 true（真实探活语义：桥接命令成功过）。
	if err := pg.SetDeviceOnline(id, true); err != nil {
		log.Printf("[device] 在线状态更新失败 device=%s: %v", id, err)
	}
	s.auditDeviceEvent("device.call.ok", "能力调用成功", tool, map[string]any{
		"device_id": id, "platform": row.Platform, "capability": req.Capability, "task_id": req.TaskID,
	})
	if result == nil {
		result = map[string]any{"ok": true}
	}
	writeJSON(w, 200, result)
}

// captureStopResult 构造 capture_stop 的对外回显：只含 capture_id 与 pcap 文件名，
// 绝不回显宿主机内部目录（filepath.Base 剥掉一切路径前缀）。
func captureStopResult(captureID, pcapPath string) map[string]any {
	name := ""
	if pcapPath != "" {
		name = filepath.Base(pcapPath)
	}
	return map[string]any{"capture_id": captureID, "pcap_file": name}
}

// devicesCapturesHandler GET /api/devices/{id}/captures — 抓包会话列表。
func (s *Server) devicesCapturesHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id := r.PathValue("id")
	if _, err := pg.GetDevice(id); err != nil {
		if !isDeviceNotRegistered(err) {
			log.Printf("[device] 查询抓包会话前设备校验失败 id=%s: %v", id, err)
			writeErr(w, 503, errDataSourceUnavailable)
			return
		}
		writeErr(w, 404, "设备未登记")
		return
	}
	caps, err := pg.ListDeviceCaptures(id)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if caps == nil {
		caps = []*db.DeviceCapture{}
	}
	writeJSON(w, 200, caps)
}
