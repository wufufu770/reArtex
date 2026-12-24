package server

// TRANSPORT-LEAK-1：三处每请求新建 http.Transport 的路径必须释放空闲连接。

import (
	"os"
	"strings"
	"testing"
)

func TestPerCallTransportsReleaseIdleConnections(t *testing.T) {
	for _, f := range []string{"server_mgmt.go", "customtool.go", "recon_intel.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "CloseIdleConnections()") {
			t.Fatalf("%s 的每请求 http.Client 缺少 CloseIdleConnections 释放", f)
		}
	}
}
