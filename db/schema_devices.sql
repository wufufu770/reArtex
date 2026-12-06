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
    registered_at TIMESTAMPTZ NOT NULL DEFAULT now());

-- 抓包会话：capture 只记元数据与本地 pcap 路径；pcap→traffic 流量页
-- 入库需要真机 pcap 样本做解析标定，登记为 K-10 差异。
CREATE TABLE IF NOT EXISTS device_captures (
    id TEXT PRIMARY KEY,
    device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    task_id BIGINT,
    status TEXT NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'stopped', 'failed')),
    pcap_path TEXT NOT NULL DEFAULT '',
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    stopped_at TIMESTAMPTZ);
