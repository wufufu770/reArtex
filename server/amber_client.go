package server

// Amber 外置记忆库接入（0.15.39，批次 J1）。
//
// 0.15.18 裁决的更新：用户提供了 Amber v0.5.0 包（117/117 全绿），裁决由
// 「不引入外部记忆库」更新为「可选组件引入」——功能开关默认关（amber_enabled
// settings 键），未部署/未开启时零行为变化；开启且服务在位时渐进接入。
//
// 信任模型（Amber v0.5.0 原生语义，零改动复用）：
//   - worker 经 REST /api/memory/write 写入 → agent 通道强制进隔离区（quarantine）；
//   - 晋升走 curator（批次 J2，观察模式起步）或人工（Amber Web UI）；
//   - worker 无晋升权限（权限矩阵硬保证——agent 通道无 review 权限）。
//
// 降级纪律（0.15.215 I-05 语义对齐，裁决折中）：开关关 = 零行为变化；开关开时
// 写失败 = **错误可观测**（记日志 + 审计链事件 + 调用方拿到 error）但**不阻塞
// 主链路**（记忆写是任务执行旁路）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// amberEnabled 读功能开关（settings 键 amber_enabled，默认 false）。
func (s *Server) amberEnabled() bool {
	if s.m == nil || s.m.pg == nil {
		return false
	}
	return s.m.pg.GetBool("amber_enabled", false)
}

// amberBaseURL 读服务地址（settings 键 amber_base_url，默认 loopback:8002）。
func (s *Server) amberBaseURL() string {
	if s.m == nil || s.m.pg == nil {
		return ""
	}
	v, _, _ := s.m.pg.GetSetting("amber_base_url")
	if strings.TrimSpace(v) == "" {
		return "http://127.0.0.1:8002"
	}
	return strings.TrimRight(v, "/")
}

// amberToken 读 worker Bearer（环境变量 AMBER_WORKER_TOKEN——worker 令牌只写
// 隔离区；key 只存环境变量）。
func (s *Server) amberToken() string {
	return strings.TrimSpace(osGetenv("AMBER_WORKER_TOKEN"))
}

// amberWrite 写一条记忆（agent 通道 → 隔离区；scope 按 reartex:<target_fp> 命名）。
// best-effort：失败只记日志。body 先过脱敏面（平台凭据形态拒绝外带——与
// evidence 脱敏同口径）。
//
// ⚠️ 0.15.41 通道修复：此前走 REST /api/memory/write + worker 令牌——但 Amber
// 的 REST 面 worker 令牌一律 403（worker 只许 /mcp），auth 开启时写入全挂。
// 改走 /mcp JSON-RPC memory_write（worker 令牌 → agent:worker → agent 通道，
// Amber 侧强制隔离区——信任模型由通道绑定，调用方无法自称 human）。
func (s *Server) amberWrite(scope, body, session string) (string, error) {
	if !s.amberEnabled() {
		return "", fmt.Errorf("amber 未启用")
	}
	if hit := sodpolicy.SensitiveHit([]byte(body)); hit != "" {
		err := fmt.Errorf("记忆正文命中敏感面（%s），拒绝外带", hit)
		s.amberAuditWriteFailure(scope, session, err)
		return "", err
	}
	rpc := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "memory_write",
			"arguments": map[string]any{
				"scope":   scope,
				"body":    body,
				"session": session,
			},
		},
	}
	buf, _ := json.Marshal(rpc)
	// AMBER-URL-GUARD-1：畸形 base_url（如 "http://[::1"）会让 NewRequest 返回
	// nil req，随后 req.Header.Set 直接 panic（scheduler 的无 recover goroutine
	// 会连带终止进程）。这里 fail-closed 返回错误并走写失败审计。
	req, err := http.NewRequest(http.MethodPost, s.amberBaseURL()+"/mcp", bytes.NewReader(buf))
	if err != nil {
		werr := fmt.Errorf("Amber 地址无效: %w", err)
		s.amberAuditWriteFailure(scope, session, werr)
		return "", werr
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := s.amberToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		s.amberAuditWriteFailure(scope, session, err)
		return "", err
	}
	defer resp.Body.Close()
	// AMBER-WRITE-HONEST-1：有界读正文，状态码与 JSON 解码/空 item_id 都按写失败
	// 处理并落 write_failed 审计，绝不把 200 HTML/空体误报成「已写入隔离区」。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		s.amberAuditWriteFailure(scope, session, err)
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("amber write HTTP %d", resp.StatusCode)
		s.amberAuditWriteFailure(scope, session, err)
		return "", err
	}
	// 结果形态：{"jsonrpc":"2.0","id":1,"result":{"item_id":"..."}} 或
	// {"jsonrpc":"2.0","id":1,"error":{"code":..,"message":".."}}。
	var out struct {
		Result struct {
			ItemID string `json:"item_id"`
		} `json:"result"`
		Err *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		s.amberAuditWriteFailure(scope, session, err)
		return "", fmt.Errorf("amber write 响应非法 JSON: %w", err)
	}
	if out.Err != nil {
		err := fmt.Errorf("amber write mcp 错误: %s", out.Err.Message)
		s.amberAuditWriteFailure(scope, session, err)
		return "", err
	}
	if out.Result.ItemID == "" {
		err := errors.New("amber write 响应缺 item_id")
		s.amberAuditWriteFailure(scope, session, err)
		return "", err
	}
	return out.Result.ItemID, nil
}

// amberAuditWriteFailure 写失败的可观测面（I-05 折中语义②之一）：审计链事件
// （哈希链，payload 只含 scope/session/错误摘要——不含记忆正文）。best-effort：
// 审计失败只记日志，不改变调用方拿到的 error。开关关的路径不经过这里
// （零行为变化纪律）。
func (s *Server) amberAuditWriteFailure(scope, session string, writeErr error) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"scope": scope, "session": session, "error": writeErr.Error(),
	})
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "amber",
		ToolName: "amber_write",
		Action:   "write_failed",
		Reason:   writeErr.Error(),
		Payload:  payload,
		Source:   "amber",
	}); err != nil {
		_ = err
	}
}

// amberSearch 检索（read 面，owner 令牌走 REST——worker 令牌在 REST 面无读
// 权限；worker 召回经 Amber 自身 inject 面 V2，不经此函数）。
func (s *Server) amberSearch(q string, k int) ([]map[string]any, error) {
	if !s.amberEnabled() {
		return nil, fmt.Errorf("amber 未启用")
	}
	body, status, err := s.amberGet("/api/memory/search?q=" + urlQueryEscape(q) + "&k=" + strconv.Itoa(k))
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("amber search HTTP %d", status)
	}
	var out struct {
		Hits []map[string]any `json:"hits"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out.Hits, nil
}

// ── 局部助手 ────────────────────────────────────────────────────────────────

func osGetenv(k string) string { return os.Getenv(k) }

func urlQueryEscape(q string) string { return url.QueryEscape(q) }
