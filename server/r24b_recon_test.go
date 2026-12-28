package server

// S3-24B 发现 4：reconToolFor 的 agent 工具面把 ListUsableReconSources /
// buildReconClient / Search / ingestReconHits 的底层错误原文拼进 actool.Errorf，
// 表名、SQLSTATE、密钥路径随 tool_result 进入 LLM 转录。与 REST 面同口径改固定
// 文案 + 服务端日志。断言先于实现落地。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/config"
)

func r24bCallReconTool(t *testing.T, s *Server, ctx context.Context) string {
	t.Helper()
	tool := s.reconToolFor("fofa")
	if tool == nil {
		t.Fatal("缺少 fofa_search 工具")
	}
	res, err := tool.Call(ctx, json.RawMessage(`{"query":"domain=\"example.com\""}`), nil)
	if err != nil {
		t.Fatalf("工具调用异常: %v", err)
	}
	return res.Flatten()
}

func r24bAssertToolNoInternals(t *testing.T, where, got string) {
	t.Helper()
	if !strings.Contains(got, reconVerifyFailureReason) {
		t.Fatalf("%s 应返回固定脱敏文案 %q，实得 %q", where, reconVerifyFailureReason, got)
	}
	r23eAssertNoSourceInternals(t, where, got)
}

func TestR24BReconToolHidesInternals(t *testing.T) {
	t.Run("usable-source-read-error", func(t *testing.T) {
		s, pg, _, _ := r23eReconEnv(t)
		// 制造真实 PG 42P01（错误原文含表名与 SQLSTATE）。
		w4aRenameTable(t, pg, "recon_sources")
		got := r24bCallReconTool(t, s, context.Background())
		r24bAssertToolNoInternals(t, "可用源读取失败的工具结果", got)
	})
	t.Run("client-build-error", func(t *testing.T) {
		s, _, _, _ := r23eReconEnv(t)
		// 底层错误含表名与密钥路径。
		keyPath := filepath.Join(t.TempDir(), "recon_sources_42p01_missing.key")
		if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
			t.Fatal("断言前提不成立：密钥文件应不存在")
		}
		t.Setenv(config.MasterKeyFileEnv, keyPath)
		if _, err := config.MasterKey(); err == nil || !strings.Contains(err.Error(), "recon_sources") {
			t.Fatalf("断言前提不成立：底层错误应含表名，实际 %v", err)
		}
		got := r24bCallReconTool(t, s, context.Background())
		r24bAssertToolNoInternals(t, "客户端构造失败的工具结果", got)
	})
	t.Run("search-error", func(t *testing.T) {
		s, _, _, _ := r23eReconEnv(t)
		// 已取消的 ctx 让 Search 在拨号前失败：底层错误原文含端点 URL 与参数。
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := r24bCallReconTool(t, s, ctx)
		r24bAssertToolNoInternals(t, "查询失败的工具结果", got)
		for _, leak := range []string{"fofa.info", "email=", "key=", "context canceled"} {
			if strings.Contains(strings.ToLower(got), strings.ToLower(leak)) {
				t.Fatalf("查询失败工具结果泄漏 %q: %s", leak, got)
			}
		}
	})
}
