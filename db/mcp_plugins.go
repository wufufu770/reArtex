package db

// K-03（0.15.229）MCP 插件注册表。
//
// 纪律（卡面口径）：
//   - 插件前端入口必须是站内同源相对路径：拒 http(s)://、//（协议相对外链）与
//     .. 穿越（ValidatePluginFrontendEntry 在 Save 前硬校验）——控制台内嵌挂载点
//     的 iframe 只加载本站路径，不产生任何跨域面；
//   - 插件只登记归属的 mcp_servers 行（server_id 级联删除），stdio 命令与参数
//     仍由 mcpdiscover.go 的 validateStdioCommand 白名单把关（连接期，不在本层）；
//   - 加载门前置条件=插件启用：GET /frontend 端点先查 enabled 才回入口
//     （server 层，本层只存取）。

import (
	_ "embed"
	"errors"
	"net/url"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed schema_mcp_plugins.sql
var mcpPluginsSchemaSQL string

var mcpPluginsSchemaReady sync.Map

// EnsureMCPPluginsSchema 幂等补上 mcp_plugins 表。启动期用迁移连接调用。
func (d *DB) EnsureMCPPluginsSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := mcpPluginsSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(mcpPluginsSchemaSQL); err != nil {
		return err
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	mcpPluginsSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// MCPPlugin 是一个插件注册行（自带前端页的宿主 MCP 附属面）。
type MCPPlugin struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Version       string `json:"version"`
	ServerID      int64  `json:"server_id"`      // 归属的 mcp_servers 行
	FrontendEntry string `json:"frontend_entry"` // 站内相对路径，如 /plugins/foo/index.html
	Enabled       bool   `json:"enabled"`
}

// ValidatePluginFrontendEntry 前端入口必须是站内相对路径：拒绝 http(s)://、//
// 与 .. 穿越（卡面骨架逐字语义，另拒反斜杠变体、空白与控制字符）。
func ValidatePluginFrontendEntry(entry string) error {
	e := strings.TrimSpace(entry)
	if e == "" {
		return nil // 纯后端插件允许无前端
	}
	if strings.HasPrefix(e, "http://") || strings.HasPrefix(e, "https://") ||
		strings.HasPrefix(e, "//") || strings.Contains(e, "..") ||
		strings.Contains(e, "\\") || strings.ContainsAny(e, " \t") {
		return errors.New("插件前端入口只允许站内相对路径")
	}
	// WHATWG URL 会剥离 \r/\n 等控制字符（/\n/evil.com → 外链），一律拒绝。
	for _, r := range e {
		if r < 0x20 || r == 0x7f {
			return errors.New("插件前端入口只允许站内相对路径")
		}
	}
	if !strings.HasPrefix(e, "/") {
		return errors.New("插件前端入口必须以 / 开头（站内绝对路径）")
	}
	// net/url.Parse 复核同源相对路径：无 scheme/host。
	u, err := url.Parse(e)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil {
		return errors.New("插件前端入口只允许站内相对路径")
	}
	return nil
}

// ListMCPPlugins 读全部插件（id 序）。
func (d *DB) ListMCPPlugins() ([]*MCPPlugin, error) {
	if err := d.EnsureMCPPluginsSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, name, COALESCE(version,''), COALESCE(server_id,0),
COALESCE(frontend_entry,''), enabled FROM mcp_plugins ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*MCPPlugin{}
	for rows.Next() {
		var p MCPPlugin
		if err := rows.Scan(&p.ID, &p.Name, &p.Version, &p.ServerID, &p.FrontendEntry, &p.Enabled); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// SaveMCPPlugin 按 name upsert 插件；frontend_entry 先过硬校验。
func (d *DB) SaveMCPPlugin(p *MCPPlugin) (int64, error) {
	if err := d.EnsureMCPPluginsSchema(); err != nil {
		return 0, err
	}
	if p == nil || strings.TrimSpace(p.Name) == "" {
		return 0, errors.New("插件名不能为空")
	}
	if err := ValidatePluginFrontendEntry(p.FrontendEntry); err != nil {
		return 0, err
	}
	var serverID any // 0=无宿主（纯后端插件）→ 存 NULL 才不违反外键
	if p.ServerID > 0 {
		var one int
		if err := d.QueryRow(`SELECT 1 FROM mcp_servers WHERE id=$1`, p.ServerID).Scan(&one); err != nil {
			return 0, errors.New("归属 MCP 服务器不存在")
		}
		serverID = p.ServerID
	}
	var id int64
	err := d.QueryRow(`INSERT INTO mcp_plugins(name, version, server_id, frontend_entry, enabled)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (name) DO UPDATE SET version=EXCLUDED.version, server_id=EXCLUDED.server_id,
    frontend_entry=EXCLUDED.frontend_entry, enabled=EXCLUDED.enabled
RETURNING id`, strings.TrimSpace(p.Name), p.Version, serverID, strings.TrimSpace(p.FrontendEntry), p.Enabled).Scan(&id)
	return id, err
}

// DeleteMCPPlugin 删插件行。
func (d *DB) DeleteMCPPlugin(id int64) error {
	if err := d.EnsureMCPPluginsSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`DELETE FROM mcp_plugins WHERE id=$1`, id)
	return err
}

// MCPPluginEnabled 报告某插件当前启用态（加载门的前置查询；无行=false）。
func (d *DB) MCPPluginEnabled(id int64) (bool, error) {
	if err := d.EnsureMCPPluginsSchema(); err != nil {
		return false, err
	}
	var enabled bool
	err := d.QueryRow(`SELECT enabled FROM mcp_plugins WHERE id=$1`, id).Scan(&enabled)
	if err != nil {
		return false, err
	}
	return enabled, nil
}

// MCPToolCounts 全部服务器的缓存工具数（中心页一列；缓存表未建=全零）。
func (d *DB) MCPToolCounts() (map[int64]int, error) {
	rows, err := d.Query(`SELECT server_id, count(*) FROM mcp_tools_cache GROUP BY server_id`)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
			return map[int64]int{}, nil // 缓存表尚未建（惰性 DDL）= 全零，不当失败
		}
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}
