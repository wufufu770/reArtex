// K-10 devices 表持久化面测试：登记词表闸（platform CHECK + 应用层双闸）、
// UPSERT 重登记、未登记 ErrDeviceNotFound、抓包会话生命周期。
package db

import (
	"errors"
	"testing"

	"github.com/Autumn-27/artex/device"
)

func k10Device(t *testing.T, id string) *device.Device {
	t.Helper()
	return &device.Device{
		ID:        id,
		Platform:  device.PlatformAndroid,
		Rooted:    true,
		Scope:     "/data/data/com.example.app, com.example.app",
		OSVersion: "14",
	}
}

func TestDevicesCRUDAndGates(t *testing.T) {
	d := openTestDB(t)

	// 平台词表闸：应用层拒绝。
	if _, err := d.RegisterDevice(&device.Device{ID: "k10bad", Platform: "windows"}, "operator"); !errors.Is(err, ErrDeviceInvalidPlatform) {
		t.Fatalf("非法平台应 ErrDeviceInvalidPlatform，got %v", err)
	}
	// 正常登记。
	row, err := d.RegisterDevice(k10Device(t, "SERIAL-K10"), "operator")
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if row.Platform != device.PlatformAndroid || !row.Rooted || row.Online {
		t.Fatalf("登记面字段不符: %+v", row)
	}
	// UPSERT：重登记改申报面。
	up, err := d.RegisterDevice(&device.Device{ID: "SERIAL-K10", Platform: device.PlatformAndroid,
		Rooted: false, Scope: "/data/data/com.example.app", OSVersion: "15"}, "operator")
	if err != nil {
		t.Fatalf("重登记失败: %v", err)
	}
	if up.Rooted || up.OSVersion != "15" {
		t.Fatalf("重登记应更新申报面: %+v", up)
	}
	// 恢复 rooted=true 供后续断言。
	if _, err := d.RegisterDevice(k10Device(t, "SERIAL-K10"), "operator"); err != nil {
		t.Fatal(err)
	}
	// GetDevice 未登记 → ErrDeviceNotFound（服务层拒绝依据）。
	if _, err := d.GetDevice("NO-SUCH-DEVICE"); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("未登记设备应 ErrDeviceNotFound，got %v", err)
	}
	// ListDevices。
	rows, err := d.ListDevices()
	if err != nil || len(rows) != 1 {
		t.Fatalf("ListDevices: %v rows=%d", err, len(rows))
	}
	// 在线状态。
	if err := d.SetDeviceOnline("SERIAL-K10", true); err != nil {
		t.Fatal(err)
	}
	got, err := d.GetDevice("SERIAL-K10")
	if err != nil || !got.Online {
		t.Fatalf("在线状态更新失败: %v %+v", err, got)
	}
	// 抓包会话生命周期。
	if err := d.StartDeviceCapture("cap-k10", "SERIAL-K10", nil); err != nil {
		t.Fatalf("StartDeviceCapture: %v", err)
	}
	if err := d.FinishDeviceCapture("cap-k10", "stopped", "/tmp/k10.pcap"); err != nil {
		t.Fatalf("FinishDeviceCapture: %v", err)
	}
	caps, err := d.ListDeviceCaptures("SERIAL-K10")
	if err != nil || len(caps) != 1 {
		t.Fatalf("ListDeviceCaptures: %v n=%d", err, len(caps))
	}
	if caps[0].Status != "stopped" || caps[0].PcapPath != "/tmp/k10.pcap" || caps[0].StoppedAt == nil {
		t.Fatalf("抓包会话收尾字段不符: %+v", caps[0])
	}
	// F2A-8：抓包会话归属查询（capture_stop 设备归属闸的 DB 侧依据）。
	owner, err := d.DeviceCaptureOwner("cap-k10")
	if err != nil || owner != "SERIAL-K10" {
		t.Fatalf("DeviceCaptureOwner = %q, %v; want SERIAL-K10", owner, err)
	}
	if _, err := d.DeviceCaptureOwner("cap-nonexistent"); !errors.Is(err, ErrDeviceCaptureNotFound) {
		t.Fatalf("不存在抓包会话应 ErrDeviceCaptureNotFound, got %v", err)
	}
	// 级联清理：撤登记后抓包会话一并消失。
	if err := d.DeleteDevice("SERIAL-K10"); err != nil {
		t.Fatal(err)
	}
	if caps, err := d.ListDeviceCaptures("SERIAL-K10"); err != nil || len(caps) != 0 {
		t.Fatalf("撤登记后抓包会话应级联清理: %v n=%d", err, len(caps))
	}
	// 撤登记幂等。
	if err := d.DeleteDevice("SERIAL-K10"); err != nil {
		t.Fatalf("撤登记应幂等: %v", err)
	}
	// 未登记删除同样幂等成功（撤销语义不 404）。
	if err := d.DeleteDevice("NO-SUCH-DEVICE"); err != nil {
		t.Fatalf("未登记设备撤登记应幂等成功: %v", err)
	}
}

// 库侧 CHECK 是纵深防御（应用层闸被绕过时 DB 拒绝）：raw SQL 写非法平台
// 要么被 CHECK 拒（预期），要么测试显式失败。
func TestDevicesPlatformCheckBypass(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.Exec(`INSERT INTO devices(id, platform) VALUES ('k10-check', 'blackberry')`); err == nil {
		t.Fatalf("库侧 CHECK 未拦截非法平台——纵深防御失效")
	} else {
		t.Logf("库侧 CHECK 拦截了非法平台（纵深防御生效）: %v", err)
	}
}
