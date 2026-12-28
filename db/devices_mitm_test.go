package db

// ARCH-2.3：device_captures.task_id 归属桥 + MITM 代理归属/ fail-closed 判定 + pcap 旁路告警。

import (
	"testing"
)

func TestDeviceMITMBindingAndCaptureBridge(t *testing.T) {
	d := openTestDB(t)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM devices WHERE id='ARCH23-DEV'`)
		_, _ = d.Exec(`DELETE FROM webfuzz_task_budget WHERE task_id=92301`)
	})
	if _, err := d.RegisterDevice(k10Device(t, "ARCH23-DEV"), "operator"); err != nil {
		t.Fatal(err)
	}

	// 默认 off，无代理归属。
	b, err := d.DeviceMITMBinding("ARCH23-DEV")
	if err != nil || b.State != "off" || b.ProxyAddr != "" || b.TaskID != 0 {
		t.Fatalf("初始应 off: %+v err=%v", b, err)
	}

	// 归属桥：mitm_proxy 抓包会话带 task_id，且标记不绕过出网闸。
	if err := d.StartDeviceMITMCapture("arch23-capture-1", "ARCH23-DEV", 92301, 77); err != nil {
		t.Fatalf("StartDeviceMITMCapture: %v", err)
	}
	if err := d.SetDeviceMITMBinding("ARCH23-DEV", 77, 92301, "arch23-capture-1", "127.0.0.1:41234"); err != nil {
		t.Fatalf("SetDeviceMITMBinding: %v", err)
	}
	b, err = d.DeviceMITMBinding("ARCH23-DEV")
	if err != nil || b.State != "attached" || b.ProjectID != 77 || b.TaskID != 92301 ||
		b.CaptureID != "arch23-capture-1" || b.ProxyAddr != "127.0.0.1:41234" {
		t.Fatalf("代理归属不符: %+v err=%v", b, err)
	}
	caps, err := d.ListDeviceCaptures("ARCH23-DEV")
	if err != nil || len(caps) != 1 || caps[0].Mode != "mitm_proxy" || caps[0].EgressBypass ||
		caps[0].TaskID == nil || *caps[0].TaskID != 92301 {
		t.Fatalf("mitm_proxy 会话归属/出网闸标记不符: %+v err=%v", caps, err)
	}

	// fail-closed 判定：失败时清空代理地址，只留原因。
	if err := d.FailDeviceMITM("ARCH23-DEV", "项目代理未运行"); err != nil {
		t.Fatal(err)
	}
	b, err = d.DeviceMITMBinding("ARCH23-DEV")
	if err != nil || b.State != "failed" || b.Reason != "项目代理未运行" || b.ProxyAddr != "" || b.TaskID != 0 {
		t.Fatalf("fail-closed 状态不符: %+v err=%v", b, err)
	}
	if err := d.ClearDeviceMITMBinding("ARCH23-DEV"); err != nil {
		t.Fatal(err)
	}
	b, _ = d.DeviceMITMBinding("ARCH23-DEV")
	if b.State != "off" || b.Reason != "" {
		t.Fatalf("清理后应 off: %+v", b)
	}

	// pcap 诊断旁路：显式标注绕过出网闸 + 告警文案。
	if err := d.StartDeviceCaptureWithWarning("arch23-pcap-1", "ARCH23-DEV", nil,
		"pcap 诊断旁路绕过出网闸与范围判定，不作为流量索引入口"); err != nil {
		t.Fatalf("StartDeviceCaptureWithWarning: %v", err)
	}
	caps, err = d.ListDeviceCaptures("ARCH23-DEV")
	if err != nil || len(caps) != 2 {
		t.Fatalf("抓包会话数不符: %v %+v", err, caps)
	}
	var pcap *DeviceCapture
	for _, c := range caps {
		if c.ID == "arch23-pcap-1" {
			pcap = c
		}
	}
	if pcap == nil || pcap.Mode != "pcap_diagnostic" || !pcap.EgressBypass || pcap.DiagnosticWarning == "" {
		t.Fatalf("pcap 旁路告警/标记缺失: %+v", pcap)
	}
	if err := d.FinishDeviceCapture("arch23-pcap-1", "stopped", "/tmp/arch23.pcap"); err != nil {
		t.Fatal(err)
	}
}
