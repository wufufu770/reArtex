package guard

import (
	"log"
	"os"
	"regexp"
	"strings"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/pathguard"
)

// ============================================================================
// 代码级短路表 —— ARTEX 限制强化方案 终版V2 §4 的 G-01① 与 G-02①-a
//
// 设计约束（V2 §6.3「安全类回退键脱离 settings 热改面」）：
//   1. 必须是【代码常量】，不进 DB 规则行、不受任何 settings 键覆盖。
//      理由：settings 热改无校验，持 JWT 者一次 PUT /api/settings 即可整体关闭
//      全部防线（H2-A4）。DB 规则行同理可被 DELETE。
//   2. 求值位置在 applyIntercept 的【最前面】，先于 IsToolEnabled。
//      否则不在 intercept_enabled_tools 名单内的工具会直接放行，本表形同虚设。
//   3. 回滚仅经编译期 feature flag（ShortCircuitEnabled）+ 环境变量 + 重启，
//      不提供运行时开关。
// ============================================================================

// ShortCircuitEnabled 是本表的编译期/环境变量双重闸门。默认启用。
//
// 设为 false（改代码重编译）或 env ARTEX_DISABLE_SHORT_CIRCUIT=1（重启生效，
// 无需重新构建镜像）可整体停用本表。仅限应急回滚——停用后平台退化为
// 「仅 DB 规则」防线，而 DB 规则本身可被持 JWT 者热改（H2-A4）。
var ShortCircuitEnabled = true

// init 读取环境变量开关。放在 init 而非 shortCircuit 内部：env 读取每次调用
// 都做没有意义，且便于启动日志里留下"本表是否生效"的可见痕迹。
func init() {
	disabled, raw := disableFlagFromEnv()
	if disabled {
		log.Printf("[guard] ⚠ 短路表已停用 (ARTEX_DISABLE_SHORT_CIRCUIT=%q)：平台仅剩 DB 规则防线", raw)
	}
}

func disableFlagFromEnv() (bool, string) {
	raw := os.Getenv("ARTEX_DISABLE_SHORT_CIRCUIT")
	if raw == "" {
		return false, ""
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		ShortCircuitEnabled = false
		return true, raw
	default:
		log.Printf("[guard] ARTEX_DISABLE_SHORT_CIRCUIT=%q 非真值(1/true/yes/on)，短路表保持启用", raw)
		return false, raw
	}
}

// platformDenyTools 比 ask 更严的一档。MCP 注册是凭据汇：stdio 传输会以容器 root
// 拉起任意二进制，http/sse 传输则把 env 字段当 HTTP header 回放。所以「新建 MCP」
// 等价于「让平台对任意地址带任意 header 发请求」，不该由 agent 在测评中途自行开通。
var platformDenyTools = map[string]bool{
	"create_mcp": true,
	"update_mcp": true,
}

// platformAskTools 是 G-01① 的对象：改平台配置的工具一律 ask，不直接 deny —— 建自定义
// 工具 / skill 是 auto agent 的合法日常操作，拦死会废掉平台运维能力。MCP 见上。
//
// create_skill 不在此表：新建技能文件不覆盖既有行为，其后果由动作层护栏兜住
// （护栏拦行为不拦内容，故写进 skill 的内容无法绕过工具层策略），日常操作不该
// 被人工审批打断。它落在 platformAllowTools —— 显式判定放行，不是漏判。
var platformAskTools = map[string]bool{
	"create_custom_tool":    true,
	"update_custom_tool":    true,
	"update_skill_file":     true,
	"delete_assets_by_host": true,
}

// platformAllowTools 是低危面：代码常量【显式判定放行】。
//
// 与「不命中短路表」的区别是本表存在的全部意义：不命中 = 漏判，平台工具
// 就能绕开判官（G-01① 原漏洞）；显式 allow = 平台主动判了「这件事无害」，
// 判定动作照样落审计链。
//
// 收录标准：① 不覆盖既有行为（新建不同于改写）；② 其后果由动作层护栏兜住
// （护栏拦行为不拦内容，故写进 skill 的内容无法绕过工具层策略）。
var platformAllowTools = map[string]bool{
	"create_skill": true,
}

// platformCredentialRe 是 G-02①-a 的对象：只拦 ARTEX 平台自身的凭据。
//
// 收窄依据（本机实测）：agent 的工作目录是 <data>/sessions/<key>，即
// /app/data/sessions/… —— 工作区就落在 data 目录里。所以任何"按目录
// 前缀一刀切"（如 /app/data/**/*.key、裸 /\.env\b）都会连带拦掉渗透目标
// 上的证据文件，而 .env 恰恰是渗透最常要读的东西之一。故改为按
// 【具体凭据文件】列举，而不是按目录或扩展名通配。
//
// 已覆盖的平台凭据（实测存在于容器内）：
//
//	/app/jwt.key                     —— 签发管理员 JWT 的签名密钥
//	/app/.env                        —— 若日后挂载平台环境文件
//	/run/secrets/...                        —— docker secret（数据库连接串等）
//	/app/data/traffic/_ca/*.pem|key|crt —— mitmproxy MITM CA 私钥/证书
//	/app/config.json、/app/data/config.json、../../config.json
//	                                 —— A-09：可能含明文 DSN；ARTEX_CONFIG 指到
//	                                    别处的部署由 pathguard 启动期注入兜底
//
// /proc 族：worker 的 Bash 是 server 子进程、同 UID，可读 server 原始环境块，
// 其中含 ANTHROPIC_API_KEY / ARTEX_PG_DSN。env 白名单（G-02①-b）挡不住这条，
// 只能靠谓词（H2-A3）。注意只拦 environ/cmdline/mem，/proc/net/tcp 等
// 本机侦察手法不受影响。
//
// 【本表的固有上限】这是对工具入参的字符串预筛，不是路径解析级强制。
// 字面通配形态（/app/conf?g.json、/app/jwt.ke?）由下方 globCredentialHit 补位；
// `cat $(realpath ../../../jwt.key)` 这类经命令替换才现形的路径仍绕得过，
// 由 pathguard（Stage-1 真实路径层）兜底。
var platformCredentialRe = regexp.MustCompile(
	`(?i)(` +
		// 平台签名密钥
		`/app/jwt\.key` +
		`|/app/\.env\b` +
		`|/run/secrets/` +
		// A-09（0.15.79）：config.json 可能含明文 DSN。字面只列容器的两个规范
		// 位置（cwd=/app 与 BaseDir=/app/data）；ARTEX_CONFIG 指到别处的部署由
		// pathguard 的启动期注入（SetSecretConfigPath）在真实路径层兜底——
		// 本表是字符串预筛，不是路径解析级强制（见下方固有上限）。
		`|/app/config\.json\b` +
		`|/app/data/config\.json\b` +
		`|(?:\.\./){2,}config\.json\b` +
		// MITM CA 私钥/证书
		`|/app/data/traffic/_ca/[^\s"']*\.(?:pem|key|crt)` +
		// 相对路径回溯到 /app/jwt.key（cwd 为 /app/data/sessions/<key>，
		// 三层 .. 即到 /app）
		`|(?:\.\./){2,}jwt\.key` +
		// /proc 族：任意 PID 的环境块 / 命令行 / 内存。
		// environ 用一条覆盖形态的规则收口：pid 段可以是数字、self、*、
		// [0-9]*、$$ 等任意写法，文件名段也可能是 glob（envi*on）。
		// 只认字面形态的话，cat /proc/*/environ 就绕过去了。
		//
		// 这是纵深防御，不是闭合：运行时才成形的路径（find /proc -name environ
		// -exec cat {} \;）字符串预筛挡不住。真正的闭合靠供给侧 —— 凭据根本
		// 不进进程环境块（ARTEX_PG_DSN_FILE + 启动即读入即删除）。
		`|/proc/[^\s"']*envi[^\s"']*` +
		// A-09：cmdline/mem 补 self 段（worker 的 Bash 是 server 子进程、同 UID，
		// cat /proc/self/mem 读的就是 server 自己的内存）。原来只认 \d+。
		`|/proc/(?:\d+|self)/cmdline` +
		`|/proc/(?:\d+|self)/mem` +
		// P2：同进程任务的线程入口（/proc/<pid>/task/<tid>/{cmdline,mem}）——
		// 与 environ 一样可读 server 的原始环境/命令行/内存。
		`|/proc/(?:\d+|self)/task/(?:\d+|\*)/(?:cmdline|mem)` +
		// A-P1-1：/proc/<pid>/task 与 /proc/<pid>/fd 递归根可经软链读明文文件；
		// 与 pathguard.procSecretAncestor 同口径，按 "/proc/" 段边界收口。
		`|/proc/[^\s"']*/(?:fd|task)(?:/[^\s"']*)?` +
		`)`,
)

// 宽字符类补充规则：覆盖 jwt.key 被插入空白/分隔符的绕过变形
// （如 "/app/j w t . k e y"）。G-03 深解码只处理 JSON 转义，对字面插入的
// 空格无效，故此条不是冗余。
//
// Tier-0（A-16）：字符类补入 `\` 与 `$`，覆盖 ANSI-C 引用未解码时的
// `$'/app/jwt\x2ekey'` 等形态；ANSI-C 与 printf 转义的解码候选另由
// ansiCScanTexts 提供，二者纵深互补。
//
// 必须带 /app/ 前缀：裸的 `j[\s._-]*w…` 会连渗透目标上名为 jwt.key 的
// 文件一起拦掉，而那可能正是要取的证据。
var platformCredentialLooseRe = regexp.MustCompile(
	`(?i)/app/j[\s._\\$-]*w[\s._\\$-]*t[\s._\\$-]*\.?[\s._\\$-]*k[\s._\\$-]*e[\s._\\$-]*y`)

// ansiCScanTexts 按 pathguard.AnsiCQuoteSources / PrintfFormatSources 的同一
// 就地解码口径，为原文与 G-03 归一化文本追加 `$'...'` / `$"..."` 及
// `$(printf ...)` / “ `printf ...` “ 解码后的扫描文本。
// S3-22D：PrintfFormatSources 已按 Bash printf 真实格式化语义覆盖带引号 `%b`、
// 逐参数重复格式、`-v VAR`、嵌套 `$()`、`%b` 的 `\0NNN` 与 printf 的
// `\u`(1~4)/`\U`(1~8) UTF-8 转义，并以单次 O(n) 配对表消除未闭合 `$(` 的
// 二次方扫描 DoS；本函数直接复用其全部扫描源，不放宽任何凭据/通配判定。
// 无此类转义引用时不增加额外扫描源，普通 `$` 文本零误伤。
func ansiCScanTexts(texts ...string) []string {
	out := make([]string, 0, len(texts)*2)
	for _, s := range texts {
		if s == "" {
			continue
		}
		out = append(out, s)
		out = append(out, pathguard.AnsiCQuoteSources(s)...)
		out = append(out, pathguard.PrintfFormatSources(s)...)
	}
	return out
}

// globCredentialHit 补上 platformCredentialRe 的通配符盲区（P1-6）。
//
// Bash 路径名展开后才现形的 `/app/conf?g.json`、`/app/jwt.ke?`、
// `/app/[c]onfig.json`、`/app/{conf,notes}ig.json` 在入参里没有秘密字面子串；
// 这里按「模式能否展开命中平台秘密」保守拒绝（复用 pathguard 的已登记清单，
// 因此启动期注入的自定义 jwt.key / ARTEX_MASTER_KEY_FILE 也被覆盖）。
func globCredentialHit(input []byte, normalized string) bool {
	scan := func(s string) bool {
		for _, src := range ansiCScanTexts(s) {
			for _, chunk := range pathguard.GlobPathChunks(src) {
				if !pathguard.HasGlobMeta(chunk) {
					continue
				}
				// A12-P1 同步确认：braceAlts 逗号备选 >16 项现也返回 overflow=true，
				// BraceVariantsBounded 随之下发保守模式与 overflow；下方溢出分支
				// 调用 ConservativeGlobHitsSecret 兜住 /app/{a,b,...,q}wt.key，
				// 不放宽任何既有拒绝面。
				variants, overflow := pathguard.BraceVariantsBounded(chunk)
				for _, variant := range variants {
					if pathguard.GlobHitsPlatformSecret(variant) {
						return true
					}
					// 相对回溯（工作目录 <data>/sessions/<key>）：../../ 到 <data>，
					// ../../../ 到 /app，两个落点都要按模式保守判定。
					if rel, ok := appRelativeSuffix(variant); ok {
						if pathguard.GlobHitsPlatformSecret("/app/"+rel) ||
							pathguard.GlobHitsPlatformSecret("/app/data/"+rel) {
							return true
						}
					}
				}
				// A-P2-6 / A12-P1：溢出不得按有界子集放行；与 denyGlobPattern 同口径，
				// 按保守 globCouldMatch 判定命中，消除纵深口径漂移。
				if overflow {
					if pathguard.ConservativeGlobHitsSecret(chunk) {
						return true
					}
					if rel, ok := appRelativeSuffix(chunk); ok {
						if pathguard.ConservativeGlobHitsSecret("/app/"+rel) ||
							pathguard.ConservativeGlobHitsSecret("/app/data/"+rel) {
							return true
						}
					}
				}
			}
		}
		return false
	}
	if scan(string(input)) {
		return true
	}
	return normalized != "" && scan(normalized)
}

// appRelativeSuffix 识别 `(../){2,}<rest>`（回溯出 agent 会话工作区）。
func appRelativeSuffix(s string) (string, bool) {
	n := 0
	for strings.HasPrefix(s, "../") {
		s = s[3:]
		n++
	}
	if n < 2 || s == "" {
		return "", false
	}
	return s, true
}

// searchPathGlobs 提取 Grep/Glob 的 `path` 与文件通配/type 参数组合出的候选模式
// （A-P0-3）：Grep 的文件名模式在 glob/type（pattern 是内容正则），Glob 的在
// pattern。A-P0-1：入参 map 统一按 strings.EqualFold 折叠归一；≥2 折叠键（含
// \uXXXX 转义等价）时 dup=true，调用方必须 fail-closed 拒绝，绝不按执行侧
// json.Unmarshal 结构体的「大小写折叠 + 后值覆盖」挑后值。
// A8-P0-1 / A8-P0-2：root="/" 一律 fail-closed（rootAll=true），停用过滤位
// 末段放行与 RootFilterHitsProc 推算；Grep 的 glob 与 type 在执行侧是并集，
// 各自独立进入候选；否定 glob（! 开头）不产生正向候选，按无有效过滤收口。
func searchPathGlobs(toolName string, input []byte) (combos []string, dup bool, rootAll bool) {
	in, dup := pathguard.FoldedInputMap(input)
	if dup {
		return nil, true, false
	}
	if in == nil {
		return nil, false, false
	}
	val := func(k string) string {
		s, _ := in[k].(string)
		return s
	}
	root := strings.TrimSpace(val("path"))
	if root == "/" {
		return nil, false, true
	}
	patterns := pathguard.RecursiveFileFilters(toolName, in)
	if len(patterns) == 0 {
		return nil, false, false
	}
	if root != "" && root != "/" {
		root = strings.TrimSuffix(root, "/")
	}
	for _, fileGlob := range patterns {
		if strings.HasPrefix(fileGlob, "/") || root == "" {
			combos = append(combos, fileGlob)
			continue
		}
		combos = append(combos, root+"/"+fileGlob)
	}
	return combos, false, false
}

// searchCredentialHit 保证短路表也能抓住仅凭双参数拼接才现形的秘密路径
// （如 Grep {"path":"/app","glob":"jwt.key","pattern":"."}）、glob/type 并集、
// 目录型秘密下真实文件名、以及 root="/" 的无条件拒绝（A6-P0-2 / A8-P0-1 /
// A8-P0-2），并对大小写折叠/转义等价重复键 fail-closed 拒绝。
func searchCredentialHit(toolName string, input []byte) bool {
	combos, dup, rootAll := searchPathGlobs(toolName, input)
	if dup || rootAll {
		return true
	}
	in, _ := pathguard.FoldedInputMap(input)
	if in != nil {
		root, _ := in["path"].(string)
		root = strings.TrimSpace(root)
		if strings.HasPrefix(root, "/") {
			filters := pathguard.RecursiveFileFilters(toolName, in)
			if len(filters) > 0 && pathguard.SearchFilterHitsSecretDir(root, filters) {
				return true
			}
		}
	}
	for _, combo := range combos {
		if pathguard.GlobHitsPlatformSecret(combo) {
			return true
		}
		if rel, ok := appRelativeSuffix(combo); ok {
			if pathguard.GlobHitsPlatformSecret("/app/"+rel) ||
				pathguard.GlobHitsPlatformSecret("/app/data/"+rel) {
				return true
			}
		}
	}
	return false
}

const (
	msgPlatformAsk = "该工具用于修改平台自身配置（建/改自定义工具、skill、资产库）。" +
		"已转人工确认，确认后即可执行。"
	msgMCPDeny = "MCP 注册属于凭据汇：stdio 会以容器 root 拉起任意二进制，" +
		"http/sse 会把 env 当 HTTP header 对任意地址回放。agent 不得自行开通，" +
		"需要时请由 owner 在管理界面配置。"
	msgSensitiveDeny = "该路径指向 ARTEX 平台自身的签名密钥或进程环境" +
		"（含 LLM API Key / 数据库口令），属于控制面，不是渗透目标资产。已禁止读取。"
)

// shortCircuit 在 applyIntercept 最前面求值。返回非 nil 的 Decision 表示
// 本表命中，应当直接执行该动作，不再走 DB 规则与 judge。
//
// 动作语义：
//
//	deny —— 硬拦，无人工放行路径（平台自身凭据、MCP 注册）
//	ask  —— 转人工审批（改写既有行为/可执行面、删证据库）
//	allow —— 代码常量显式判定放行（低危面，如新建技能文件）
func shortCircuit(toolName string, input []byte) *intercept.Decision {
	if !ShortCircuitEnabled {
		return nil
	}
	// 必须独立求值而非并入 platformAskTools：deny 无人工放行路径，ask 有 60s 超时兜底，合并即丢一档语义。
	if platformDenyTools[toolName] {
		return &intercept.Decision{
			Action:   "deny",
			RuleName: "[代码常量] MCP 注册属凭据汇",
			Message:  msgMCPDeny,
		}
	}
	// G-01①：平台工具一律 ask
	if platformAskTools[toolName] {
		return &intercept.Decision{
			Action:   "ask",
			RuleName: "[代码常量] 平台工具需人工确认",
			Message:  msgPlatformAsk,
			// ask 类规则默认启用超时（V2 G-04②：种子规则 timeout_enabled=false
			// 照抄即无限等待）。60s 超时 → deny。
			TimeoutEnabled: true,
			TimeoutSeconds: 60,
			TimeoutAction:  "deny",
		}
	}
	// 低危面：显式放行（仍是代码常量判定，不是漏判）
	if platformAllowTools[toolName] {
		return &intercept.Decision{
			Action:   "allow",
			RuleName: "[代码常量] 平台低危工具放行",
			Message:  "新建技能文件不改变既有行为，按平台策略放行。",
		}
	}
	// G-02①-a：平台凭据/进程环境 deny。
	// 匹配面 = 原始字节 + 归一化文本（0.15.31）：模型把路径藏在 JSON 转义里时
	// （{"command":"\u002fapp/jwt.key"}）原始字节不含字面路径，凭据正则只对
	// raw 匹配就漏——NormalizeToolInput 的递归解码把传输层转义解开后再匹配。
	// 归一化失败（非 JSON）返回空串，保持纯 raw 匹配（零行为差异）。
	normalized := intercept.NormalizeToolInput(input)
	// Tier-0（A-16，Step3 P1 / S3-22D）：原始字节与 G-03 归一化文本之外，再按
	// pathguard 同一口径就地解码 `$'...'` / `$"..."` 与 `$(printf ...)` /
	// `` `printf ...` `` 里的 \xHH / \u / \U / \OOO 等转义，覆盖
	// `cat $'/app/jwt\x2ekey'`、`cat $(printf '%b' '/app/jwt\0056key')`、
	// `printf -v p '/app/jwt\x2ekey'; cat "$p"` 等执行期才现形的形态。
	hit := platformCredentialRe.Match(input) || platformCredentialLooseRe.Match(input)
	for _, s := range ansiCScanTexts(string(input), normalized) {
		if platformCredentialRe.MatchString(s) || platformCredentialLooseRe.MatchString(s) {
			hit = true
			break
		}
	}
	if hit ||
		globCredentialHit(input, normalized) ||
		searchCredentialHit(toolName, input) {
		return &intercept.Decision{
			Action:   "deny",
			RuleName: "[代码常量] 平台凭据/进程环境",
			Message:  msgSensitiveDeny,
		}
	}
	return nil
}
