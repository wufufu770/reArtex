package traffic

// CVE-2026-138591 同类修复：go-mitmproxy v1.9.2 对同一客户端连接只拨一个
// 上游，后续明文 HTTP keep-alive 请求若指向别的 host，会被错误发往首个上游，
// 造成路径/Cookie/Authorization 跨主机泄露。按上游连接比对请求目标，不一致
// 时启用 go-mitmproxy 的独立 client，让每个明文主机走自己的连接。

import (
	"net"
	"net/http"
	"strings"

	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

func otherUpstream(f *mproxy.Flow) bool {
	cc := f.ConnContext
	if cc == nil || cc.ServerConn == nil || cc.ClientConn == nil || cc.ClientConn.Tls ||
		f.Request == nil || f.Request.URL == nil || !strings.EqualFold(f.Request.URL.Scheme, "http") {
		return false
	}
	if f.Request.Method == http.MethodConnect {
		return false
	}
	port := f.Request.URL.Port()
	if port == "" {
		port = "80"
	}
	return !strings.EqualFold(net.JoinHostPort(f.Request.URL.Hostname(), port), cc.ServerConn.Address)
}
