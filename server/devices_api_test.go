// K-10（0.15.236）设备测试 HTTP 层。走真实路由表（s.Handler()）+ operator
// JWT，闸门顺序逐级实证（卡面验收①③的服务面）：
//  1. 未登记设备能力调用 → 404 且审计链有 device.call.rejected 记录；
//  2. 登记 400 词表闸（空 id / 非法平台）；
//  3. 未 root Android 能力调用 → 403 明确拒绝（不降级偷跑）+ 审计；
//  4. scope 闸：scope 外路径/包名 → 403（闸在桥接之前——工具缺失也照样拒，
//     这是「先定边界」的卡面顺序）；scope 外路径的 shell 命令 → 403；
//  5. root + scope 内调用在无 adb 环境下 → 503 fail-closed（ErrToolMissing
//     显式透传，不猜、不降级）；
//  6. 审计链可验证（VerifyAuditChain）。
package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

func devicesServer(t *testing.T) (*Server, func(string, string, string) *httptest.ResponseRecorder) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
}

func devicesAuditCount(t *testing.T, s *Server, action, deviceID string) int {
	t.Helper()
	var n int
	if err := s.m.pg.QueryRow(`SELECT count(*) FROM audit_events
		WHERE source='device_test' AND action=$1 AND payload::text LIKE '%'||$2||'%'`,
		action, deviceID).Scan(&n); err != nil {
		t.Fatalf("审计查询失败: %v", err)
	}
	return n
}

func TestDevicesAPIViewAndGates(t *testing.T) {
	s, do := devicesServer(t)

	// 验收①前半：未登记设备能力调用 → 404 + 审计。
	if w := do("POST", "/api/devices/UNREG-1/call",
		`{"capability":"shell","command":"id","task_id":42}`); w.Code != 404 {
		t.Fatalf("未登记设备调用应 404，got %d: %s", w.Code, w.Body.String())
	}
	if n := devicesAuditCount(t, s, "device.call.rejected", "UNREG-1"); n != 1 {
		t.Fatalf("未登记设备拒绝必须记审计（验收①），got %d 条", n)
	}

	// 登记词表闸。
	if w := do("POST", "/api/devices", `{"id":"","platform":"android"}`); w.Code != 400 {
		t.Fatalf("空 id 应 400，got %d", w.Code)
	}
	if w := do("POST", "/api/devices", `{"id":"X","platform":"blackberry"}`); w.Code != 400 {
		t.Fatalf("非法平台应 400，got %d", w.Code)
	}
	// 能力词表闸。
	if w := do("POST", "/api/devices/ANY/call", `{"capability":"reboot"}`); w.Code != 400 {
		t.Fatalf("非法能力应 400，got %d", w.Code)
	}

	// 未 root Android 登记 + 调用 → 403 不降级 + 审计（验收①后半的服务面）。
	if w := do("POST", "/api/devices",
		`{"id":"NOROOT-A","platform":"android","rooted":false,"scope":"/data/data/com.a, com.a","os_version":"14"}`); w.Code != 200 {
		t.Fatalf("未 root 设备登记应 200，got %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/devices/NOROOT-A/call",
		`{"capability":"shell","command":"id","task_id":1}`); w.Code != 403 {
		t.Fatalf("未 root 调用应 403（不降级），got %d: %s", w.Code, w.Body.String())
	}
	if n := devicesAuditCount(t, s, "device.call.rejected", "NOROOT-A"); n < 1 {
		t.Fatalf("未 root 拒绝必须记审计，got %d 条", n)
	}

	// 已 root Android：scope 闸在桥接之前（工具缺失也照样拒 scope 外）。
	if w := do("POST", "/api/devices",
		`{"id":"ROOT-A","platform":"android","rooted":true,"scope":"/data/data/com.a, com.a","os_version":"14"}`); w.Code != 200 {
		t.Fatalf("root 设备登记应 200，got %d: %s", w.Code, w.Body.String())
	}
	// scope 外 file_list → 403（验收③）。
	if w := do("POST", "/api/devices/ROOT-A/call",
		`{"capability":"file_list","path":"/data/local/tmp","task_id":1}`); w.Code != 403 {
		t.Fatalf("scope 外路径应 403，got %d: %s", w.Code, w.Body.String())
	}
	// scope 外包名 debug → 403。
	if w := do("POST", "/api/devices/ROOT-A/call",
		`{"capability":"debug","bundle":"com.evil.app","task_id":1}`); w.Code != 403 {
		t.Fatalf("scope 外包名应 403，got %d: %s", w.Code, w.Body.String())
	}
	// shell 命令串引用 scope 外路径 → 403（pathguard 式白名单）。
	if w := do("POST", "/api/devices/ROOT-A/call",
		`{"capability":"shell","command":"cat /etc/shadow","task_id":1}`); w.Code != 403 {
		t.Fatalf("shell scope 外路径应 403，got %d: %s", w.Code, w.Body.String())
	}
	if n := devicesAuditCount(t, s, "device.call.rejected", "ROOT-A"); n < 3 {
		t.Fatalf("scope 拒绝必须逐次记审计，got %d 条", n)
	}

	// root + scope 内调用：本环境无 adb → 503 fail-closed，错误词显式。
	w := do("POST", "/api/devices/ROOT-A/call",
		`{"capability":"file_list","path":"/data/data/com.a/files","task_id":1}`)
	if w.Code != 503 {
		t.Fatalf("无 adb 环境 scope 内调用应 503 fail-closed，got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "未安装") {
		t.Fatalf("fail-closed 错误应显式指明工具缺失，got: %s", w.Body.String())
	}

	// 列表与撤登记。
	if w := do("GET", "/api/devices", ""); w.Code != 200 {
		t.Fatalf("列表应 200，got %d", w.Code)
	}
	if w := do("DELETE", "/api/devices/ROOT-A", ""); w.Code != 200 {
		t.Fatalf("撤登记应 200，got %d", w.Code)
	}
	if w := do("POST", "/api/devices/ROOT-A/call", `{"capability":"shell","command":"id"}`); w.Code != 404 {
		t.Fatalf("撤登记后调用应 404，got %d", w.Code)
	}

	// 审计链完整性不受影响（0=无断裂，err=nil=锚点一致）。
	if n, err := s.m.pg.VerifyAuditChain(); err != nil || n != 0 {
		t.Fatalf("审计链应完整: break_at=%d err=%v", n, err)
	}
}

// F2A-8：capture_stop 必须校验 captureID 归属路径设备，阻止跨设备停止抓包。
func TestDevicesCaptureStopOwnershipBound(t *testing.T) {
	s, do := devicesServer(t)
	for _, id := range []string{"F2A-CAP-A", "F2A-CAP-B"} {
		if w := do("POST", "/api/devices",
			`{"id":"`+id+`","platform":"android","rooted":true,"scope":"/data/data/com.a","os_version":"14"}`); w.Code != 200 {
			t.Fatalf("登记 %s 应 200: %d %s", id, w.Code, w.Body.String())
		}
	}
	const captureID = "f2a-cap-owner-1"
	if err := s.m.pg.StartDeviceCapture(captureID, "F2A-CAP-A", nil); err != nil {
		t.Fatalf("造抓包会话: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM device_captures WHERE id=$1`, captureID)
		_, _ = s.m.pg.Exec(`DELETE FROM devices WHERE id IN ('F2A-CAP-A','F2A-CAP-B')`)
	})

	// 路径设备 B 停止设备 A 的抓包 → 403 拒绝，且必须在触碰桥接之前（无 adb 也不得 503）。
	w := do("POST", "/api/devices/F2A-CAP-B/call",
		`{"capability":"capture_stop","command":"`+captureID+`"}`)
	if w.Code != 403 {
		t.Fatalf("跨设备 capture_stop 应 403, got %d: %s", w.Code, w.Body.String())
	}
	if n := devicesAuditCount(t, s, "device.call.rejected", "F2A-CAP-B"); n < 1 {
		t.Fatalf("跨设备拒绝必须记审计, got %d", n)
	}
	caps, err := s.m.pg.ListDeviceCaptures("F2A-CAP-A")
	if err != nil || len(caps) != 1 || caps[0].Status != "running" {
		t.Fatalf("被拒绝后抓包会话不得变更: %v %+v", err, caps)
	}

	// 不存在的抓包会话 → 404，仍不得触碰桥接。
	w = do("POST", "/api/devices/F2A-CAP-A/call", `{"capability":"capture_stop","command":"f2a-cap-missing"}`)
	if w.Code != 404 {
		t.Fatalf("不存在抓包会话应 404, got %d: %s", w.Code, w.Body.String())
	}
}

// 无 token 面：设备端点全部在 requireAuth 之内。
func TestDevicesEndpointsRequireAuth(t *testing.T) {
	s, _ := devicesServer(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/devices"},
		{"POST", "/api/devices"},
		{"DELETE", "/api/devices/X"},
		{"POST", "/api/devices/X/call"},
		{"GET", "/api/devices/X/captures"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("%s %s 无 token 应 401，got %d", tc.method, tc.path, w.Code)
		}
	}
}
