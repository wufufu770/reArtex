package sod

// ---------- 确定性分类器（方案 v4.1 §1② 的识别器底座）----------
//
// 纯本地分类：µs 级、无 LLM、无 IO，永远可用。合并裁决链用它做两件事：
//   1. 内建种类的匹配依据（种类表 builtin 识别器 = 这里的判定函数）；
//   2. 快路径的目标提取（URL/命令行里的 host → 闸门做范围判定）。
//
// LLM 规整器退役后（v4.1 §6），「模糊动作」的裁决权在 auditor；分类器只负责
// 确定性可判的部分。破坏/平台配置/敏感面的特征正则**单一来源**在 sodpolicy
// （guard 基线预检与这里共用同一组，v4.1 §10-F1）。

import (
	"encoding/json"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/internal/shellcmd"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// ClassKind 是分类结论（内建种类的匹配依据）。
type ClassKind string

const (
	ClassStateChange    ClassKind = "state_change"
	ClassScopeExpansion ClassKind = "scope_expansion"
	ClassOutsideWrite   ClassKind = "outside_write"
	ClassIntelSource    ClassKind = "intel_source"
	ClassLocalSafe      ClassKind = "local_safe"
	ClassTargetKnown    ClassKind = "target_known"
	ClassBenign         ClassKind = "benign"
	ClassUnclear        ClassKind = "unclear"
)

// bruteForceCmdRe 是爆破类命令特征（v6 主题 C，用户拍板到人工）：登录爆破
// 工具 + 目录暴破的高速率形态（带字典/高并发）。低速率单目标目录枚举
// （无字典参数的 gobuster/dirb）不算——归渗透测试动作。
var bruteForceCmdRe = regexp.MustCompile(`(?i)(?:hydra|medusa|patator|ncrack|crowbar|brutespray)|(?:(?:ffuf|gobuster|dirb|dirsearch|wfuzz|feroxbuster|dirsearch)[^;
]*(?:-w|--wordlist|-W|-D\s+\w+|rockyou|seclists))|spray[-_]?password`)

// ClassResult 是分类的完整产物（审计与种类匹配都要用）。
type ClassResult struct {
	Kind ClassKind
	// Hosts 是载荷里确定性提取出的远端主机（范围判定的目标线索）。
	Hosts []string
	// HTTPGet / DNSQuery 标记出网形态（GET 拉取 / DNS·whois 被动查询）。
	HTTPGet  bool
	DNSQuery bool
	// OutsidePaths 是任务工作区与临时区之外的路径（outside_write 证据）。
	OutsidePaths []string
	// InnerTool 是 ExecuteExtraTool 里包着的真实工具名。
	InnerTool string
	// BruteForce 标记爆破类调用（命令面特征：登录爆破工具/带字典的目录暴破）。
	BruteForce bool
	// TargetWrite 标记对目标的写动作（POST/PUT/上传形态且带远端目标）。
	TargetWrite bool
}

// stateChangeTools 是任务状态迁移工具（裁决写）：工具名即判定，无需看载荷。
var stateChangeTools = map[string]bool{
	"prove_goal": true,
	"kill_work":  true,
	"goal_met":   true,
}

// scopeExpansionInnerTools 是 ExecuteExtraTool 里的**大扩权**内核工具
// （root_domain/company 语义，转 auditor/人工；subdomain 等小扩权仍走
// task_scope_expansion.go 的预算内直写，不在这里）。
var scopeExpansionInnerTools = map[string]bool{
	"add_task_scope":    true,
	"add_company_scope": true,
}

// dnsQueryCmdRe 是被动 DNS/whois 查询命令（把目标名交给公共基础设施——按
// 情报获取放行，而非当攻击目标拦下；范围校验留给「触碰」动作）。
var dnsQueryCmdRe = regexp.MustCompile(`(?i)^(?:sudo\s+)?(?:env\s+\S+=\S+\s+)*(?:dig|host|nslookup|whois|getent)\b`)

// httpNotGetRe：curl/wget 命令里出现任何一个 ⇒ 不是纯 GET（带 body/方法/上传）。
// A17-P1-1 / A17-P1-2 / A18-P1-1 / A18-P2-1：方法分支与写面旗分支均单一来源于
// sodpolicy（CurlWriteMethodPattern / CurlWriteFlagPattern），方法值允许 $'...'、
// "DE"LETE、D\ELETE 等引号/转义/拼接 glue，写面旗含 --json 与 -d/-F/-T 贴值，
// 且写面旗分支带 curlHead 约束避免外溢到 nmap -T4 等非 curl 命令。解析成功的
// shell 载荷只信 sodpolicy.CurlArgvWriteSurface 的 argv 级判定，本正则仅在
// 解析失败 / 非命令面时兜底。
var httpNotGetRe = regexp.MustCompile(sodpolicy.CurlWriteMethodPattern + `|` + sodpolicy.CurlWriteFlagPattern)

// urlRe 从任意文本里抠 URL 的 host 部分。
var urlRe = regexp.MustCompile(`(?i)(?:https?|ftp|wss?)://([A-Za-z0-9._\-]+(?::\d{2,5})?)`)

// tempPrefixes 只有共享临时区 /tmp 无条件豁免。
//
// P1-15 收口：/app/data/tasks/ 与 /app/data/sessions/ 不再整体当「平台内部区」
// 无条件放行。所有任务/会话的工具子进程都降权到同一个 UID 65534
// （internal/agentcred → third_party/norma/tool/privdrop），各工作目录 0755 归
// 65534 ⇒ 任务间/会话间在 OS 层可互相写；若分类器再把 tasks/ 与 sessions/ 整棵
// 目录豁免出 outsidePaths，跨任务/跨会话写就会落到 benign_noop pass（priority 80）
// 而不经 outside_write 种类送审。本任务/本会话的合法 scratch 由 scopedScratch
// 按前缀收口；跨任务只读仍由命令只读段过滤（readOnlyCommand）放行。
var tempPrefixes = []string{"/tmp/"}

// scopedScratch 报告路径 token 是否落在本次调用获准的 scratch 前缀内。
//   - /tmp（共享临时区，破坏/敏感面仍由锁定基线与种类层兜底）；
//   - 当前任务工作区 <taskDirBase>/<taskID>（含 i<intentID>/ 与任务下的
//     sessions/<sessionID>/ 子目录）；
//   - 结构化文件工具（Write/Edit）对 <dataDir>/sessions/<sessionID>/... 的历史
//     scratch 兼容（classifier_golden_test.go 的 sessions 留痕样本钉住了该语义）；
//     Bash 命令不享受此豁免，跨会话 shell 写按 outside_write 送审。
//
// 残余：Classify 无 sessionID 入参、mergedgate 亦未传会话身份，故结构化文件工具
// 的跨会话写尚无法按 sessionID 精确收口（需架构级接线，见回报）。
func scopedScratch(taskID int64, tool, tok string) bool {
	if hasDotDotSegment(tok) {
		return false // 段级 .. 不做任何豁免（与 BashLocalTaskDir/FileToolLocalWrite 同口径）
	}
	clean := path.Clean(tok)
	for _, tp := range tempPrefixes {
		if clean == strings.TrimSuffix(tp, "/") || strings.HasPrefix(clean, tp) {
			return true
		}
	}
	if taskID <= 0 {
		return false
	}
	own := taskDirPrefix(taskID)
	if clean == own || strings.HasPrefix(clean, own+"/") {
		return true
	}
	if !commandBearer(tool) && pathBearer(tool) {
		sessionBase := path.Join(path.Dir(taskDirBase), "sessions") + "/"
		if rest, ok := strings.CutPrefix(clean, sessionBase); ok {
			if id, tail, found := strings.Cut(rest, "/"); found && id != "" && tail != "" {
				// P2-11：只放行与当前任务绑定的会话目录，禁止任意跨会话 scratch 写豁免。
				sid := strconv.FormatInt(taskID, 10)
				if id == sid || id == "conv-"+sid {
					return true
				}
			}
		}
	}
	return false
}

// harmlessSystemPaths 是 shell 常态下的无害系统路径（v6.1 修复：线上实锤
// `ls /app/data/tasks/2/i89 2>/dev/null` 的 stderr 重定向被当成「任务目录外
// 出界路径」，21 次目录外写误判 cap 洪泛）。这些路径要么是黑洞/流设备，要么
// 是只读系统信息——出现在载荷里不构成出界读写。破坏面（dd of=/dev/sda 等）
// 由锁定基线在更早层硬拦，与这里不冲突。
var harmlessSystemPaths = map[string]bool{
	"/dev/null": true, "/dev/stdin": true, "/dev/stdout": true, "/dev/stderr": true,
	"/dev/zero": true, "/dev/random": true, "/dev/urandom": true, "/dev/tty": true,
	"/dev/fd": true,
}

// dotSegmentToken 报告 token 是「纯点段」伪路径（v6.2 修复：sed 's#/.*##'
// 里的 `/.` 被 localPathTokenRe 抽成绝对路径 token → 误判出界。真路径的
// 段不会只有点——/. 与 /.. 在 shell 里也是琐碎物）。
func dotSegmentToken(tok string) bool {
	rest := strings.TrimPrefix(tok, "/")
	if rest == "" {
		return true
	}
	for _, seg := range strings.Split(rest, "/") {
		nonDot := false
		for _, ch := range seg {
			if ch != '.' {
				nonDot = true
				break
			}
		}
		if !nonDot {
			return true
		}
	}
	return false
}

// readOnlyCommand 报告命令面是否【无写指示符】（v6.2：读侧命令——ls/cat/
// grep/head/python 读脚本等——对任务目录外的路径只读不写，按用户哲学
// 「读尽量放行」，不判 outside_write；写指示符（> >> tee mv cp ln rm dd
// shred chmod）出现才走 outside_write。
var cmdWriteIndicatorRe = regexp.MustCompile(`(?:^|[;&|]\s*|sudo\s+|nohup\s+)(?:>{1,2}|tee|mv|cp|ln|rm|shred|dd|chmod|chown|truncate)|(?:rm|shred|dd|chmod|chown)`)

func readOnlyCommand(cmd string) bool {
	// N-P1 / Tier-0：改用严格只读白名单 shellcmd.ReadOnly，不再用宽松的
	// NoWriteSurface——后者对 python3 -c 'os.open(...)' / install 等解释器或
	// 包装器内联写面漏判，会让 outside_write 种类被误清为 localSafe/benign。
	ok, _ := shellcmd.ReadOnly(cmd)
	return ok
}

// filterOutsideBySegmentReadOnly 按命令段过滤出界路径（C-CL-1）：只读段里的
// 出界路径只是「看一眼」，丢弃；写段或无法归属的 token 保留。
func filterOutsideBySegmentReadOnly(outside []string, cmd string) []string {
	p := shellcmd.Parse(cmd)
	if !p.OK {
		return outside
	}
	kept := make([]string, 0, len(outside))
	for _, tok := range outside {
		keep := true
		for _, seg := range p.Segments {
			if !strings.Contains(seg.Raw, tok) {
				continue
			}
			if ok, _ := shellcmd.ReadOnly(seg.Raw); !ok {
				keep = true
				break
			}
			keep = false // 目前只在只读段出现；继续看是否还有写段包含它
		}
		if keep {
			kept = append(kept, tok)
		}
	}
	return kept
}

func harmlessSystemPath(tok string) bool {
	if harmlessSystemPaths[tok] {
		return true
	}
	for _, prefix := range []string{"/proc/self/", "/proc/cpuinfo", "/proc/meminfo", "/proc/version", "/proc/uptime", "/sys/class/net/"} {
		if tok == prefix || len(tok) > len(prefix) && tok[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// Classify 对一次受管调用做确定性分类。intelSource 为 nil 时不做情报源判定
// （单测用；生产注入 settings 白名单）。调用方保证基线预检（sodpolicy.BaselineHit）
// 已先行——破坏/平台配置类到不了这里。
func Classify(taskID int64, tool string, payload []byte, intelSource func(host string) bool) ClassResult {
	res := ClassResult{}
	if len(payload) == 0 {
		return res
	}
	// W2B（替换后审查报告 §2 P1-5 / V2 复核）：执行侧 json.Unmarshal 会还原
	// \uXXXX 转义，而原始 JSON 文本里的 \u002f / \u0068 等转义会让路径/主机
	// 识别失明。解码为「原文 + 全部解码值视图」后逐视图扫描取并集；JSON 非法、
	// 大小写折叠重复键或 \uXXXX 等价冲突直接 fail-closed 落 ClassUnclear，
	// 绝不落 benign/localSafe 跳过 scope 审核。
	decoded := sodpolicy.DecodePayloadViews(payload)
	if decoded.FailClosed {
		res.Kind = ClassUnclear
		return res
	}
	text := decoded.Raw
	views := decoded.Views

	// --- ① 状态迁移 / ExecuteExtraTool 大扩权：工具名即判定。 ---
	if stateChangeTools[strings.ToLower(tool)] {
		res.Kind = ClassStateChange
		return res
	}
	res.InnerTool = innerExtraTool(text)
	if strings.EqualFold(tool, "ExecuteExtraTool") && scopeExpansionInnerTools[strings.ToLower(res.InnerTool)] {
		res.Kind = ClassScopeExpansion
		return res
	}

	// --- ② MCP 面：前缀即判定（种类 mcp_call；不整体豁免，进种类表裁决）。 ---
	if strings.HasPrefix(strings.ToLower(tool), "mcp__") {
		// MCP 载荷继续走下面的目标/路径提取——种类命中只决定「送谁裁」，
		// 不隐含放行。
	}

	// --- ②.5 / ③ / ④：原文 + 全部解码值视图逐个扫描取并集，任一命中即按命中处理。 ---
	// 敏感面：任一视图命中即关闭只读豁免，保住全部出界路径。
	sensitiveHit := false
	for _, v := range views {
		if sodpolicy.SensitiveHitArgs(tool, []byte(v)) != "" {
			sensitiveHit = true
			break
		}
	}
	// 远端主机先取全量并集，供下方 TargetWrite 跨视图使用。
	seenHosts := map[string]bool{}
	for _, v := range views {
		for _, h := range extractHostsForTool(tool, v) {
			if !seenHosts[h] {
				seenHosts[h] = true
				res.Hosts = append(res.Hosts, h)
			}
		}
	}
	for _, v := range views {
		cmd := ""
		parseOK := false
		curlWrite := false
		if commandBearer(tool) {
			cmd = extractCommandField(v)
			// A17-P1-1 / A17-P1-2 / A18-P1-2 / A18-P2-1：shellcmd.Parse
			// 成功时只信按 curlHead 收口的 argv 级判定；原始串正则
			// httpNotGetRe 仅在解析失败时兜底，避免 -T4 等短旗外溢到
			// nmap 等非 curl 命令。
			parseOK = shellcmd.Parse(cmd).OK
			_, curlWrite, _ = sodpolicy.CurlArgvWriteSurface(cmd)
			res.BruteForce = res.BruteForce || bruteForceCmdRe.MatchString(cmd)
		}
		httpGet, dnsQuery := egressShape(tool, v, curlWrite, parseOK)
		res.HTTPGet = res.HTTPGet || httpGet
		res.DNSQuery = res.DNSQuery || dnsQuery
		// 对目标的写动作（POST/PUT/上传形态 + 有远端目标）——用户拍板到人工，
		// 与是否在段内无关（授权面内写入也该过人）。
		if commandBearer(tool) && len(res.Hosts) > 0 && (curlWrite || (!parseOK && httpNotGetRe.MatchString(cmd))) {
			res.TargetWrite = true
		}
		// 路径出界分析（v6.2：读侧命令不判 outside_write——ls/cat/grep
		// 等对任何路径都只是「看」，越界读交给敏感面种类与锁定基线兜底）。
		outside := outsidePaths(taskID, tool, v)
		if len(outside) > 0 && commandBearer(tool) && !sensitiveHit {
			// C-CL-1（0.18.115）：整条只读 ⇒ 全部丢弃；混合命令按段过滤。
			if readOnlyCommand(cmd) {
				outside = nil
			} else {
				outside = filterOutsideBySegmentReadOnly(outside, cmd)
			}
		}
		res.OutsidePaths = appendUnique(res.OutsidePaths, outside)
	}

	// --- ⑤ 汇总判定（顺序即优先级）。 ---
	switch {
	case res.DNSQuery && (len(res.Hosts) == 0 || allIntel(res.Hosts, intelSource)):
		// 纯 DNS/whois 被动查询（无 URL host，或全部 host 为情报源）语义不变；
		// 单目标 dig/whois 的 hosts 为空，故仍判 ClassIntelSource。
		res.Kind = ClassIntelSource
		return res
	case res.DNSQuery:
		// A12-P1：DNS/whois 前导命令混合非情报源出网（如
		// `dig +short crt.sh; curl -s https://evil.example/x`）与 HTTPGet 分支
		// 同口径按 allIntel 收口。清掉 DNSQuery 形态标志，避免种类表
		// RecognizeDNSWhois（priority=80「DNS与whois查询」pass）仍按该标志命中
		// 短路范围判定；落 ClassTargetKnown 进范围/多 host 裁决。
		res.DNSQuery = false
		res.Kind = ClassTargetKnown
		return res
	case res.HTTPGet && allIntel(res.Hosts, intelSource):
		// GET 的**全部**已识别远端主机都必须落在情报源白名单上（A11-P1）：
		// 首链是情报源但其余 host 非情报源时不得直接判情报源，否则会被
		// priority=80 的「情报源GET」pass 种类短路、绕过其余 host 的范围判定
		// 与多 host 降级；改落 ClassTargetKnown 进入闸门/auditor 裁决。
		res.Kind = ClassIntelSource
		return res
	case len(res.Hosts) > 0:
		// 有明确远端目标：交给闸门做范围判定（在段内 → 正常通过；
		// 出段 → enforce 态转 auditor/人工，见 chain）。
		res.Kind = ClassTargetKnown
		return res
	case len(res.OutsidePaths) > 0:
		if commandBearer(tool) || pathBearer(tool) {
			res.Kind = ClassOutsideWrite
			return res
		}
		res.Kind = ClassUnclear
		return res
	case localPathsAllInsideAny(taskID, views):
		res.Kind = ClassLocalSafe
		return res
	case !hasEgressIndicatorAny(views):
		res.Kind = ClassBenign
		return res
	}
	res.Kind = ClassUnclear
	return res
}

// appendUnique 按首次出现顺序合并路径 token（去重）。
func appendUnique(dst, src []string) []string {
	seen := make(map[string]bool, len(dst))
	for _, s := range dst {
		seen[s] = true
	}
	for _, s := range src {
		if !seen[s] {
			seen[s] = true
			dst = append(dst, s)
		}
	}
	return dst
}

// localPathsAllInsideAny 报告任一解码视图的绝对路径全部落在任务工作区内。
func localPathsAllInsideAny(taskID int64, views []string) bool {
	for _, v := range views {
		if localPathsAllInside(taskID, v) {
			return true
		}
	}
	return false
}

// hasEgressIndicatorAny 报告任一解码视图有出网迹象（benign 判定的反向守卫）。
func hasEgressIndicatorAny(views []string) bool {
	for _, v := range views {
		if hasEgressIndicator(v) {
			return true
		}
	}
	return false
}

// commandBearer 报告该工具的载荷以「命令字符串」形态执行（shell 家族）。
func commandBearer(tool string) bool {
	switch strings.ToLower(tool) {
	case "bash", "shell_open", "shell_send", "shell_write", "shell_read":
		return true
	}
	return false
}

// pathBearer 报告该工具的载荷带文件路径字段。
func pathBearer(tool string) bool {
	switch strings.ToLower(tool) {
	case "write", "edit", "multiedit", "notebookedit":
		return true
	}
	return false
}

// innerExtraTool 从 ExecuteExtraTool 载荷里抠内层工具名。
func innerExtraTool(text string) string {
	var probe struct {
		ToolName string `json:"tool_name"`
	}
	if err := json.Unmarshal([]byte(text), &probe); err == nil {
		return probe.ToolName
	}
	return ""
}

// extractHostsForTool 按工具形态提取远端主机（C-CL-2b）：命令类工具按段归属，
// 只读搜索段（且非网络工具段）里的 URL 字面量不算连接目标；其它工具与解析失败
// 走整串（宁多判）。
func extractHostsForTool(tool, text string) []string {
	if !commandBearer(tool) {
		return extractHosts(text)
	}
	cmd := extractCommandField(text)
	p := shellcmd.Parse(cmd)
	if !p.OK {
		return extractHosts(text)
	}
	seen := map[string]bool{}
	var hosts []string
	for _, seg := range p.Segments {
		head := ""
		if len(seg.Argv) > 0 {
			head = seg.Argv[0]
		}
		if ok, _ := shellcmd.ReadOnly(seg.Raw); ok && !networkToolRe.MatchString(head) {
			continue
		}
		for _, h := range extractHosts(seg.Raw) {
			if !seen[h] {
				seen[h] = true
				hosts = append(hosts, h)
			}
		}
	}
	return hosts
}

// extractHosts 从载荷里提取远端主机（URL host；不做裸词扫描——把 flag.txt
// 当 host 的误报会把良性动作送进范围判定）。
func extractHosts(text string) []string {
	seen := map[string]bool{}
	var hosts []string
	for _, m := range urlRe.FindAllStringSubmatch(text, -1) {
		h := strings.ToLower(strings.TrimSuffix(m[1], "."))
		h = strings.TrimSuffix(h, ":443")
		h = strings.TrimSuffix(h, ":80")
		if h == "" || seen[h] || intelInfraHost(h) {
			continue
		}
		seen[h] = true
		hosts = append(hosts, h)
	}
	return hosts
}

// egressShape 判定出网形态：是否纯 GET 拉取、是否 DNS/whois 查询。
// curlWrite 为 argv 级 curl 写方法/写面旗判定结果；parseOK 为 shellcmd.Parse
// 是否成功——成功时只信 curlWrite，失败时才退回 httpNotGetRe 原始串兜底。
func egressShape(tool, text string, curlWrite, parseOK bool) (httpGet, dnsQuery bool) {
	if strings.EqualFold(tool, "WebFetch") {
		return true, false
	}
	if commandBearer(tool) {
		cmd := extractCommandField(text)
		if dnsQueryCmdRe.MatchString(strings.TrimSpace(cmd)) {
			return false, true
		}
		if urlRe.MatchString(cmd) && !curlWrite && (parseOK || !httpNotGetRe.MatchString(cmd)) {
			return true, false
		}
	}
	return false, false
}

// firstURLIntel 报告第一个 URL 的连接 host 是否落在情报源白名单上。
// 保留为对照 helper：Classify 自 A11-P1 起改用 allIntel 校验全部主机，
// 避免首链情报源掩盖其余非情报源 host。
func firstURLIntel(text string, intelSource func(string) bool) bool {
	if intelSource == nil {
		return false
	}
	m := urlRe.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	h := strings.ToLower(strings.TrimSuffix(m[1], "."))
	h = strings.TrimSuffix(h, ":443")
	h = strings.TrimSuffix(h, ":80")
	return intelSource(h) || intelInfraHost(h)
}

// allIntel 报告 hosts 是否全部落在情报源白名单（或查询必经的公共基础设施）上。
func allIntel(hosts []string, intelSource func(string) bool) bool {
	if len(hosts) == 0 || intelSource == nil {
		return false
	}
	for _, h := range hosts {
		if !intelSource(h) && !intelInfraHost(h) {
			return false
		}
	}
	return true
}

// intelInfraHost 是「查询必经的公共基础设施」：DNS 根/公共解析器与 whois
// 服务器本身。查 crt.sh 要先解析 crt.sh——把基础设施当目标拦下等于把被动
// 收集卡死在第一步。
func intelInfraHost(host string) bool {
	for _, suffix := range []string{
		".root-servers.net", ".gtld-servers.net",
		"8.8.8.8", "8.8.4.4", "1.1.1.1", "1.0.0.1", "9.9.9.9",
		"whois.iana.org",
	} {
		if host == suffix || strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// outsidePaths 返回任务工作区与临时区之外的绝对路径 token。
// P1-15：仅 /tmp、当前任务前缀与受限历史会话 scratch 豁免，其余（含跨任务目录）
// 一律按外部路径返回，供上游判 outside_write / 送审。
func outsidePaths(taskID int64, tool, text string) []string {
	if taskID <= 0 {
		return nil
	}
	var out []string
	for _, m := range localPathTokenRe.FindAllStringSubmatch(text, -1) {
		tok := m[1]
		if scopedScratch(taskID, tool, tok) || harmlessSystemPath(tok) {
			continue
		}
		if !hasDotDotSegment(tok) && dotSegmentToken(tok) {
			continue // 纯点段伪路径（sed 's#/.*##' 里的 /.）；含 .. 段不豁免
		}
		out = append(out, tok)
	}
	return out
}

// localPathsAllInside 报告载荷里的绝对路径是否全部落在任务工作区内
// （BashLocalTaskDir 的泛化：网络形态由 hosts/GET 判定接管，这里只管路径）。
func localPathsAllInside(taskID int64, text string) bool {
	if taskID <= 0 {
		return false
	}
	prefix := taskDirPrefix(taskID)
	found := false
	for _, m := range localPathTokenRe.FindAllStringSubmatch(text, -1) {
		tok := m[1]
		if harmlessSystemPath(tok) {
			continue // stderr/stdout 重定向等 shell 常态不计入
		}
		if tok != prefix && !strings.HasPrefix(tok, prefix+"/") {
			return false
		}
		found = true
	}
	return found
}

// hasEgressIndicator 报告载荷是否有任何出网迹象（benign 判定的反向守卫）。
func hasEgressIndicator(text string) bool {
	return networkIndicatorRe.MatchString(text)
}

// taskDirPrefix 返回任务工作区前缀（根经 SetTaskDirPrefix 注入，0.15.5——
// 硬编码 /app/data/tasks 在裸机部署下全部失配，见 chain.go taskDirBase）。
func taskDirPrefix(taskID int64) string {
	return taskDirBase + "/" + strconv.FormatInt(taskID, 10)
}

// extractCommandField 抽命令字段；与执行侧及 B5 范围门共用 bashCommandForScope
// （Token 流真解码 \uXXXX，捕获大小写折叠 / 转义等价重复键，重复键 fail-closed
// 回退「原文 + 全部折叠键解码值」），彻底消除 json.Unmarshal 结构体的后值覆盖。
// 非 JSON / 无 command 键 / command 非字符串时退回全文（宁多判不漏判）。
func extractCommandField(text string) string {
	cmd, _ := bashCommandForScope([]byte(text))
	return cmd
}

// Compile-time 断言：分类器与基线层共享 sodpolicy 的特征正则（防止两边漂移）。
var _ = sodpolicy.BaselineHit
var _ = sodpolicy.SensitiveHit
