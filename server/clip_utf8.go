package server

// clipUTF8Bytes 按 rune 安全截取到不超过 n 字节，避免劈开多字节 UTF-8
// 导致 PG 22021 / JSON 序列化错误（P3-4 / P3-25）。
func clipUTF8Bytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	runes := []rune(s)
	out := make([]rune, 0, len(runes))
	used := 0
	for _, r := range runes {
		w := len(string(r))
		if used+w > n {
			break
		}
		out = append(out, r)
		used += w
	}
	return string(out)
}
