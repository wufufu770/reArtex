// K-10（0.15.236）Android/iOS 设备测试：devices 表持久化面。
//
// 边界（硬性，源自任务卡）：设备必须由 operator 事先登记（设备 id、平台、
// root/越狱状态、授权 scope），未登记设备拒绝一切能力调用；platform 词表
// 闸在应用层 + CHECK 约束双重把守（纵深防御，同 role_models 做法）。
// root/越狱是 device_test 能力的前置条件，条件不满足由服务层明确拒绝，
// 不降级偷跑——本层只如实存储申报状态。
//
// 设备 id 是 adb serial / iOS UDID 这类操作面标识，登记时不与资产表联动
// （设备不是 IP/域名资产）；授权范围写在本表 scope 字段（逗号分隔：
// "/" 开头的条目是路径前缀，其余是包名/bundle id），匹配逻辑在 device 包
// 纯函数（PathInScope/BundleInScope），服务层调用。
package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Autumn-27/artex/device"
)

//go:embed schema_devices.sql
var devicesSchemaSQL string

var devicesSchemaReady sync.Map

// ErrDeviceInvalidPlatform 是非法平台的闸门错误。
var ErrDeviceInvalidPlatform = errors.New("devices: 非法平台（只允许 android|ios）")

// ErrDeviceNotFound 是设备未登记的错误（服务层据此拒绝并记审计）。
var ErrDeviceNotFound = errors.New("devices: 设备未登记")

// ErrDeviceCaptureNotFound 是抓包会话不存在的错误（capture_stop 归属闸据此拒绝）。
var ErrDeviceCaptureNotFound = errors.New("devices: 抓包会话不存在")

// DeviceRow 是 devices 表的一行（与 device.Device 传输形态对齐，带登记元数据）。
type DeviceRow struct {
	ID           string    `json:"id"`
	Platform     string    `json:"platform"`
	Rooted       bool      `json:"rooted"`
	Online       bool      `json:"online"`
	Scope        string    `json:"scope"`
	OSVersion    string    `json:"os_version"`
	RegisteredBy string    `json:"registered_by"`
	RegisteredAt time.Time `json:"registered_at"`
}

// DeviceCapture 是一行抓包会话元数据。
type DeviceCapture struct {
	ID        string     `json:"id"`
	DeviceID  string     `json:"device_id"`
	TaskID    *int64     `json:"task_id"`
	Status    string     `json:"status"`
	PcapPath  string     `json:"pcap_path"`
	StartedAt time.Time  `json:"started_at"`
	StoppedAt *time.Time `json:"stopped_at"`
}

// ValidDevicePlatform 判平台词表（桥接层 device.ValidPlatform 的同义词）。
func ValidDevicePlatform(p string) bool { return device.ValidPlatform(p) }

// EnsureDevicesSchema 建 devices + device_captures（幂等，启动期接入 db.go）。
func (d *DB) EnsureDevicesSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := devicesSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(devicesSchemaSQL); err != nil {
		return fmt.Errorf("应用 devices schema 失败: %w", err)
	}
	devicesSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// RegisterDevice 登记一台设备（operator 面）。平台词表外的平台拒绝；
// 重复登记同 id 以 UPSERT 更新申报面（重新配对是合法操作，audit 由服务层记）。
func (d *DB) RegisterDevice(dev *device.Device, registeredBy string) (*DeviceRow, error) {
	if !ValidDevicePlatform(dev.Platform) {
		return nil, ErrDeviceInvalidPlatform
	}
	if err := d.EnsureDevicesSchema(); err != nil {
		return nil, err
	}
	_, err := d.Exec(`INSERT INTO devices(id, platform, rooted, online, scope, os_version, registered_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT (id) DO UPDATE SET platform=EXCLUDED.platform, rooted=EXCLUDED.rooted,
		  scope=EXCLUDED.scope, os_version=EXCLUDED.os_version, registered_by=EXCLUDED.registered_by`,
		dev.ID, dev.Platform, dev.Rooted, dev.Online, dev.Scope, dev.OSVersion, registeredBy)
	if err != nil {
		return nil, err
	}
	return d.GetDevice(dev.ID)
}

// GetDevice 查一台已登记设备；未登记返回 ErrDeviceNotFound（调用方的拒绝依据）。
func (d *DB) GetDevice(id string) (*DeviceRow, error) {
	row := d.QueryRow(`SELECT id, platform, rooted, online, scope, os_version, registered_by, registered_at
		FROM devices WHERE id = $1`, id)
	var r DeviceRow
	if err := row.Scan(&r.ID, &r.Platform, &r.Rooted, &r.Online, &r.Scope, &r.OSVersion,
		&r.RegisteredBy, &r.RegisteredAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDeviceNotFound
		}
		return nil, err
	}
	return &r, nil
}

// ListDevices 列出全部已登记设备（登记时间倒序）。
func (d *DB) ListDevices() ([]*DeviceRow, error) {
	rows, err := d.Query(`SELECT id, platform, rooted, online, scope, os_version, registered_by, registered_at
		FROM devices ORDER BY registered_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceRow
	for rows.Next() {
		var r DeviceRow
		if err := rows.Scan(&r.ID, &r.Platform, &r.Rooted, &r.Online, &r.Scope, &r.OSVersion,
			&r.RegisteredBy, &r.RegisteredAt); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

// DeleteDevice 撤销登记（幂等：不存在也返回 nil——撤销语义不需要 404）。
// device_captures 由 ON DELETE CASCADE 一并清理。
func (d *DB) DeleteDevice(id string) error {
	_, err := d.Exec(`DELETE FROM devices WHERE id = $1`, id)
	return err
}

// SetDeviceOnline 更新设备在线状态（桥接调用成功置 true，连接类失败置 false）。
func (d *DB) SetDeviceOnline(id string, online bool) error {
	_, err := d.Exec(`UPDATE devices SET online = $2 WHERE id = $1`, id, online)
	return err
}

// StartDeviceCapture 落一行抓包会话（status=running）。
func (d *DB) StartDeviceCapture(captureID, deviceID string, taskID *int64) error {
	if err := d.EnsureDevicesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO device_captures(id, device_id, task_id, status) VALUES ($1,$2,$3,'running')`,
		captureID, deviceID, taskID)
	return err
}

// FinishDeviceCapture 收尾一行抓包会话：status 与本地 pcap 路径。
func (d *DB) FinishDeviceCapture(captureID, status, pcapPath string) error {
	_, err := d.Exec(`UPDATE device_captures SET status=$2, pcap_path=$3, stopped_at=now() WHERE id=$1`,
		captureID, status, pcapPath)
	return err
}

// DeviceCaptureOwner 返回抓包会话所属设备 id；不存在返回 ErrDeviceCaptureNotFound。
// 供 capture_stop 在触碰桥接前校验 captureID 归属，防止跨设备停止抓包。
func (d *DB) DeviceCaptureOwner(captureID string) (string, error) {
	if err := d.EnsureDevicesSchema(); err != nil {
		return "", err
	}
	var deviceID string
	err := d.QueryRow(`SELECT device_id FROM device_captures WHERE id=$1`, captureID).Scan(&deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDeviceCaptureNotFound
	}
	return deviceID, err
}

// ListDeviceCaptures 列某设备的抓包会话（新→旧）。
func (d *DB) ListDeviceCaptures(deviceID string) ([]*DeviceCapture, error) {
	if err := d.EnsureDevicesSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, device_id, task_id, status, pcap_path, started_at, stopped_at
		FROM device_captures WHERE device_id=$1 ORDER BY started_at DESC, id`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceCapture
	for rows.Next() {
		var c DeviceCapture
		var stopped sql.NullTime
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.TaskID, &c.Status, &c.PcapPath, &c.StartedAt, &stopped); err != nil {
			return nil, err
		}
		if stopped.Valid {
			t := stopped.Time
			c.StoppedAt = &t
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}
