-- K-10 设备登记（db/devices.go EnsureDevicesSchema 的幂等 DDL）。
-- 设备必须由 operator 事先登记后才能被 device_test 能力调用；platform
-- 词表闸在应用层（db.ValidDevicePlatform / device.ValidPlatform）+ 这里
-- 的 CHECK 双重把守（纵深防御，同 role_models 的做法）。
CREATE TABLE IF NOT EXISTS devices (
    id TEXT PRIMARY KEY,
    platform TEXT NOT NULL CHECK (platform IN ('android', 'ios')),
    rooted BOOLEAN NOT NULL DEFAULT FALSE,
    online BOOLEAN NOT NULL DEFAULT FALSE,
    scope TEXT NOT NULL DEFAULT '',
    os_version TEXT NOT NULL DEFAULT '',
    registered_by TEXT NOT NULL DEFAULT 'operator',
    registered_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    -- ARCH-2.3：设备 HTTP 并入同一 MITM 中心的归属/ fail-closed 判定面。
    mitm_project_id BIGINT,
    mitm_task_id BIGINT,
    mitm_capture_id TEXT NOT NULL DEFAULT '',
    mitm_proxy_addr TEXT NOT NULL DEFAULT '',
    mitm_state TEXT NOT NULL DEFAULT 'off' CHECK (mitm_state IN ('off', 'attached', 'failed')),
    mitm_reason TEXT NOT NULL DEFAULT '');

-- ARCH-2.3：老库幂等补列（CREATE TABLE IF NOT EXISTS 不会改既有表结构）。
ALTER TABLE devices ADD COLUMN IF NOT EXISTS mitm_project_id BIGINT;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS mitm_task_id BIGINT;
ALTER TABLE devices ADD COLUMN IF NOT EXISTS mitm_capture_id TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN IF NOT EXISTS mitm_proxy_addr TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN IF NOT EXISTS mitm_state TEXT NOT NULL DEFAULT 'off';
ALTER TABLE devices ADD COLUMN IF NOT EXISTS mitm_reason TEXT NOT NULL DEFAULT '';

-- 抓包会话：capture 只记元数据与本地 pcap 路径；pcap→traffic 流量页
-- 入库需要真机 pcap 样本做解析标定，登记为 K-10 差异。
-- ARCH-2.3：mode 区分 mitm_proxy（设备流量经同一 MITM 出网闸，
-- task_id 作归属桥，egress_bypass=false）与 pcap_diagnostic（设备端
-- tcpdump 诊断/取证旁路，绕过出网闸与范围判定，默认 fail-closed、显式告警）。
CREATE TABLE IF NOT EXISTS device_captures (
    id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    task_id BIGINT,
    status TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'stopped', 'failed')),
    pcap_path TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    stopped_at TIMESTAMPTZ,
    mode TEXT NOT NULL DEFAULT 'pcap_diagnostic' CHECK (mode IN ('pcap_diagnostic', 'mitm_proxy')),
    egress_bypass BOOLEAN NOT NULL DEFAULT TRUE,
    diagnostic_warning TEXT NOT NULL DEFAULT '');
ALTER TABLE device_captures ADD COLUMN IF NOT EXISTS mode TEXT NOT NULL DEFAULT 'pcap_diagnostic';
ALTER TABLE device_captures ADD COLUMN IF NOT EXISTS egress_bypass BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE device_captures ADD COLUMN IF NOT EXISTS diagnostic_warning TEXT NOT NULL DEFAULT '';
