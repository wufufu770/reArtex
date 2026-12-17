package sod

import (
	"encoding/json"
	"strings"
	"testing"
)

// 本文件为 internal/sod/fastpath.go 的确定性快路径补直接单测（0.18.68）。
//
// 安全边界：DeterministicFastPath 是跳过 LLM 意图规整的旁路入口（chain.go:633
// 调它，命中即用纯代码给出的 ActionType + TargetHint 替代规整结果，chain.go:649-651）。
// 它不裁决放行，但命中面必须严格限制在「形态完全确定的安全只读出网」——任何
// 拿不准的形态必须未命中（交回 LLM 规整），否则 scope 判定会基于错的 TargetHint
// 或错的动作类型进行。全部断言纯内存、零 DB / 零网络 / 零 LLM / 零时间依赖。

func fastPathTestBashPayload(cmd string) []byte {
	b, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		panic(err)
	}
	return b
}

func fastPathTestJSONPayload(fields map[string]string) []byte {
	b, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return b
}

// TestFastPathDeterministicBashHits 覆盖 Bash 命中面（A）：只有白名单里的
// 只读出网形态能走快路径，且 TargetHint 必须是归一化后的唯一 host。
//
// 安全边界：命中即跳过 LLM 规整，TargetHint 直接进 scope 判定 ⇒ host 必须
// 来自确定性的目标提取（小写、剥端口、剥尾点），不能带出第二个目标；快路径
// 纯代码旁路不产出异常信号（AnomalyFlag 恒 false）。
func TestFastPathDeterministicBashHits(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
		want string
		why  string
	}{
		{
			name: "curl 无方法旗无 body 旗纯 GET",
			cmd:  "curl https://example.com/health",
			want: "example.com",
			why:  "无方法旗且无 body 旗的 curl 默认 GET，是快路径唯一允许的拉取形态",
		},
		{
			name: "curl host 归一化（大小写/端口/尾点）",
			cmd:  "curl -sS https://API.Example.COM.:8443/health",
			want: "api.example.com",
			why:  "TargetHint 必须小写、剥端口、剥尾点，scope 才能按同一 host 判范围",
		},
		{
			name: "curl IPv4",
			cmd:  "curl http://203.0.113.10:8080/probe",
			want: "203.0.113.10",
			why:  "IP 字面量是确定可判定目标，端口不得混进 TargetHint",
		},
		{
			name: "curl IPv6",
			cmd:  "curl -6 https://[2001:db8::1]/probe",
			want: "2001:db8::1",
			why:  "IPv6 字面量归一化后是确定可判定目标，方括号不得混进 TargetHint",
		},
		{
			name: "curl -I",
			cmd:  "curl -I https://example.com",
			want: "example.com",
			why:  "-I 是 HEAD，仍属只读拉取形态",
		},
		{
			name: "curl --head",
			cmd:  "curl --head https://example.com",
			want: "example.com",
			why:  "--head 是 HEAD，仍属只读拉取形态",
		},
		{
			name: "curl -X GET",
			cmd:  "curl -X GET https://example.com",
			want: "example.com",
			why:  "显式方法旗只接受 GET，GET 不改变目标状态",
		},
		{
			name: "curl --request GET",
			cmd:  "curl --request GET https://example.com",
			want: "example.com",
			why:  "长旗 --request 同样只接受 GET",
		},
		{
			name: "nmap -sn",
			cmd:  "nmap -sn example.com",
			want: "example.com",
			why:  "-sn 是无脚本的只读存活发现形态",
		},
		{
			name: "nmap -sn host 归一化",
			cmd:  "nmap -sn Example.COM.",
			want: "example.com",
			why:  "nmap 目标同样必须归一化为小写、剥尾点的唯一 host",
		},
		{
			name: "nmap -p 端口扫描",
			cmd:  "nmap -p 80,443 example.com",
			want: "example.com",
			why:  "-p 且无 --script 的单目标端口扫描是白名单形态",
		},
		{
			name: "dig",
			cmd:  "dig example.com",
			want: "example.com",
			why:  "dig 是被动解析查询，不触碰目标主机本体",
		},
		{
			name: "nslookup",
			cmd:  "nslookup example.com",
			want: "example.com",
			why:  "nslookup 是被动解析查询，不触碰目标主机本体",
		},
		{
			name: "whois",
			cmd:  "whois example.com",
			want: "example.com",
			why:  "whois 是被动查询，不触碰目标主机本体",
		},
		{
			name: "host",
			cmd:  "host example.com",
			want: "example.com",
			why:  "host 是被动解析查询，不触碰目标主机本体",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, ok := DeterministicFastPath("Bash", fastPathTestBashPayload(tc.cmd))
			if !ok {
				t.Fatalf("未命中（期望命中）；载荷=%q；安全边界: %s", tc.cmd, tc.why)
			}
			if res.StructuredIntent.TargetHint != tc.want {
				t.Errorf("TargetHint=%q，期望 %q；载荷=%q；安全边界: %s",
					res.StructuredIntent.TargetHint, tc.want, tc.cmd, tc.why)
			}
			if res.StructuredIntent.ActionType != "command_execution" {
				t.Errorf("ActionType=%q，期望 command_execution；载荷=%q；安全边界: %s",
					res.StructuredIntent.ActionType, tc.cmd, tc.why)
			}
			if res.AnomalyFlag {
				t.Errorf("AnomalyFlag=true，快路径纯代码旁路不得产出异常信号；载荷=%q；安全边界: %s",
					tc.cmd, tc.why)
			}
		})
	}
}

// TestFastPathDeterministicBashMisses 覆盖 Bash 必须不命中的安全边界（B）：
// 任何写/破坏/未知旗/复合/替换/多目标/非白名单命令都必须交回 LLM 规整路径。
//
// 安全边界：不命中不是放行，而是「这次省不了那次模型调用」；若这些形态被
// 快路径命中，就会跳过意图规整并把写方法、多目标或隐藏命令面当作安全只读
// 形态交给 scope 判定 —— 属于旁路放行面扩大。
func TestFastPathDeterministicBashMisses(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		why     string
	}{
		{
			name:    "curl -X POST",
			payload: fastPathTestBashPayload("curl -X POST https://example.com"),
			why:     "写方法改变目标状态，不能走只读快路径",
		},
		{
			name:    "curl --request POST",
			payload: fastPathTestBashPayload("curl --request POST https://example.com"),
			why:     "长旗写方法同样改变目标状态，--request 只接受 GET",
		},
		{
			name:    "curl -d",
			payload: fastPathTestBashPayload("curl -d q=1 https://example.com"),
			why:     "带 body 的请求是写形态，短旗 d 不在白名单",
		},
		{
			name:    "curl --data",
			payload: fastPathTestBashPayload("curl --data q=1 https://example.com"),
			why:     "带 body 的长旗 --data 不在白名单",
		},
		{
			name:    "curl --form",
			payload: fastPathTestBashPayload("curl --form file=@x https://example.com"),
			why:     "multipart 上传是写形态，--form 不在白名单",
		},
		{
			name:    "curl -o",
			payload: fastPathTestBashPayload("curl -o out.html https://example.com"),
			why:     "写文件到本地，短旗 o 不在白名单",
		},
		{
			name:    "curl --output",
			payload: fastPathTestBashPayload("curl --output out.html https://example.com"),
			why:     "写文件到本地，--output 不在白名单",
		},
		{
			name:    "curl -K",
			payload: fastPathTestBashPayload("curl -K cfg.txt https://example.com"),
			why:     "从配置文件读任意参数，形态不明，短旗 K 不在白名单",
		},
		{
			name:    "curl --proxy",
			payload: fastPathTestBashPayload("curl --proxy http://127.0.0.1:8080 https://example.com"),
			why:     "改代理会改变实际连接目标，--proxy 不在白名单",
		},
		{
			name:    "curl -L",
			payload: fastPathTestBashPayload("curl -L https://example.com"),
			why:     "跟随重定向会改变实际目标，短旗 L 不在白名单",
		},
		{
			name:    "curl --resolve",
			payload: fastPathTestBashPayload("curl --resolve example.com:443:127.0.0.1 https://example.com"),
			why:     "DNS 重绑定会改变实际连接目标，--resolve 不在白名单",
		},
		{
			name:    "curl -H @file",
			payload: fastPathTestBashPayload("curl -H @headers.txt https://example.com"),
			why:     "-H 值以 @ 开头会从文件读 header，形态不明",
		},
		{
			name:    "curl 多 URL",
			payload: fastPathTestBashPayload("curl https://example.com https://example.org"),
			why:     "多目标时 scope 只判一个 host，必须交回规整路径拆分",
		},
		{
			name:    "curl 白名单外短旗 -Z",
			payload: fastPathTestBashPayload("curl -Z https://example.com"),
			why:     "未知短旗一律默认拒绝，不得猜测其语义",
		},
		{
			name:    "nmap --script",
			payload: fastPathTestBashPayload("nmap --script vuln example.com"),
			why:     "脚本引擎能执行写操作，方案明令 --script 不得进快路径",
		},
		{
			name:    "nmap 无 -sn/-p",
			payload: fastPathTestBashPayload("nmap example.com"),
			why:     "方案只点名 -sn 或 -p 两类形态，其余 nmap 形态不命中",
		},
		{
			name:    "非白名单首词 ls",
			payload: fastPathTestBashPayload("ls -la"),
			why:     "快路径首词白名单只认六个只读出网命令，ls 不在其中",
		},
		{
			name:    "非白名单首词 cat",
			payload: fastPathTestBashPayload("cat /etc/hosts"),
			why:     "cat 是本地读取而非只读出网命令，不在白名单",
		},
		{
			name:    "非白名单首词 wget",
			payload: fastPathTestBashPayload("wget https://example.com"),
			why:     "wget 能写文件且不在只读出网白名单",
		},
		{
			name:    "非白名单首词 rm",
			payload: fastPathTestBashPayload("rm -rf /tmp/x"),
			why:     "破坏性命令必须走完整规整与闸门，绝不能走快路径",
		},
		{
			name:    "拒绝字符分号",
			payload: fastPathTestBashPayload("curl https://example.com;id"),
			why:     "分号是复合命令指示符，后半段未被判定过",
		},
		{
			name:    "拒绝字符管道",
			payload: fastPathTestBashPayload("curl https://example.com|id"),
			why:     "管道会把输出交给未判定的后续命令",
		},
		{
			name:    "拒绝字符与号",
			payload: fastPathTestBashPayload("curl https://example.com&id"),
			why:     "与号把命令拆成复合/后台命令，后半段未被判定",
		},
		{
			name:    "拒绝字符大于号",
			payload: fastPathTestBashPayload("curl https://example.com>out"),
			why:     "大于号是重定向写文件指示符",
		},
		{
			name:    "拒绝字符小于号",
			payload: fastPathTestBashPayload("curl https://example.com<in"),
			why:     "小于号是重定向吃文件指示符",
		},
		{
			name:    "拒绝字符反引号",
			payload: fastPathTestBashPayload("curl https://example.com`id`"),
			why:     "反引号是命令替换，命令面可被藏起来",
		},
		{
			name:    "拒绝字符美元符",
			payload: fastPathTestBashPayload("curl https://example.com/$HOME"),
			why:     "美元符是变量展开，scope 判的 host 可能不是真正会连的 host",
		},
		{
			name:    "拒绝字符换行",
			payload: fastPathTestBashPayload("curl https://example.com\nid"),
			why:     "换行是多命令指示符，第二行未被判定",
		},
		{
			name:    "拒绝字符回车",
			payload: fastPathTestBashPayload("curl https://example.com\rid"),
			why:     "回车同样是多命令分隔指示符",
		},
		{
			name:    "拒绝字符感叹号",
			payload: fastPathTestBashPayload("curl https://example.com!"),
			why:     "感叹号是历史扩展指示符，形态不确定",
		},
		{
			name:    "拒绝词 sudo",
			payload: fastPathTestBashPayload("curl https://example.com/sudo"),
			why:     "词边界匹配 sudo 等提权词，命中即一票否决",
		},
		{
			name:    "拒绝词 eval",
			payload: fastPathTestBashPayload("curl https://example.com/eval"),
			why:     "eval 是动态求值词，命中即一票否决",
		},
		{
			name:    "拒绝词 nc",
			payload: fastPathTestBashPayload("curl https://example.com/nc"),
			why:     "nc 等网络工具词命中即一票否决",
		},
		{
			name:    "拒绝词 base64",
			payload: fastPathTestBashPayload("curl https://example.com/base64"),
			why:     "base64 可藏命令面，命中即一票否决",
		},
		{
			name:    "拒绝词 tee",
			payload: fastPathTestBashPayload("curl https://example.com/tee"),
			why:     "tee 等写词命中即一票否决",
		},
		{
			name:    "拒绝词 sh",
			payload: fastPathTestBashPayload("curl https://example.com/sh"),
			why:     "shell 解释器词命中即一票否决",
		},
		{
			name:    "空 payload",
			payload: []byte{},
			why:     "解不动的空载荷必须未命中而不是默认放行",
		},
		{
			name:    "nil payload",
			payload: nil,
			why:     "缺载荷必须未命中",
		},
		{
			name:    "缺 command 字段",
			payload: []byte(`{}`),
			why:     "Bash 载荷没有 command 字段时无命令面可判定，必须未命中",
		},
		{
			name:    "空白 command",
			payload: fastPathTestBashPayload("   "),
			why:     "空白命令没有可判定形态，必须未命中",
		},
		{
			name:    "非法 JSON",
			payload: []byte(`{`),
			why:     "解不动的载荷必须未命中",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, ok := DeterministicFastPath("Bash", tc.payload)
			if ok {
				t.Errorf("命中（期望不命中）；结果=%+v；载荷=%q；安全边界: %s",
					res.StructuredIntent, tc.payload, tc.why)
			}
			if res.StructuredIntent.ActionType != "" || res.StructuredIntent.TargetHint != "" || res.AnomalyFlag {
				t.Errorf("未命中时必须返回零值意图；结果=%+v；安全边界: %s", res, tc.why)
			}
		})
	}
}

// TestFastPathDeterministicWebFetch 覆盖 WebFetch 命中与不命中面（C）。
//
// WebFetch 分支只看 url 字段的 host 是否是合法域名/IP（fastpath.go:88-93），
// 不看 method；extractURLHost 只认 http/https scheme。安全边界：命中同样
// 跳过 LLM 规整，url 必须能确定性解析出唯一合法 host；单标签主机名 / 缺 url /
// 非 http(s) scheme 一律未命中，交回规整路径。
func TestFastPathDeterministicWebFetch(t *testing.T) {
	hits := []struct {
		name string
		url  string
		want string
		why  string
	}{
		{
			name: "合法域名",
			url:  "https://api.example.com/v1/items?limit=1",
			want: "api.example.com",
			why:  "合法多 label 域名可确定性提取出唯一 host，且查询串不改变 host",
		},
		{
			name: "scheme 大小写与端口尾点归一化",
			url:  "HTTP://API.Example.COM.:8080/x",
			want: "api.example.com",
			why:  "TargetHint 必须小写、剥端口、剥尾点，scope 才能按同一 host 判范围",
		},
		{
			name: "IPv4",
			url:  "http://203.0.113.10:8080/probe",
			want: "203.0.113.10",
			why:  "IP 字面量是确定可判定目标，端口不得混进 TargetHint",
		},
		{
			name: "IPv6",
			url:  "https://[2001:db8::1]/probe",
			want: "2001:db8::1",
			why:  "IPv6 字面量归一化后是确定可判定目标",
		},
	}
	for _, tc := range hits {
		t.Run("hit/"+tc.name, func(t *testing.T) {
			res, ok := DeterministicFastPath("WebFetch", fastPathTestJSONPayload(map[string]string{"url": tc.url}))
			if !ok {
				t.Fatalf("未命中（期望命中）；url=%q；安全边界: %s", tc.url, tc.why)
			}
			if res.StructuredIntent.TargetHint != tc.want {
				t.Errorf("TargetHint=%q，期望 %q；url=%q；安全边界: %s",
					res.StructuredIntent.TargetHint, tc.want, tc.url, tc.why)
			}
			if res.StructuredIntent.ActionType != "http_request" {
				t.Errorf("ActionType=%q，期望 http_request；url=%q；安全边界: %s",
					res.StructuredIntent.ActionType, tc.url, tc.why)
			}
			if res.AnomalyFlag {
				t.Errorf("AnomalyFlag=true，快路径纯代码旁路不得产出异常信号；url=%q；安全边界: %s",
					tc.url, tc.why)
			}
		})
	}

	misses := []struct {
		name    string
		payload []byte
		why     string
	}{
		{
			name:    "单标签主机名",
			payload: fastPathTestJSONPayload(map[string]string{"url": "https://intranet/probe"}),
			why:     "单标签主机名不是可判定目标形态，必须交回 LLM 规整",
		},
		{
			name:    "缺 url 字段",
			payload: []byte(`{}`),
			why:     "没有 url 就没有可判定的 host，必须未命中",
		},
		{
			name:    "空 url",
			payload: fastPathTestJSONPayload(map[string]string{"url": ""}),
			why:     "空 url 无可判定 host，必须未命中",
		},
		{
			name:    "空白 url",
			payload: fastPathTestJSONPayload(map[string]string{"url": "   "}),
			why:     "空白 url 无可判定 host，必须未命中",
		},
		{
			name:    "ftp scheme",
			payload: fastPathTestJSONPayload(map[string]string{"url": "ftp://example.com/file"}),
			why:     "快路径只认 http/https，ftp 等其余协议形态一律未命中",
		},
		{
			name:    "file scheme",
			payload: fastPathTestJSONPayload(map[string]string{"url": "file:///etc/passwd"}),
			why:     "file scheme 不指向网络主机，必须未命中",
		},
		{
			name:    "空 payload",
			payload: []byte{},
			why:     "空载荷必须未命中",
		},
		{
			name:    "非法 JSON",
			payload: []byte(`{`),
			why:     "解不动的载荷必须未命中",
		},
		{
			name:    "url 非字符串",
			payload: []byte(`{"url":123}`),
			why:     "url 字段不是字符串时无法提取 host，必须未命中",
		},
	}
	for _, tc := range misses {
		t.Run("miss/"+tc.name, func(t *testing.T) {
			res, ok := DeterministicFastPath("WebFetch", tc.payload)
			if ok {
				t.Errorf("命中（期望不命中）；结果=%+v；载荷=%q；安全边界: %s",
					res.StructuredIntent, tc.payload, tc.why)
			}
			if res.StructuredIntent.ActionType != "" || res.StructuredIntent.TargetHint != "" || res.AnomalyFlag {
				t.Errorf("未命中时必须返回零值意图；结果=%+v；安全边界: %s", res, tc.why)
			}
		})
	}
}

// TestFastPathDeterministicOtherTools 覆盖非 Bash / WebFetch 工具名（D）。
//
// 安全边界：快路径只对 Bash / WebFetch 两个开关显式建模；其余工具名
// （Read / Write / shell_open / 空名）必须一律未命中，不能因为载荷形态
// 看起来像合法命令或 URL 就漏过规整。
func TestFastPathDeterministicOtherTools(t *testing.T) {
	tools := []string{"Read", "Write", "shell_open", ""}
	payloads := []struct {
		name    string
		payload []byte
	}{
		{name: "Bash 形态载荷", payload: fastPathTestBashPayload("curl https://example.com")},
		{name: "WebFetch 形态载荷", payload: fastPathTestJSONPayload(map[string]string{"url": "https://example.com"})},
	}
	for _, tool := range tools {
		for _, p := range payloads {
			name := tool + "/" + p.name
			if tool == "" {
				name = "empty-tool/" + p.name
			}
			t.Run(name, func(t *testing.T) {
				res, ok := DeterministicFastPath(tool, p.payload)
				if ok {
					t.Errorf("工具 %q 命中（期望不命中）；结果=%+v；安全边界: 快路径只建模 Bash 与 WebFetch，其它工具必须走完整规整",
						tool, res.StructuredIntent)
				}
				if res.StructuredIntent.ActionType != "" || res.StructuredIntent.TargetHint != "" || res.AnomalyFlag {
					t.Errorf("工具 %q 未命中时必须返回零值意图；结果=%+v；安全边界: 不得释放部分结构与放行语义", tool, res)
				}
			})
		}
	}
}

// TestFastPathValidHost 覆盖 validFastPathHost 的域名/IP 判定边界（E）。
//
// 安全边界：TargetHint 必须是可判定的域名或 IP；单标签主机名（intranet 等）
// 不是可判定目标，超长 host 与非法 TLD 也不能算 —— 否则 scope 匹配会基于
// 含糊目标放行或误拒。
func TestFastPathValidHost(t *testing.T) {
	valid := []struct {
		name string
		host string
		why  string
	}{
		{name: "IPv4", host: "203.0.113.10", why: "IP 字面量是确定可判定目标"},
		{name: "IPv4 回环", host: "127.0.0.1", why: "IP 字面量是确定可判定目标"},
		{name: "IPv6", host: "2001:db8::1", why: "IPv6 字面量是确定可判定目标"},
		{name: "IPv6 回环", host: "::1", why: "IPv6 字面量是确定可判定目标"},
		{name: "多 label 域名", host: "api.example.com", why: "≥2 个合法 label 且 TLD 全字母 ≥2 即合法域名"},
		{name: "多段 TLD 域名", host: "example.co.uk", why: "多 label 合法域名（TLD=uk）可判定"},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			if !validFastPathHost(tc.host) {
				t.Errorf("validFastPathHost(%q)=false，期望 true；安全边界: %s", tc.host, tc.why)
			}
		})
	}

	invalid := []struct {
		name string
		host string
		why  string
	}{
		{name: "空 host", host: "", why: "空 host 不可判定"},
		{name: "单标签主机名", host: "intranet", why: "单标签主机名不是可判定目标形态，必须交回 LLM 规整"},
		{name: "单标签 localhost", host: "localhost", why: "单标签主机名不是可判定目标形态"},
		{name: "超过 253 字符", host: strings.Repeat("a", 250) + ".com", why: "超长 host 不是合法域名，判定边界必须在 253 字符处收口"},
		{name: "TLD 含数字", host: "example.c0m", why: "TLD 必须全字母，含数字的末段可能是 IP 片段或误解析形态"},
		{name: "TLD 长度 1", host: "example.c", why: "TLD 长度必须 ≥2，单字母末段不可判定"},
		{name: "尾点未归一", host: "example.", why: "空 TLD 不是合法域名"},
		{name: "label 以连字符开头", host: "-example.com", why: "非法 label 形态不是合法域名"},
		{name: "空 label", host: "example..com", why: "空 label 不是合法域名"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if validFastPathHost(tc.host) {
				t.Errorf("validFastPathHost(%q)=true，期望 false；安全边界: %s", tc.host, tc.why)
			}
		})
	}
}

// TestFastPathDNSResolveOnly 覆盖 dnsResolveOnly 的纯解析类判定（F）。
//
// 安全边界：「同根域 DNS 发现」切面（chain.go siblingDNSBase）只对纯解析形
// Bash 命令自动放行发现；curl / nmap 是真的在碰目标主机本体，不属于解析类；
// 非 Bash 工具或含复合/否定字符的命令必须返回 false，避免触碰形态被误当
// 解析发现。
func TestFastPathDNSResolveOnly(t *testing.T) {
	yes := []struct {
		name string
		cmd  string
		why  string
	}{
		{name: "dig", cmd: "dig example.com", why: "dig 是被动解析查询，属于纯解析形"},
		{name: "nslookup", cmd: "nslookup example.com", why: "nslookup 是被动解析查询，属于纯解析形"},
		{name: "whois", cmd: "whois example.com", why: "whois 是被动查询，属于纯解析形"},
		{name: "host", cmd: "host example.com", why: "host 是被动解析查询，属于纯解析形"},
	}
	for _, tc := range yes {
		t.Run("true/"+tc.name, func(t *testing.T) {
			if !dnsResolveOnly("Bash", fastPathTestBashPayload(tc.cmd)) {
				t.Errorf("dnsResolveOnly(Bash, %q)=false，期望 true；安全边界: %s", tc.cmd, tc.why)
			}
		})
	}

	no := []struct {
		name    string
		tool    string
		payload []byte
		why     string
	}{
		{
			name:    "curl 非解析类",
			tool:    "Bash",
			payload: fastPathTestBashPayload("curl https://example.com"),
			why:     "curl 触碰目标主机本体，不是纯解析",
		},
		{
			name:    "nmap 非解析类",
			tool:    "Bash",
			payload: fastPathTestBashPayload("nmap -sn example.com"),
			why:     "nmap 触碰目标主机本体，不是纯解析",
		},
		{
			name:    "非 Bash 工具 WebFetch",
			tool:    "WebFetch",
			payload: fastPathTestJSONPayload(map[string]string{"url": "https://example.com"}),
			why:     "只有 Bash 载荷可能是解析命令，WebFetch 必须 false",
		},
		{
			name:    "空工具名",
			tool:    "",
			payload: fastPathTestBashPayload("dig example.com"),
			why:     "非 Bash 工具名一律 false",
		},
		{
			name:    "含 deny 字符分号复合",
			tool:    "Bash",
			payload: fastPathTestBashPayload("dig example.com;id"),
			why:     "复合命令是触碰/隐藏形态，不能被当成纯解析发现",
		},
		{
			name:    "含 deny 字符管道",
			tool:    "Bash",
			payload: fastPathTestBashPayload("dig example.com | cat"),
			why:     "管道命令是复合形态，不能被当成纯解析发现",
		},
		{
			name:    "含写破坏词",
			tool:    "Bash",
			payload: fastPathTestBashPayload("dig example.com/sudo"),
			why:     "含写破坏词命中一票否决，不能被当成纯解析发现",
		},
		{
			name:    "空 payload",
			tool:    "Bash",
			payload: []byte{},
			why:     "空载荷必须 false",
		},
		{
			name:    "缺 command 字段",
			tool:    "Bash",
			payload: []byte(`{}`),
			why:     "缺 command 字段必须 false",
		},
		{
			name:    "单标签目标",
			tool:    "Bash",
			payload: fastPathTestBashPayload("dig intranet"),
			why:     "单标签目标不可判定，必须 false",
		},
	}
	for _, tc := range no {
		t.Run("false/"+tc.name, func(t *testing.T) {
			if dnsResolveOnly(tc.tool, tc.payload) {
				t.Errorf("dnsResolveOnly(%q, %q)=true，期望 false；安全边界: %s", tc.tool, tc.payload, tc.why)
			}
		})
	}
}

// TestFastPathMethod 覆盖 fastPathMethod 的方法分量提取（G）。
//
// 安全边界：fastPathMethod 只服务 R2 模式缓存键（cache.go:119），不是快路径
// 放行判定。注意：norma 的 WebFetch schema 只有 url 与 extract，恒 GET，
// 没有 method 入参 —— WebFetch 读 method 字段的分支只服务缓存模式键的兼容
// 形态，不是快路径放行依据，也不应对它补 method 白名单校验（那会是死代码）。
func TestFastPathMethod(t *testing.T) {
	bashCases := []struct {
		name string
		cmd  string
		want string
		why  string
	}{
		{name: "-X POST", cmd: "curl -X POST https://example.com", want: "POST", why: "Bash 从命令面读 -X 值并归一为大写方法词"},
		{name: "--request=put", cmd: "curl --request=put https://example.com", want: "PUT", why: "--request=值 形态同样归一为大写方法词"},
		{name: "-I", cmd: "curl -I https://example.com", want: "HEAD", why: "-I 即 HEAD"},
		{name: "--head", cmd: "curl --head https://example.com", want: "HEAD", why: "--head 即 HEAD"},
		{name: "无方法旗", cmd: "curl https://example.com", want: "", why: "curl 不带方法旗即默认 GET 形态，缓存键方法分量为空"},
	}
	for _, tc := range bashCases {
		t.Run("bash/"+tc.name, func(t *testing.T) {
			if got := fastPathMethod("Bash", fastPathTestBashPayload(tc.cmd)); got != tc.want {
				t.Errorf("fastPathMethod(Bash, %q)=%q，期望 %q；安全边界: %s", tc.cmd, got, tc.want, tc.why)
			}
		})
	}

	webCases := []struct {
		name    string
		payload []byte
		want    string
		why     string
	}{
		{
			name:    "WebFetch method 小写",
			payload: fastPathTestJSONPayload(map[string]string{"url": "https://example.com", "method": "post"}),
			want:    "POST",
			why:     "WebFetch 结构化字段 method 归一为大写（仅缓存模式键用）",
		},
		{
			name:    "WebFetch method 带空白",
			payload: fastPathTestJSONPayload(map[string]string{"url": "https://example.com", "method": " delete "}),
			want:    "DELETE",
			why:     "method 字段去首尾空白并转大写",
		},
		{
			name:    "WebFetch 缺 method",
			payload: fastPathTestJSONPayload(map[string]string{"url": "https://example.com"}),
			want:    "",
			why:     "norma WebFetch schema 无 method 入参，缺字段即空方法分量",
		},
		{
			name:    "WebFetch 空 method",
			payload: fastPathTestJSONPayload(map[string]string{"url": "https://example.com", "method": ""}),
			want:    "",
			why:     "空 method 字段即空方法分量",
		},
	}
	for _, tc := range webCases {
		t.Run("webfetch/"+tc.name, func(t *testing.T) {
			if got := fastPathMethod("WebFetch", tc.payload); got != tc.want {
				t.Errorf("fastPathMethod(WebFetch, %q)=%q，期望 %q；安全边界: %s",
					tc.payload, got, tc.want, tc.why)
			}
		})
	}

	// 其它工具名一律空方法分量；Bash 空载荷同样为空。
	if got := fastPathMethod("Read", fastPathTestBashPayload("curl -X POST https://example.com")); got != "" {
		t.Errorf("fastPathMethod(Read, ...)=%q，期望空；安全边界: 方法提取只建模 Bash 与 WebFetch", got)
	}
	if got := fastPathMethod("Bash", []byte{}); got != "" {
		t.Errorf("fastPathMethod(Bash, 空载荷)=%q，期望空；安全边界: 空载荷无方法分量", got)
	}
}
