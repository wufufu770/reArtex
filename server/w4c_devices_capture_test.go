package server

// W4c（替换后审查报告 §3.1 发现 10 + V3 复核）：先钉断言再改实现。
// capture_stop 只回 capture_id/文件名，绝不回显宿主机内部目录；
// 0.18.478 归属校验与审计保持不变。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestW4cCaptureStopDoesNotLeakHostPath(t *testing.T) {
	s, do := devicesServer(t)
	const devID = "W4C-CAP-A"
	const captureID = "0123456789abcdef0123456789abcdef" // 32 位小写 hex，满足 DroidBridge 形态闸
	if w := do("POST", "/api/devices",
		`{"id":"`+devID+`","platform":"android","rooted":true,"scope":"/data/data/com.a","os_version":"14"}`); w.Code != 200 {
		t.Fatalf("登记设备应 200: %d %s", w.Code, w.Body.String())
	}
	if err := s.m.pg.StartDeviceCapture(captureID, devID, nil); err != nil {
		t.Fatalf("造抓包会话失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM device_captures WHERE id=$1`, captureID)
		_, _ = s.m.pg.Exec(`DELETE FROM devices WHERE id=$1`, devID)
	})

	// 假 adb 让 StopCapture 成功落盘，返回带宿主机目录的绝对路径。
	binDir := t.TempDir()
	adb := filepath.Join(binDir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	w := do("POST", "/api/devices/"+devID+"/call",
		`{"capability":"capture_stop","command":"`+captureID+`"}`)
	if w.Code != 200 {
		t.Fatalf("capture_stop 应 200: %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if got := out["capture_id"]; got != captureID {
		t.Fatalf("应回 capture_id=%q，实际 %#v", captureID, got)
	}
	if got := out["pcap_file"]; got != captureID+".pcap" {
		t.Fatalf("应只回文件名 %q，实际 %#v", captureID+".pcap", got)
	}
	if _, ok := out["pcap_path"]; ok {
		t.Fatalf("不得回显宿主机绝对路径 pcap_path: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "device_captures") || strings.Contains(w.Body.String(), s.m.dir) {
		t.Fatalf("响应泄漏宿主机内部目录: %s", w.Body.String())
	}
	if n := devicesAuditCount(t, s, "device.call.ok", devID); n < 1 {
		t.Fatalf("成功调用须留审计, got %d", n)
	}

	// 库内仍保存落盘路径（存储语义不变；仅 HTTP 响应收口）。
	caps, err := s.m.pg.ListDeviceCaptures(devID)
	if err != nil || len(caps) != 1 || !strings.HasSuffix(caps[0].PcapPath, captureID+".pcap") {
		t.Fatalf("DB 落盘路径语义应不变: caps=%+v err=%v", caps, err)
	}
}
