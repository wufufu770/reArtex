package server

// ARCH-2.3：设备流量并入同一 MITM 中心（红→绿断言）。
// 硬要求：设备 HTTP 走同一项目 MITM 出网闸，exchanges 带 task 归属；
// pcap 降级为诊断旁路且默认 fail-closed；iOS 保持 fail-closed。

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func arch23FakeAdb(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	adb := filepath.Join(dir, "adb")
	if err := os.WriteFile(adb, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestArch23DeviceTrafficViaSameMITMWithTaskAttribution(t *testing.T) {
	arch23FakeAdb(t)
	f := newMitmFixture(t)
	st, _ := f.startProxy(t)
	run, ok := f.s.m.mitmGet(f.projectID)
	if !ok {
		t.Fatal("项目代理未运行")
	}

	// 登记 root Android 设备。
	const devID = "ARCH23-DROID"
	if rec := f.request(http.MethodPost, "/api/devices",
		`{"id":"`+devID+`","platform":"android","rooted":true,"scope":"com.example.app","os_version":"14"}`); rec.Code != 200 {
		t.Fatalf("登记设备失败: %d %s", rec.Code, rec.Body)
	}
	t.Cleanup(func() {
		_, _ = f.s.m.pg.Exec(`DELETE FROM device_captures WHERE device_id=$1`, devID)
		_, _ = f.s.m.pg.Exec(`DELETE FROM devices WHERE id=$1`, devID)
		f.s.m.deviceProxyDetach(devID)
	})

	// 未启动 MITM 的项目 → 409 且 fail-closed 落到 DB。
	body := fmt.Sprintf(`{"capability":"mitm_attach","task_id":%d,"project_id":999999}`, f.taskID)
	if rec := f.request(http.MethodPost, "/api/devices/"+devID+"/call", body); rec.Code != 409 {
		t.Fatalf("项目代理未运行应 409: %d %s", rec.Code, rec.Body)
	}
	b, err := f.s.m.pg.DeviceMITMBinding(devID)
	if err != nil || b.State != "failed" || b.ProxyAddr != "" {
		t.Fatalf("fail-closed 状态未落库: %+v err=%v", b, err)
	}

	// 非本项目委派任务 → 403 且 fail-closed。
	body = fmt.Sprintf(`{"capability":"mitm_attach","task_id":999999,"project_id":%d}`, f.projectID)
	if rec := f.request(http.MethodPost, "/api/devices/"+devID+"/call", body); rec.Code != 403 {
		t.Fatalf("未委派任务应 403: %d %s", rec.Code, rec.Body)
	}

	// 正常 attach：下发设备侧代理配置，建立 device_captures.task_id 归属桥。
	body = fmt.Sprintf(`{"capability":"mitm_attach","task_id":%d,"project_id":%d}`, f.taskID, f.projectID)
	rec := f.request(http.MethodPost, "/api/devices/"+devID+"/call", body)
	if rec.Code != 200 {
		t.Fatalf("mitm_attach 应 200: %d %s", rec.Code, rec.Body)
	}
	var attached struct {
		MITMProjectID int64  `json:"mitm_project_id"`
		MITMTaskID    int64  `json:"mitm_task_id"`
		ProxyAddr     string `json:"mitm_proxy_addr"`
		MITMState     string `json:"mitm_state"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &attached); err != nil {
		t.Fatal(err)
	}
	if attached.MITMProjectID != f.projectID || attached.MITMTaskID != f.taskID || attached.ProxyAddr == "" || attached.MITMState != "attached" {
		t.Fatalf("代理归属回显不符: %+v", attached)
	}
	b, err = f.s.m.pg.DeviceMITMBinding(devID)
	if err != nil || b.State != "attached" || b.TaskID != f.taskID || b.CaptureID == "" {
		t.Fatalf("代理归属/归属桥未落库: %+v err=%v", b, err)
	}
	caps, err := f.s.m.pg.ListDeviceCaptures(devID)
	if err != nil || len(caps) != 1 || caps[0].Mode != "mitm_proxy" || caps[0].EgressBypass ||
		caps[0].TaskID == nil || *caps[0].TaskID != f.taskID {
		t.Fatalf("device_captures 归属桥不符: %+v err=%v", caps, err)
	}

	// 关键断言：设备经下发代理发的 HTTP 流量进入同一 MITM 索引且带 task 归属。
	proxyURL, err := url.Parse("http://" + attached.ProxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	// 设备伪造身份头也不能越过 chosenTask 的范围与归属。
	forgedReq, err := http.NewRequest(http.MethodGet, f.target.URL+"/device-http", nil)
	if err != nil {
		t.Fatal(err)
	}
	forgedReq.Header.Set("Proxy-Authorization", "Basic Zm9yZ2VkOg==")
	forgedReq.Header.Set("X-Artex-Task-Token", "forged-token")
	forgedReq.Header.Set("X-Artex-Intent-ID", "99999")
	resp, err := client.Do(forgedReq)
	if err != nil {
		t.Fatalf("设备经下发代理请求失败: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(bodyBytes), "webfuzz-target-ok-42") {
		t.Fatalf("设备流量应真实经 MITM 到达目标: %d %q", resp.StatusCode, string(bodyBytes))
	}
	waitForFlows(t, run, "127.0.0.1", 1)
	var recordedTask int64
	var decision string
	if err := run.tr.DB().QueryRow(`SELECT egress_task_id, COALESCE(egress_decision,'') FROM exchanges WHERE host='127.0.0.1' ORDER BY ts DESC, id DESC LIMIT 1`).Scan(&recordedTask, &decision); err != nil {
		t.Fatalf("查同一 MITM 索引失败: %v", err)
	}
	if recordedTask != f.taskID {
		t.Fatalf("设备流量缺少 task 归属: egress_task_id=%d want %d (decision=%s)", recordedTask, f.taskID, decision)
	}

	// 范围外流量不得绕过出网闸：同一设备代理打 evil.example 应 403。
	resp, err = client.Get("http://evil.example/device-out-of-scope")
	if err != nil {
		t.Fatalf("范围外应被代理 403 拒绝: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("设备流量绕过出网闸: status=%d", resp.StatusCode)
	}

	// detach 清理归属与转发端。
	if rec := f.request(http.MethodPost, "/api/devices/"+devID+"/call",
		`{"capability":"mitm_detach"}`); rec.Code != 200 {
		t.Fatalf("mitm_detach 应 200: %d %s", rec.Code, rec.Body)
	}
	b, err = f.s.m.pg.DeviceMITMBinding(devID)
	if err != nil || b.State != "off" {
		t.Fatalf("detach 后应 off: %+v err=%v", b, err)
	}
	_ = st
}

func TestArch23PcapDiagnosticBypassFailClosedAndIOS(t *testing.T) {
	arch23FakeAdb(t)
	f := newMitmFixture(t)
	const devID = "ARCH23-PCAP"
	if rec := f.request(http.MethodPost, "/api/devices",
		`{"id":"`+devID+`","platform":"android","rooted":true,"scope":"com.example.app","os_version":"14"}`); rec.Code != 200 {
		t.Fatalf("登记设备失败: %d %s", rec.Code, rec.Body)
	}
	t.Cleanup(func() {
		_, _ = f.s.m.pg.Exec(`DELETE FROM device_captures WHERE device_id=$1`, devID)
		_, _ = f.s.m.pg.Exec(`DELETE FROM devices WHERE id=$1`, devID)
	})

	// pcap 默认拒绝（fail-closed），不默认绕过出网闸。
	if rec := f.request(http.MethodPost, "/api/devices/"+devID+"/call",
		`{"capability":"capture_start","task_id":`+fmt.Sprint(f.taskID)+`}`); rec.Code != 403 {
		t.Fatalf("未确认诊断旁路的 pcap 抓包应 403: %d %s", rec.Code, rec.Body)
	}
	rec := f.request(http.MethodPost, "/api/devices/"+devID+"/call",
		`{"capability":"capture_start","task_id":`+fmt.Sprint(f.taskID)+`,"diagnostic_bypass":true}`)
	if rec.Code != 200 {
		t.Fatalf("显式确认旁路后应 200: %d %s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["diagnostic_warning"] == nil || !strings.Contains(fmt.Sprint(out["diagnostic_warning"]), "出网闸") {
		t.Fatalf("pcap 旁路须明确告警绕过出网闸: %+v", out)
	}
	caps, err := f.s.m.pg.ListDeviceCaptures(devID)
	if err != nil || len(caps) != 1 || caps[0].Mode != "pcap_diagnostic" || !caps[0].EgressBypass ||
		caps[0].DiagnosticWarning == "" {
		t.Fatalf("pcap 旁路标记/告警未落库: %+v err=%v", caps, err)
	}

	// iOS 继续 fail-closed（即使 rooted=true 申报越狱）。
	const iosID = "ARCH23-IOS"
	if rec := f.request(http.MethodPost, "/api/devices",
		`{"id":"`+iosID+`","platform":"ios","rooted":true,"scope":"com.example.app","os_version":"17"}`); rec.Code != 200 {
		t.Fatalf("iOS 登记失败: %d %s", rec.Code, rec.Body)
	}
	t.Cleanup(func() { _, _ = f.s.m.pg.Exec(`DELETE FROM devices WHERE id=$1`, iosID) })
	body := fmt.Sprintf(`{"capability":"mitm_attach","task_id":%d,"project_id":%d}`, f.taskID, f.projectID)
	if rec := f.request(http.MethodPost, "/api/devices/"+iosID+"/call", body); rec.Code != 503 {
		t.Fatalf("iOS mitm_attach 应 503 fail-closed: %d %s", rec.Code, rec.Body)
	}
	if rec := f.request(http.MethodPost, "/api/devices/"+iosID+"/call",
		`{"capability":"capture_start","diagnostic_bypass":true}`); rec.Code != 503 {
		t.Fatalf("iOS capture_start 应 503 fail-closed: %d %s", rec.Code, rec.Body)
	}
}
