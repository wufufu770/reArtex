package server

// WEBFUZZ-CONN-1：每次重放自建 http.Client/Transport，必须释放空闲连接。

import (
	"os"
	"strings"
	"testing"
)

func TestWebfuzzReplayClosesIdleConnections(t *testing.T) {
	b, err := os.ReadFile("webfuzz_api.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "defer client.CloseIdleConnections()") {
		t.Fatal("webfuzz 重放客户端缺少 CloseIdleConnections 释放")
	}
}
