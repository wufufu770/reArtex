package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// 第二层归一目标签名：sha256(tool_name + method + normalized_host_path)。
//
// 为什么精确签名层不够：http_probe/WebFetch/Bash 等工具把查询参数、无关头、
// 高基数路径 id 写在参数里，模型只需微调 ?ts=、换一个用户 id 或颠倒键序就能
// 让精确签名永远不同，从而对同一目标无限试探。归一目标层复用 1.1/1.2 已有的
// db.TemplatePath（/users/123 → /users/{id}）折叠高基数段，去掉 userinfo /
// query / fragment，折叠 host 大小写与默认端口，只留 method + host + 模板路径。
//
// 不能解析出目标的工具（纯本地读、纯记账等）返回空串 ⇒ 第二层不生效，
// 完全沿用第一层精确签名语义。

var (
	loopURLInText  = regexp.MustCompile(`[Aa][Hh][Tt][Tt][Pp][Ss]?://[^\s"'<>]+`)
	loopCurlMethod = regexp.MustCompile(`(?i)(?:-X|--request)[=\s]+([A-Za-z]+)`)
)

// loopTargetSignature 返回第二层签名；无法归一出目标时返回 ""。
func loopTargetSignature(tool string, input []byte) string {
	method, hostPath := loopExtractTarget(input)
	if hostPath == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(tool))
	h.Write([]byte{0})
	h.Write([]byte(strings.ToUpper(method)))
	h.Write([]byte{0})
	h.Write([]byte(hostPath))
	return hex.EncodeToString(h.Sum(nil))
}

// loopExtractTarget 从工具参数中提取 (method, normalized_host_path)。
func loopExtractTarget(input []byte) (string, string) {
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return "", ""
	}
	method := ""
	rawTarget := ""
	loopWalkTarget(v, &method, &rawTarget)
	if rawTarget == "" {
		return "", ""
	}
	if method == "" {
		method = "GET"
	}
	return method, loopNormalizeHostPath(rawTarget)
}

// loopTargetKeyRank 固定签名提取优先级：显式 method > 显式 url > path > command > 其它。
func loopTargetKeyRank(k string) int {
	switch strings.ToLower(k) {
	case "method", "http_method", "req_method":
		return 0
	case "url", "uri", "target", "endpoint", "raw_url":
		return 1
	case "path":
		return 2
	case "command", "cmd":
		return 3
	default:
		return 4
	}
}

// loopWalkTarget 递归找 URL/路径/命令与 method 字段（确定性键序）。
func loopWalkTarget(v any, method, rawTarget *string) {
	switch t := v.(type) {
	case map[string]any:
		// 固定键优先顺序，消除 Go map 随机遍历造成的 target/method 签名抖动。
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			return loopTargetKeyRank(keys[i]) < loopTargetKeyRank(keys[j]) ||
				(loopTargetKeyRank(keys[i]) == loopTargetKeyRank(keys[j]) && keys[i] < keys[j])
		})
		for _, k := range keys {
			val := t[k]
			key := strings.ToLower(k)
			s, ok := val.(string)
			switch {
			case (key == "method" || key == "http_method" || key == "req_method") && ok:
				if *method == "" {
					*method = strings.ToUpper(strings.TrimSpace(s))
				}
			case (key == "url" || key == "uri" || key == "target" || key == "endpoint" || key == "raw_url") && ok:
				if *rawTarget == "" {
					*rawTarget = s
				}
			case key == "path" && ok:
				if *rawTarget == "" && (strings.HasPrefix(s, "/") || strings.Contains(s, "://")) {
					*rawTarget = s
				}
			case (key == "command" || key == "cmd") && ok:
				if *rawTarget == "" {
					if m := loopURLInText.FindString(s); m != "" {
						*rawTarget = strings.TrimRight(m, `.,;:!)]}'"`)
					}
				}
				if *method == "" {
					if mm := loopCurlMethod.FindStringSubmatch(s); len(mm) == 2 {
						*method = strings.ToUpper(mm[1])
					}
				}
			default:
				loopWalkTarget(val, method, rawTarget)
			}
		}
	case []any:
		for _, e := range t {
			loopWalkTarget(e, method, rawTarget)
		}
	}
}

// loopNormalizeHostPath 归一 host + 模板化 path；忽略 query/fragment/userinfo。
func loopNormalizeHostPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port != "" && !((u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443")) {
		host += ":" + port
	}
	path := u.Path
	if path == "" && !strings.Contains(raw, "://") {
		path = raw
		if i := strings.IndexAny(path, "?#"); i >= 0 {
			path = path[:i]
		}
	}
	path = db.TemplatePath(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if host == "" && path == "/" {
		return ""
	}
	return host + path
}
