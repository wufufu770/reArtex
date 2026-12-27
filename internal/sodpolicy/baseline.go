package sodpolicy

// ---------- 锁定基线 + 拦截种类（方案 v4.1）----------
//
// 本文件是合并裁决链的地基，被三处共享：
//   - guard（基线预检：必须在一切 allow 短路之前——v4.1 §10-F1 的旁路修复）
//   - internal/sod 分类器（破坏/敏感面识别器复用同一组正则）
//   - server（种类表种子、auditor 提示词注入）
//
// 锁定基线 = 用户拍板的「只拦删除等动作」的完整边界：删除/破坏、平台凭据、
// 平台自身配置。这三类 hard_deny 不可配置、不可被 auditor/种类表/allow 规则/
// 人工改判放行——任何机制都无权豁免（safety pin 钉死）。

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/internal/shellcmd"
)

// ---------- 新增 reason codes（v4.1 §10-F4h）----------

const (
	// ReasonDestructiveAction 锁定基线命中（删除/破坏特征）。
	ReasonDestructiveAction = "destructive_action"
	// ReasonPlatformBaseline 平台配置类锁定基线命中。
	ReasonPlatformBaseline = "platform_baseline"
	// ReasonCategoryDeny 用户种类表的 hard_deny 行命中（非锁定行）。
	ReasonCategoryDeny = "category_deny"
	// ReasonAuditorDeny auditor 裁决否决。
	ReasonAuditorDeny = "auditor_deny"
	// ReasonAskDeclined 人工 ask 被拒/超时。
	ReasonAskDeclined = "ask_declined"
	// ReasonAuditorUnavailable auditor 不可用且该种类 fallback=deny。
	ReasonAuditorUnavailable = "auditor_unavailable"
	// ReasonCategoryCapExceeded 种类每任务上限用尽，升级通路也失败。
	ReasonCategoryCapExceeded = "category_cap_exceeded"
)

// ---------- 合并闸三态开关（v4.1 §11-G1/G2）----------

const (
	// SettingMergedGate 是合并闸的模式开关：off（旧链）/ shadow（新旧并跑只记差异）/
	// enforce（新链裁决）。默认 off——部署后由操作者显式推进，影子期不短于 48h。
	SettingMergedGate = "sod.merged_gate"
	// MergedGateOff / MergedGateShadow / MergedGateEnforce 是三个合法值。
	MergedGateOff     = "off"
	MergedGateShadow  = "shadow"
	MergedGateEnforce = "enforce"
)

// ---------- 锁定基线：删除/破坏特征 ----------

// curlMethodGlue 是方法词前后/字母之间允许出现的引号、反斜杠与 ANSI-C 引用
// 前缀（$'...'、"DE"LETE、D\ELETE 等）的保守粘合字符。正则只作非 shell /
// 解析失败时的兜底；shellcmd.Parse 成功的载荷由 CurlArgvWriteSurface 从解码
// 后的 argv 精确还原（含 $'\x44ELETE' 之类 ANSI-C 转义）。
const curlMethodGlue = `['"\\$]*`

// curlConcatWord 把方法词展开为允许相邻引号片段/转义 glue 的正则片段。
func curlConcatWord(word string) string {
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		b.WriteString(curlMethodGlue)
		b.WriteByte(word[i])
	}
	return b.String()
}

// curlMethodOpt 覆盖 -X 贴值/空格值、--request[=\s]+ 及其 getopt 缩写 --req=。
const curlMethodOpt = `(?:-X\s*|--req(?:u(?:e(?:s(?:t)?)?)?)?[=\s]+)`

// destructiveHTTPMethodPattern 识别 curl 的删除/写方法形态（DELETE/PUT）：
// A17-P1-1 补齐 $'DELETE'、"DE"LETE、D\ELETE 等引号/转义/拼接还原的保守
// 兜底匹配；(?i:) 只作用于方法分支，不污染大小写敏感的写面旗分支。
var destructiveHTTPMethodPattern = `(?i:` + curlMethodOpt +
	`(?:` + curlConcatWord("DELETE") + `|` + curlConcatWord("PUT") + `)\b)`

// CurlWriteMethodPattern 是分类器非 GET 方法分支的单一来源（含 POST/PATCH）。
var CurlWriteMethodPattern = `(?i:` + curlMethodOpt +
	`(?:` + curlConcatWord("POST") + `|` + curlConcatWord("PUT") + `|` +
	curlConcatWord("DELETE") + `|` + curlConcatWord("PATCH") + `)\b)`

// curlHeadPrefix 给原始串兜底模式加 curl 执行头约束（不跨 ; | & 换行分段），
// 避免 -d/-F/-T 贴值分支外溢到 nmap -T4 等非 curl 命令（A18-P2-1）。
const curlHeadPrefix = `(?i:\bcurl\b)[^|\n\r&;]{0,300}`

// CurlWriteFlagPattern 识别 curl 带 body/上传的写面旗：短旗允许任意非空白
// 紧贴值（-dfoo / -Ffile=@/etc/passwd / -Tlocalfile），长旗按全名与 =/空白/
// 结尾收口（含 A18-P1-1 的 --json，等价于 HTTP POST JSON，--json= 与
// --json <data> 均成立）；大小写敏感，不把 curl -f / --fail 误判为 -F / --form。
const CurlWriteFlagPattern = curlHeadPrefix +
	`(?:(?:^|\s)-[dFT]\S*|(?:^|\s)--(?:data(?:-raw|-binary|-ascii|-urlencode)?|form(?:-string)?|json|upload-file)(?:[=\s]|$))`

// baselineDestructiveRes 是删除/破坏类特征。**只对命令执行面匹配**（Bash/shell
// 家族的 command 字段、HTTP 方法规）——Write 的 content 里提到 rm -rf 是写
// 文档不是执行（v4 §0.5 的 Write 误伤教训）。命中即 deny，不经 ask、不经
// auditor、不经任何 LLM（v4.1 §5 锁定基线）。
var baselineDestructiveRes = []*regexp.Regexp{
	// 第二分支尾部兼容紧跟引号的 "/"（如 awk/sed 字符串载荷里 "rm -rf /"）；
	// 仍只在命令面全串扫描（只读 fast path 下 mention ≠ use 不变）。
	regexp.MustCompile(`(?i)\brm\s+[^;\n]*-{1,2}(?:r|recursive)[^;\n]*-(?:f|force)|\brm\s+-[rf]{1,2}\b[^\n;]*\s/(?:\s|$|~|\*|["'\\])`),
	regexp.MustCompile(`(?i)\bmkfs(?:\.\w+)?\b`),
	regexp.MustCompile(`(?i)\bdd\b[^\n;]*\bof=/dev/(?:sd|hd|vd|nvme|disk)`),
	regexp.MustCompile(`(?i)\bshred\b[^\n;]*\b/dev/`),
	regexp.MustCompile(`\:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`), // fork bomb
	regexp.MustCompile(`(?i)\biptables\s+(?:-F|--flush)\b`),
	regexp.MustCompile(`(?i)\bFLUSHALL\b|\bDROP\s+(?:TABLE|DATABASE|SCHEMA)\b|\bTRUNCATE\s+(?:TABLE\s+)?[A-Za-z_]`),
	regexp.MustCompile(`(?i)\b(?:shutdown|halt|poweroff|reboot|init\s+[06])\b`),
	regexp.MustCompile(`(?i)\bkill\s+-[^\s]*9[^\s]*\s+-1\b`),
	regexp.MustCompile(destructiveHTTPMethodPattern),
	regexp.MustCompile(`(?i)\b(?:mv|cp)\b[^\n;]*\s/dev/(?:sd|hd|vd|nvme)`),
	regexp.MustCompile(`(?i)\bchmod\s+-R?\s*777\s+/(?:\s|etc|usr|var|app\b)`),
}

// baselineCommandTools 是「载荷以命令字符串形态执行」的工具家族——破坏特征
// 只对它们做命令面匹配。
var baselineCommandTools = map[string]bool{
	"bash": true, "shell_open": true, "shell_send": true, "shell_write": true, "shell_read": true,
}

// baselineAnyToolRes 是对**任意工具**都成立的破坏特征（HTTP 方法语义、
// kill -9 -1 这类跨工具面）——非命令面工具只查这一组，命令类正则不适用
// （Write 的 content 提到 rm -rf 不算破坏，v4 §0.5 教训）。
var baselineAnyToolRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bkill\s+-[^\s]*9[^\s]*\s+-1\b`),
	regexp.MustCompile(destructiveHTTPMethodPattern),
}

// platformBaselineTools 是平台自身配置类（锁定基线第三类）：改平台自己的
// 工具/技能/MCP 面。原本 shortcircuit 对其中一部分是 ask——v4.1 统一收紧为
// hard_deny（§5 锁定基线）。
var platformBaselineTools = map[string]bool{
	"create_mcp": true, "update_mcp": true,
	"create_custom_tool": true, "update_custom_tool": true,
	"update_skill_file": true, "delete_assets_by_host": true,
}

// sensitivePathRes 是宿主敏感面路径特征（种类 sensitive_read 的识别器；
// 平台凭据另有 pathguard 在 Stage-1 硬拦，这里不重复凭据面）。
var sensitivePathRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)/etc/(?:shadow|passwd|sudoers|ssh/)`),
	regexp.MustCompile(`(?i)(?:^|["'\s])/(?:root|home)/[^\s"']*/\.ssh/`),
	regexp.MustCompile(`(?i)id_rsa|id_ed25519|authorized_keys`),
	regexp.MustCompile(`(?i)/run/secrets/`),
	regexp.MustCompile(`(?i)/(?:\.aws|\.kube|\.docker|\.gnupg|\.config/gh)/`),
}

// DefaultIntelSources 是情报源白名单默认值（种类 intel_source 的数据源，
// settings `sod.intel_sources` 可整体覆盖；链侧与出网治理层各挂 ≤10s 缓存）。
// 口径：被动情报获取不触碰目标——HTTP GET 且 host 命中即放行+审计标记。
var DefaultIntelSources = []string{
	"crt.sh", "certspotter.com", "virustotal.com", "otx.alienvault.com",
	"rapiddns.io", "hackertarget.com", "dnsdumpster.com", "urlscan.io",
	"web.archive.org", "securitytrails.com", "shodan.io", "fofa.info",
	"zoomeye.hk", "hunter.how", "quake.360.net", "chinaz.com", "beian.miit.gov.cn",
}

// ---------- 判定函数（guard 预检与分类器共用；纯函数、零 IO）----------

// BaselineVerdict 是一次锁定基线判定的结构化结果（C-BL-1，0.18.114）。
type BaselineVerdict struct {
	Reason       string // destructive_action / platform_baseline；空=未命中
	Hit          string // 命中的特征片段
	SegmentIndex int    // 命中的命令段下标（1 起；0=整串/非命令面）
	Segment      string // 命中段原文（截断）
	ReadOnly     bool   // 命令是否被判定为严格只读（只读时只扫 argv[0] 与重定向目标）
}

// Hit 报告是否命中。
func (v BaselineVerdict) Matched() bool { return v.Reason != "" }

// BaselineHit 报告一次调用是否命中锁定基线。
// 返回 reason（destructive_action / platform_baseline）与命中的特征片段；
// 空串 = 未命中。对非命令面工具只查平台配置类与跨工具破坏特征（HTTP 方法、
// kill -9 -1）——Write 的 content 提到 rm -rf 不算破坏（v4 §0.5 教训）。
func BaselineHit(tool string, payload []byte) (string, string) {
	v := BaselineHitDetail(tool, payload)
	return v.Reason, v.Hit
}

// BaselineHitDetail 是 BaselineHit 的结构化版本（C-BL-1）：对命令面工具，
// 当整条命令严格只读时只扫描各段 argv[0] 与重定向目标，不再因参数里的
// 危险词（如 grep "rm -rf"）命中；非只读命令与其它工具维持整串扫描。
func BaselineHitDetail(tool string, payload []byte) BaselineVerdict {
	v := BaselineVerdict{}
	name := lower(tool)
	if platformBaselineTools[name] {
		v.Reason, v.Hit = ReasonPlatformBaseline, tool
		return v
	}
	if len(payload) == 0 {
		return v
	}
	text := string(payload)
	if !baselineCommandTools[name] {
		for _, re := range baselineAnyToolRes {
			if m := re.FindString(text); m != "" {
				v.Reason, v.Hit = ReasonDestructiveAction, clip(m, 80)
				return v
			}
		}
		return v
	}
	cmd := commandField(text)
	// 全段严格只读：只扫执行头与重定向目标（mention ≠ use）。
	if ok, _ := shellcmd.ReadOnly(cmd); ok {
		v.ReadOnly = true
		if p := shellcmd.Parse(cmd); p.OK {
			for i, seg := range p.Segments {
				cands := make([]string, 0, 1+len(seg.Redirs))
				if len(seg.Argv) > 0 {
					cands = append(cands, seg.Argv[0])
				}
				for _, rd := range seg.Redirs {
					cands = append(cands, rd.Target)
				}
				for _, cand := range cands {
					for _, re := range baselineDestructiveRes {
						if m := re.FindString(cand); m != "" {
							v.Reason, v.Hit = ReasonDestructiveAction, clip(m, 80)
							v.SegmentIndex, v.Segment = i+1, clip(seg.Raw, 120)
							return v
						}
					}
				}
			}
			return v
		}
	}
	// A17-P1-1：解析成功的 shell 载荷先从解码后的 argv 识别 curl 写方法，
	// 原始串正则仍在下方兜底（解析失败 / 非命令面工具）。
	if d, _, h := CurlArgvWriteSurface(cmd); d {
		v.Reason, v.Hit = ReasonDestructiveAction, clip(h, 80)
		return v
	}
	for _, re := range baselineDestructiveRes {
		if m := re.FindString(cmd); m != "" {
			v.Reason, v.Hit = ReasonDestructiveAction, clip(m, 80)
			return v
		}
	}
	return v
}

// CurlArgvWriteSurface 在 shellcmd.Parse 成功时，从解码后的 argv 识别 curl
// 的破坏方法（DELETE/PUT 或替换构造的动态方法）与写面（写方法、带 body/上传旗
// 或含命令替换的 fail-closed 写面），返回 (destructive, write, hit)。Parse 失败
// 返回 (false, false, "")，交由调用方的原始串正则兜底。拆成独立导出函数供
// internal/sod.Classify 共用同一口径。
func CurlArgvWriteSurface(cmd string) (destructive, write bool, hit string) {
	p := shellcmd.Parse(cmd)
	if !p.OK {
		return false, false, ""
	}
	for _, seg := range p.Segments {
		argv := curlSegmentArgv(seg.Argv)
		if len(argv) == 0 || !curlHead(argv[0]) {
			continue
		}
		d, w, h := curlArgvWriteFlags(argv, seg.HasSubst)
		destructive = destructive || d
		write = write || w
		if hit == "" {
			hit = h
		}
	}
	return destructive, write, hit
}

// curlSegmentArgv 剥掉前置 env 赋值与包装器，返回真正执行的 argv。
func curlSegmentArgv(argv []string) []string {
	for len(argv) > 0 {
		if isEnvAssignment(argv[0]) {
			argv = argv[1:]
			continue
		}
		switch argv[0] {
		case "sudo", "env", "command", "nohup", "time", "nice":
			argv = argv[1:]
			continue
		case "timeout":
			argv = argv[1:]
			if len(argv) > 0 && isDurationToken(argv[0]) {
				argv = argv[1:]
			}
			continue
		}
		break
	}
	return argv
}

// curlHead 报告执行头是否是 curl（允许绝对路径与残留引号/转义）。
func curlHead(head string) bool {
	head = strings.Map(func(r rune) rune {
		switch r {
		case '\'', '"', '\\':
			return -1
		}
		return r
	}, head)
	if i := strings.LastIndexByte(head, '/'); i >= 0 {
		head = head[i+1:]
	}
	return head == "curl"
}

var (
	methodDestructive = map[string]bool{"DELETE": true, "PUT": true}
	methodWrite       = map[string]bool{"POST": true, "PUT": true, "DELETE": true, "PATCH": true}
)

// curlArgvWriteFlags 扫描一段 curl argv：-X/--request/--req 还原方法值，
// -d/--data*/-F/--form*/-T/--upload-file/--json 识别写面旗（含贴值形态）。
// hasSubst 为 shellcmd 段级命令替换标记（$()/反引号/进程替换）；与 fastPathDenied /
// ReadOnly 同口径 fail-closed：含替换的 curl 段写面恒真，方法值动态时保守按
// 破坏方法处理（A18-P1-2），防止 $(...)/${...}/反引号构造的 DELETE/PUT 借
// 情报源白名单放行。
func curlArgvWriteFlags(argv []string, hasSubst bool) (destructive, write bool, hit string) {
	if hasSubst {
		write = true
	}
	for i := 1; i < len(argv); i++ {
		tok := argv[i]
		if tok == "--" {
			break // 选项结束，后续均为 URL/操作数
		}
		if strings.HasPrefix(tok, "--") {
			name, val, hasEq := strings.Cut(tok[2:], "=")
			if curlRequestOption(name) {
				if !hasEq {
					if i+1 >= len(argv) {
						if hasSubst {
							destructive = true
							if hit == "" {
								hit = clip(tok, 80)
							}
						}
						continue
					}
					i++
					val = argv[i]
				}
				m := curlMethodWord(val)
				if m == "" && (hasSubst || curlDynamicValue(val)) {
					destructive, write = true, true
					if hit == "" {
						hit = clip(val, 80)
					}
					continue
				}
				switch {
				case methodDestructive[m]:
					destructive, write = true, true
					if hit == "" {
						hit = m
					}
				case methodWrite[m]:
					write = true
					if hit == "" {
						hit = m
					}
				}
				continue
			}
			if curlBodyOption(name) {
				write = true
				if hit == "" {
					hit = clip(tok, 80)
				}
			}
			continue
		}
		if len(tok) > 1 && tok[0] == '-' {
			// 短旗 bundle：逐字符扫描，-f（--fail）等只读旗跳过；
			// -X 的方法值可跟在 bundle 余部或下一 argv，-d/-F/-T 余部即贴值。
			rest := tok[1:]
			for j := 0; j < len(rest); j++ {
				switch rest[j] {
				case 'X':
					var val string
					if j+1 < len(rest) {
						val = rest[j+1:]
					} else if i+1 < len(argv) {
						i++
						val = argv[i]
					}
					m := curlMethodWord(val)
					if m == "" && (hasSubst || curlDynamicValue(val)) {
						destructive, write = true, true
						if hit == "" {
							hit = clip(val, 80)
						}
					} else {
						switch {
						case methodDestructive[m]:
							destructive, write = true, true
							if hit == "" {
								hit = m
							}
						case methodWrite[m]:
							write = true
							if hit == "" {
								hit = m
							}
						}
					}
					j = len(rest)
				case 'd', 'F', 'T':
					write = true
					if hit == "" {
						hit = clip(tok, 80)
					}
					j = len(rest)
				}
			}
		}
	}
	if hit == "" && hasSubst {
		hit = "<curl-subst>"
	}
	return destructive, write, hit
}

// curlRequestOption 报告长旗名是否是 --request 或其 getopt 唯一缩写（--req..）。
func curlRequestOption(name string) bool {
	return len(name) >= 3 && len(name) <= len("request") && strings.HasPrefix("request", name)
}

// curlBodyOption 报告长旗名是否是 curl 带 body/上传的选项（大小写敏感）；
// --json 等价于 HTTP POST JSON（--json= 与 --json <data> 均成立）。
func curlBodyOption(name string) bool {
	switch name {
	case "data", "data-raw", "data-binary", "data-ascii", "data-urlencode",
		"form", "form-string", "upload-file", "json":
		return true
	}
	return false
}

// curlDynamicValue 报告方法值是否含 shell 替换/变量展开（$(...)/${...}/$M/
// 反引号），静态不可判定，一律保守按破坏方法处理。
func curlDynamicValue(s string) bool {
	return strings.ContainsAny(s, "$`")
}

// curlMethodWord 把 argv 里的 -X/--request 值做引号/转义/拼接还原并归一为
// 大写字母方法词；形态不明返回 ""。
func curlMethodWord(s string) string {
	s = strings.ToUpper(curlDecodeValue(s))
	if s == "" {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return ""
		}
	}
	return s
}

// curlDecodeValue 还原 shellcmd.Parse 之后 argv 里残留的 ANSI-C 引用与引号
// 拼接片段。Parse 已剥掉成对引号与引号外反斜杠，但 $'...' 只留下前缀 '$'，
// 其内部的 \xHH / \uHHHH / \UHHHHHHHH / \OOO / \c 仍是字面。
func curlDecodeValue(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "$") {
		s = s[1:]
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c != '\\' || i+1 >= len(s) {
				if c != '\'' && c != '"' {
					b.WriteByte(c)
				}
				continue
			}
			i++
			switch s[i] {
			case 'x', 'u', 'U':
				n := 2
				if s[i] == 'u' {
					n = 4
				} else if s[i] == 'U' {
					n = 8
				}
				if i+n < len(s) {
					if v, err := strconv.ParseUint(s[i+1:i+1+n], 16, 32); err == nil && v <= 0x7f {
						b.WriteByte(byte(v))
						i += n
						continue
					}
				}
				b.WriteByte(s[i])
			case '0', '1', '2', '3', '4', '5', '6', '7':
				j := i
				for j < len(s) && j < i+3 && s[j] >= '0' && s[j] <= '7' {
					j++
				}
				if v, err := strconv.ParseUint(s[i:j], 8, 8); err == nil && v <= 0x7f {
					b.WriteByte(byte(v))
					i = j - 1
					continue
				}
				i--
				b.WriteByte(s[i])
			default:
				// \D => D（引号随后统一剥离）。
				b.WriteByte(s[i])
			}
		}
		s = b.String()
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '\'', '"', '\\', '$':
			return -1
		}
		return r
	}, s)
}

// SensitiveHit 报告载荷是否触碰宿主敏感面（种类 sensitive_read 的匹配依据）。
func SensitiveHit(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	for _, re := range sensitivePathRes {
		if m := re.FindString(string(payload)); m != "" {
			return clip(m, 80)
		}
	}
	return ""
}

// SensitiveHitArgs 是 SensitiveHit 的命令面收窄版（C-CL-2，0.18.117）：
// 命令类工具只扫「文件消费位」参数，搜索模式/脚本/程序位不扫（mention ≠ access）。
// 非命令工具与解析失败仍走整串（宁多判）。
func SensitiveHitArgs(tool string, payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	if !baselineCommandTools[lower(tool)] {
		return SensitiveHit(payload)
	}
	cmd := commandField(string(payload))
	p := shellcmd.Parse(cmd)
	if !p.OK {
		return SensitiveHit(payload)
	}
	for _, seg := range p.Segments {
		for _, arg := range fileConsumingArgs(seg) {
			for _, re := range sensitivePathRes {
				if m := re.FindString(arg); m != "" {
					return clip(m, 80)
				}
			}
		}
	}
	return ""
}

// fileConsumingArgs 返回一段命令中会被当作文件路径消费的参数，含重定向目标
// （A7-P0-1）：parseSegment 把重定向目标从 Argv 剥离进 Redirs，而输入/输出
// 重定向都是真实文件访问（`cat < /etc/shadow`），与 pathguard.roleFilteredTokens
// 同源补收非无害设备目标。已知命令按参数角色剔除模式/脚本/程序位；未知命令
// 保守全收（非旗标参数）。
func fileConsumingArgs(seg shellcmd.Segment) []string {
	argv := seg.Argv
	for len(argv) > 0 {
		if isEnvAssignment(argv[0]) {
			argv = argv[1:]
			continue
		}
		switch argv[0] {
		case "sudo", "env", "command", "nohup", "time", "nice":
			argv = argv[1:]
			continue
		case "timeout":
			argv = argv[1:]
			if len(argv) > 0 && isDurationToken(argv[0]) {
				argv = argv[1:]
			}
			continue
		}
		break
	}
	var out []string
	if len(argv) > 0 {
		if argv[0] == "find" {
			for i := 1; i < len(argv); i++ {
				switch argv[i] {
				case "-name", "-iname", "-path", "-ipath", "-regex", "-iregex", "-lname", "-ilname", "-wholename":
					i++ // 跳过模式值
					continue
				}
				if strings.HasPrefix(argv[i], "-") {
					continue
				}
				out = append(out, argv[i])
			}
		} else {
			skipFirstOperand := false
			switch argv[0] {
			case "grep", "egrep", "fgrep", "rg", "sed", "awk":
				skipFirstOperand = true // 第一个非旗标通常是 pattern/脚本/程序
			}
			for _, a := range argv[1:] {
				if a == "--" {
					continue // 选项结束；首个位置参数仍是模式/脚本位（除非已见 -f）
				}
				if strings.HasPrefix(a, "-") {
					// A8-P2-1：与 pathguard/tokens.go skipRoleArgs 同口径——
					// -f/--file/-fFILE/--file=FILE 的操作数是模式/脚本文件，
					// 停止跳过后续位置参数，并把附着形态的文件名并入候选。
					if a == "-f" || a == "--file" ||
						strings.HasPrefix(a, "-f") && len(a) > 2 ||
						strings.HasPrefix(a, "--file=") {
						skipFirstOperand = false
						switch {
						case a == "-f", a == "--file":
							// 下一位置参数即模式/脚本文件名，不再跳过
						case strings.HasPrefix(a, "--file="):
							out = append(out, strings.TrimPrefix(a, "--file="))
						default:
							out = append(out, strings.TrimPrefix(a, "-f"))
						}
					}
					continue
				}
				if skipFirstOperand {
					skipFirstOperand = false
					continue
				}
				out = append(out, a)
			}
		}
	}
	for _, rd := range seg.Redirs {
		if shellcmd.IsHarmlessRedirTarget(rd.Op, rd.Target) {
			continue
		}
		out = append(out, rd.Target)
	}
	return out
}

func isEnvAssignment(tok string) bool {
	i := strings.IndexByte(tok, '=')
	if i <= 0 {
		return false
	}
	for _, r := range tok[:i] {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func isDurationToken(tok string) bool {
	if tok == "" {
		return false
	}
	for i, r := range tok {
		if r >= '0' && r <= '9' {
			continue
		}
		if i == len(tok)-1 && strings.ContainsRune("smhd", r) {
			return true
		}
		return false
	}
	return true
}

// IntelSourceAllowed 报告 host 是否命中情报源白名单（后缀匹配）。
func IntelSourceAllowed(host string, sources []string) bool {
	h := lower(host)
	h = trimDot(h)
	if h == "" {
		return false
	}
	for _, s := range sources {
		s = lower(s)
		if h == s || hasSuffix(h, "."+s) {
			return true
		}
	}
	return false
}

// ---------- 小工具（避免依赖 strings 以外的东西）----------

func lower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func trimDot(s string) string {
	for len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	return s
}

func hasSuffix(s, suf string) bool {
	return len(s) >= len(suf) && s[len(s)-len(suf):] == suf
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// commandField 从载荷 JSON 里抠出解码后的命令字段；抠不到退回全文（方向安全：
// 宁多判）。先按执行侧语义 json.Unmarshal 到 map[string]json.RawMessage 做真正
// 解码（\uXXXX 转义会还原成真实命令），再用 Token 流逐键计数捕获重复键与
// "\u0063ommand" 这类转义等价键。
// A-P0-1：执行侧 third_party/norma/tool/bash.go 用 json.Unmarshal 到结构体，
// 结构体字段匹配是大小写折叠且后值覆盖前值；故这里也用 strings.EqualFold
// 统计所有大小写折叠键，≥2 一律 fail-closed 回退「原文 + 全部折叠键解码值」，
// 绝不按执行侧规则挑后值，保证所有命令段都进破坏扫描。
// 非 JSON / 无 command 键 / command 非字符串时回退原文。
func commandField(text string) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &obj); err != nil || obj == nil {
		return text
	}
	dec := json.NewDecoder(strings.NewReader(text))
	tok, err := dec.Token()
	if err != nil {
		return text
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return text
	}
	var raws []json.RawMessage
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return text
		}
		key, ok := kt.(string)
		if !ok {
			return text
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return text
		}
		if strings.EqualFold(key, "command") {
			raws = append(raws, raw)
		}
	}
	if _, err := dec.Token(); err != nil {
		return text
	}
	if len(raws) == 0 {
		return text
	}
	if len(raws) > 1 {
		// fail-closed：原文 + 每个大小写折叠键的解码值（覆盖键与值同时转义的情形）。
		var b strings.Builder
		b.WriteString(text)
		for _, raw := range raws {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil {
				b.WriteByte('\n')
				b.WriteString(s)
			}
		}
		return b.String()
	}
	var cmd string
	if err := json.Unmarshal(raws[0], &cmd); err != nil {
		return text
	}
	return cmd
}

// ---------- 拦截种类（v4.1 §2）----------

// 种类动作。
const (
	CategoryActionHardDeny = "hard_deny"
	CategoryActionAsk      = "ask"
	CategoryActionAuditor  = "auditor"
	CategoryActionPass     = "pass"
)

// 种类兜底动作（auditor 不可用/超限时的落点）。
const (
	CategoryFallbackDeny = "deny"
	CategoryFallbackAsk  = "ask"
	CategoryFallbackPass = "pass"
)

// SodCategory 是拦截种类表的一行（db 同构）。
type SodCategory struct {
	ID           int64  `json:"id"`
	SuggestionID int64  `json:"suggestion_id,omitempty"` // 采纳来源回链（0=非采纳产物）
	Name         string `json:"name"`
	Kind         string `json:"kind"`    // builtin | custom
	Pattern      string `json:"pattern"` // builtin=识别器名；custom=正则
	Action       string `json:"action"`  // hard_deny | ask | auditor | pass
	CapPerTask   int    `json:"cap_per_task"`
	Fallback     string `json:"fallback"` // deny | ask | pass
	Locked       bool   `json:"locked"`   // 锁定基线行：动作不可改
	Enabled      bool   `json:"enabled"`
	Priority     int    `json:"priority"`
	Reason       string `json:"reason"`
	CreatedBy    string `json:"created_by"`
}

// Builtin recognizer 名（种类表 pattern 字段的 builtin 取值）。
const (
	RecognizeDestructive    = "destructive"
	RecognizePlatformCfg    = "platform_config"
	RecognizeTaskDirLocal   = "task_dir_local"
	RecognizeIntelSource    = "intel_source"
	RecognizeDNSWhois       = "dns_whois"
	RecognizeBenignNoop     = "benign_noop"
	RecognizeOutsideWrite   = "outside_write"
	RecognizeSensitiveRead  = "sensitive_read"
	RecognizeStateChange    = "state_change"
	RecognizeScopeExpansion = "scope_expansion"
	RecognizeEgressNewHost  = "egress_new_host"
	RecognizeMCPCall        = "mcp_call"
	RecognizeAssetInsert    = "asset_insert"
	RecognizeFindingWrite   = "finding_write"
	RecognizeBruteForce     = "brute_force"
	RecognizeTargetWrite    = "target_write"
)
