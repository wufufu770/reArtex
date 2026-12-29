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
	// ARCH-2.3：MITM 代理归属与 fail-closed 判定（对外可见）。
	MITMProjectID *int64 `json:"mitm_project_id,omitempty"`
	MITMTaskID    *int64 `json:"mitm_task_id,omitempty"`
	MITMCaptureID string `json:"mitm_capture_id,omitempty"`
	MITMProxyAddr string `json:"mitm_proxy_addr,omitempty"`
	MITMState     string `json:"mitm_state"`
	MITMReason    string `json:"mitm_reason,omitempty"`
}

// DeviceMITMBinding 是一台设备当前 MITM 代理归属的快照。
type DeviceMITMBinding struct {
	ProjectID int64  `json:"project_id"`
	TaskID    int64  `json:"task_id"`
	CaptureID string `json:"capture_id"`
	ProxyAddr string `json:"proxy_addr"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
}

// DeviceCapture 是一行抓包会话元数据。
type DeviceCapture struct {
	ID                string     `json:"id"`
	DeviceID          string     `json:"device_id"`
	TaskID            *int64     `json:"task_id"`
	Status            string     `json:"status"`
	PcapPath          string     `json:"pcap_path"`
	StartedAt         time.Time  `json:"started_at"`
	StoppedAt         *time.Time `json:"stopped_at"`
	Mode              string     `json:"mode"`
	EgressBypass      bool       `json:"egress_bypass"`
	DiagnosticWarning string     `json:"diagnostic_warning,omitempty"`
}

// deviceRowCols 是 GetDevice/ListDevices 共用列清单（与 scanDeviceRow 一一对应）。
const deviceRowCols = `id, platform, rooted, online, scope, os_version, registered_by, registered_at,
	mitm_project_id, mitm_task_id, mitm_capture_id, mitm_proxy_addr, mitm_state, mitm_reason`

func scanDeviceRow(row rowScanner) (*DeviceRow, error) {
	var r DeviceRow
	if err := row.Scan(&r.ID, &r.Platform, &r.Rooted, &r.Online, &r.Scope, &r.OSVersion,
		&r.RegisteredBy, &r.RegisteredAt, &r.MITMProjectID, &r.MITMTaskID,
		&r.MITMCaptureID, &r.MITMProxyAddr, &r.MITMState, &r.MITMReason); err != nil {
		return nil, err
	}
	return &r, nil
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
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(devicesSchemaSQL); err != nil {
		return fmt.Errorf("应用 devices schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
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
	if err := d.EnsureDevicesSchema(); err != nil {
		return nil, err
	}
	r, err := scanDeviceRow(d.QueryRow(`SELECT `+deviceRowCols+` FROM devices WHERE id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	return r, err
}

// ListDevices 列出全部已登记设备（登记时间倒序）。
func (d *DB) ListDevices() ([]*DeviceRow, error) {
	if err := d.EnsureDevicesSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT ` + deviceRowCols + ` FROM devices ORDER BY registered_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceRow
	for rows.Next() {
		r, err := scanDeviceRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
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

// pcapDiagnosticWarning 是设备端 tcpdump 诊断旁路的固定告警文案。
const pcapDiagnosticWarning = "pcap 诊断旁路绕过平台出网闸与范围判定、不入 traffic 索引，不得作为设备流量入口"

// StartDeviceCapture 落一行 pcap 诊断旁路会话（status=running，显式标注绕过出网闸）。
func (d *DB) StartDeviceCapture(captureID, deviceID string, taskID *int64) error {
	return d.StartDeviceCaptureWithWarning(captureID, deviceID, taskID, pcapDiagnosticWarning)
}

// StartDeviceCaptureWithWarning 落一行 pcap 诊断旁路会话并写入告警文案。
func (d *DB) StartDeviceCaptureWithWarning(captureID, deviceID string, taskID *int64, warning string) error {
	if err := d.EnsureDevicesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO device_captures(id, device_id, task_id, status, mode, egress_bypass, diagnostic_warning)
		VALUES ($1,$2,$3,'running','pcap_diagnostic',TRUE,$4)`,
		captureID, deviceID, taskID, warning)
	return err
}

// StartDeviceMITMCapture 落一行 MITM 代理归属桥会话（task_id 即归属桥，
// 流量经同一 MITM 出网闸，egress_bypass=false）。
func (d *DB) StartDeviceMITMCapture(captureID, deviceID string, taskID, projectID int64) error {
	if err := d.EnsureDevicesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO device_captures(id, device_id, task_id, status, mode, egress_bypass, diagnostic_warning)
		VALUES ($1,$2,$3,'running','mitm_proxy',FALSE,'')`, captureID, deviceID, taskID)
	_ = projectID // 项目归属记在 devices.mitm_project_id；本表以 task_id 为归属桥
	return err
}

// SetDeviceMITMBinding 记录设备已挂到平台 MITM 代理（归属 + 归属桥 capture）。
func (d *DB) SetDeviceMITMBinding(deviceID string, projectID, taskID int64, captureID, proxyAddr string) error {
	if err := d.EnsureDevicesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE devices SET mitm_project_id=$2, mitm_task_id=$3, mitm_capture_id=$4,
		mitm_proxy_addr=$5, mitm_state='attached', mitm_reason='' WHERE id=$1`,
		deviceID, projectID, taskID, captureID, proxyAddr)
	return err
}

// ReconcileAttachedDeviceMITM 启动期对账：进程内回环转发端不跨重启存活，
// 把上次进程遗留的 attached 行统一标 failed，避免设备继续指向死端口（P2-50）。
func (d *DB) ReconcileAttachedDeviceMITM(reason string) (int64, error) {
	tag, err := d.Exec(`
UPDATE devices SET mitm_state='failed', mitm_reason=$1, mitm_proxy_addr='',
       mitm_project_id=NULL, mitm_task_id=NULL
 WHERE mitm_state='attached'`, reason)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected()
}

// FailDeviceMITM 记录 MITM 代理下发的 fail-closed 判定：清空代理地址与任务归属，
// 只留原因，杜绝「失败后仍沿用旧代理配置」的旁路。
func (d *DB) FailDeviceMITM(deviceID, reason string) error {
	if err := d.EnsureDevicesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE devices SET mitm_state='failed', mitm_reason=$2, mitm_proxy_addr='',
		mitm_project_id=NULL, mitm_task_id=NULL, mitm_capture_id='' WHERE id=$1`,
		deviceID, clipDeviceReason(reason))
	return err
}

// ClearDeviceMITMBinding 撤销 MITM 代理归属。
func (d *DB) ClearDeviceMITMBinding(deviceID string) error {
	if err := d.EnsureDevicesSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`UPDATE devices SET mitm_state='off', mitm_reason='', mitm_proxy_addr='',
		mitm_project_id=NULL, mitm_task_id=NULL, mitm_capture_id='' WHERE id=$1`, deviceID)
	return err
}

// DeviceMITMBinding 读设备当前 MITM 归属与 fail-closed 判定。
func (d *DB) DeviceMITMBinding(deviceID string) (*DeviceMITMBinding, error) {
	if err := d.EnsureDevicesSchema(); err != nil {
		return nil, err
	}
	var b DeviceMITMBinding
	var projectID, taskID sql.NullInt64
	err := d.QueryRow(`SELECT mitm_project_id, mitm_task_id, mitm_capture_id, mitm_proxy_addr, mitm_state, mitm_reason
		FROM devices WHERE id=$1`, deviceID).Scan(&projectID, &taskID, &b.CaptureID, &b.ProxyAddr, &b.State, &b.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	if err != nil {
		return nil, err
	}
	if projectID.Valid {
		b.ProjectID = projectID.Int64
	}
	if taskID.Valid {
		b.TaskID = taskID.Int64
	}
	return &b, nil
}

func clipDeviceReason(s string) string {
	if len(s) > 500 {
		return s[:500] + "…"
	}
	return s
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

// DeviceCaptureMode 返回抓包会话模式（pcap_diagnostic / mitm_proxy），供
// capture_stop 拒绝把 MITM 归属会话误当 tcpdump 抓包收尾。
func (d *DB) DeviceCaptureMode(captureID string) (string, error) {
	if err := d.EnsureDevicesSchema(); err != nil {
		return "", err
	}
	var mode string
	err := d.QueryRow(`SELECT mode FROM device_captures WHERE id=$1`, captureID).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDeviceCaptureNotFound
	}
	return mode, err
}

// ListDeviceCaptures 列某设备的抓包会话（新→旧）。
func (d *DB) ListDeviceCaptures(deviceID string) ([]*DeviceCapture, error) {
	if err := d.EnsureDevicesSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, device_id, task_id, status, pcap_path, started_at, stopped_at,
		mode, egress_bypass, diagnostic_warning
		FROM device_captures WHERE device_id=$1 ORDER BY started_at DESC, id`, deviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DeviceCapture
	for rows.Next() {
		var c DeviceCapture
		var stopped sql.NullTime
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.TaskID, &c.Status, &c.PcapPath, &c.StartedAt, &stopped,
			&c.Mode, &c.EgressBypass, &c.DiagnosticWarning); err != nil {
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
