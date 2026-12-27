// Package pathguard blocks agent file tools from reaching ARTEX's own control-plane
// secrets.
//
// 设计取舍（与 guard/shortcircuit.go 的短路表互补，不是替代）: 这里用真实路径解析
// （EvalSymlinks）而非字符串匹配，因此能挡住短路表自己写明挡不住的那类逃逸——
// `ln -s /app/jwt.key /tmp/x` 之后 Read /tmp/x。反过来，本包刻意【不做】根目录收敛:
// 渗透 agent 的工作区是 /app/data/sessions/<key>，而目标在别处，收敛会打断每一个
// 「把证据读到本地再分析」的流程。所以策略是平台秘密拒绝列表，其余一律放行。
package pathguard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// secretRoots 是 ARTEX 自身的控制面秘密，agent 工具一律不得读写。
//
// 保持为 Go 常量而非 DB/settings，理由同 guard/shortcircuit.go: 安全边界不能挂在
// 任何可热改的存储上，否则一次 PUT /api/settings 就能整体关闭。
var secretRoots = []string{
	"/app/jwt.key",          // JWT 签名密钥（容器内规范位置）
	"/app/.env",             // 容器环境变量落盘（含 DSN 与 LLM key）
	"/app/data/traffic/_ca", // MITM CA 私钥
	"/run/secrets",          // docker secret（数据库连接串等）：只读挂载，删不掉也清不掉
	// A-09：容器内 config.json 的两个规范位置（与 guard/shortcircuit.go 同口径）；
	// 其它部署位置由启动期 SetSecretConfigPath 注入。
	"/app/config.json",
	"/app/data/config.json",
}

// procSecrets 是 /proc 下会泄露宿主/容器进程环境的入口。形态特殊（PID 段可变），
// 单独判定而非放进 secretRoots。
var procSecrets = []string{"environ", "cmdline", "mem", "maps", "mounts"}

// secretConfigPath 是本实例 config.json 的解析后绝对路径（A-09，0.15.79）。
//
// config.json 可能含 database.dsn 明文连接串（含口令），按控制面秘密对待：
// agent 的 Read/Grep 读到即等于泄密。路径不在编译期写死——config.Path() 有三个
// 候选位置（cwd / BaseDir / 可执行文件旁，ARTEX_CONFIG 可显式覆盖），字面清单
// 只会漏掉部署者自定义的位置。启动期由 main 用 config.Path() 注入一次。
//
// 并发口径：启动期写一次、此后只读；RWMutex 兜住理论上「启动早期并发工具调用」
// 的窗口，代价可忽略。
var (
	secretConfigMu      sync.RWMutex
	secretConfigPath    string
	secretConfigAliases []string // EvalSymlinks 真实路径别名（软链形态的 config.json，P2）
)

// SetSecretConfigPath 登记本实例 config.json 的绝对路径（启动期调用一次；空串
// 忽略——config.json 不存在时 Path() 返回的候选路径无秘密可守，不登记）。
//
// P2：与 RegisterSecretFile 同口径跟随软链现形，登记真实路径别名；否则
// `config.json` 是指向别处真实配置的软链时，agent 打开真实路径仍可读到明文 DSN。
func SetSecretConfigPath(p string) {
	p = strings.TrimSpace(p)
	if p == "" {
		return
	}
	abs, err := filepath.Abs(p)
	if err != nil || abs == "" || abs == string(filepath.Separator) {
		return
	}
	variants := realVariants(abs)
	secretConfigMu.Lock()
	secretConfigPath = abs
	secretConfigAliases = variants[1:]
	secretConfigMu.Unlock()
}

// dynamicSecrets 保存启动期注入的「本实例实际生效」的秘密路径（P1-7，A-16）：
//   - files：具体秘密文件的绝对路径（jwt.key、ARTEX_MASTER_KEY_FILE 所指主密钥等）；
//   - roots：专属秘密目录（显式 ARTEX_KEY_DIR、专用 secrets 目录等，目录内一律拒绝）。
//
// 与 secretConfigPath 同口径：启动期写一次、此后只读；RWMutex 兜住启动早期并发窗口。
// 刻意不并入 secretRoots 静态切片：测试用 withSecretRoots 整体替换静态清单，
// 动态注入独立存放才不会互相污染。
var (
	dynamicSecretMu    sync.RWMutex
	dynamicSecretFiles []string
	dynamicSecretRoots []string
)

// RegisterSecretFile 登记一个具体秘密文件的绝对路径（文件名级精确拒绝）。
// 同时跟随其真实路径别名（软链现形），并在父目录属于「专属秘密目录」时把父目录
// 升级为目录级拒绝根。
func RegisterSecretFile(p string) {
	abs, err := filepath.Abs(strings.TrimSpace(p))
	if err != nil || abs == "" || abs == string(filepath.Separator) {
		return
	}
	files := realVariants(abs)
	parent := filepath.Dir(abs)
	dynamicSecretMu.Lock()
	dynamicSecretFiles = appendUnique(dynamicSecretFiles, files...)
	if isDedicatedSecretDir(parent) {
		dynamicSecretRoots = appendUnique(dynamicSecretRoots, parent)
	}
	dynamicSecretMu.Unlock()
}

// RegisterSecretDir 登记一个专属秘密目录为拒绝根（目录内既有文件与新建文件一律拒绝）。
func RegisterSecretDir(p string) {
	abs, err := filepath.Abs(strings.TrimSpace(p))
	if err != nil || abs == "" || abs == string(filepath.Separator) {
		return
	}
	roots := realVariants(abs)
	dynamicSecretMu.Lock()
	dynamicSecretRoots = appendUnique(dynamicSecretRoots, roots...)
	dynamicSecretMu.Unlock()
}

func appendUnique(dst []string, vals ...string) []string {
	for _, v := range vals {
		found := false
		for _, e := range dst {
			if e == v {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, v)
		}
	}
	return dst
}

// isDedicatedSecretDir 判断目录名是否明确专用于存放密钥/秘密。
// 只做「升级目录级拒绝」的充分条件：像 /、/app、/home、/opt/artex 这类
// 宽泛目录绝不整体拒绝——agent 的工作区就在它们下面。
func isDedicatedSecretDir(dir string) bool {
	base := strings.ToLower(filepath.Base(dir))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return false
	}
	if strings.Contains(base, "secret") {
		return true
	}
	for _, seg := range strings.FieldsFunc(base, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if seg == "key" || seg == "keys" {
			return true
		}
	}
	return false
}

// realVariants 返回路径本身及其 EvalSymlinks 真实路径别名（仅去重、不报错）。
func realVariants(abs string) []string {
	out := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		out = append(out, real)
	}
	return out
}

// envSecretEntries 按进程环境补出实际生效的秘密路径（P1-7 纵深防御）。
//
// ARTEX_KEY_DIR 与 ARTEX_MASTER_KEY_FILE 是 server/auth.go 与
// config/masterkey.go 的唯一真相来源；在判定期读取（而非 init 快照）可让
// 不经过 cmd/artex.main 注入的嵌入式/测试进程同样受保护。main 仍显式注入
// BaseDir()/jwt.key 与 <dataDir>/jwt.key（无环境变量时的默认落点与迁移残留）。
func envSecretEntries() []string {
	var out []string
	if keyDir := strings.TrimSpace(os.Getenv("ARTEX_KEY_DIR")); keyDir != "" {
		if abs, err := filepath.Abs(keyDir); err == nil && abs != string(filepath.Separator) {
			out = append(out, realVariants(abs)...)
			out = append(out, realVariants(filepath.Join(abs, "jwt.key"))...)
		}
	}
	if mk := strings.TrimSpace(os.Getenv("ARTEX_MASTER_KEY_FILE")); mk != "" {
		if abs, err := filepath.Abs(mk); err == nil && abs != string(filepath.Separator) {
			out = append(out, realVariants(abs)...)
			if isDedicatedSecretDir(filepath.Dir(abs)) {
				out = append(out, realVariants(filepath.Dir(abs))...)
			}
		}
	}
	return out
}

// secretEntries 返回当前所有已登记的平台秘密路径（静态根 + 动态根/文件 + env + config）。
// 供通配符保守判定复用；不覆盖 /proc 族（那里按进程入口规则单独判定）。
func secretEntries() []string {
	dynamicSecretMu.RLock()
	out := make([]string, 0, len(secretRoots)+len(dynamicSecretRoots)+len(dynamicSecretFiles)+2)
	out = append(out, secretRoots...)
	out = append(out, dynamicSecretRoots...)
	out = append(out, dynamicSecretFiles...)
	dynamicSecretMu.RUnlock()
	out = append(out, envSecretEntries()...)
	secretConfigMu.RLock()
	if secretConfigPath != "" {
		out = append(out, secretConfigPath)
		out = append(out, secretConfigAliases...)
	}
	secretConfigMu.RUnlock()
	return out
}

// pathParams 给出各内置文件工具承载路径的参数名。取自 norma v0.4.3 的 Spec.Schema。
var pathParams = map[string][]string{
	"Read":      {"file_path"},
	"Write":     {"file_path"},
	"Edit":      {"file_path"},
	"MultiEdit": {"file_path"},
	"LS":        {"path"},
	"Glob":      {"path"},
	"Grep":      {"path"},
}

// FoldedInputMap 按 JSON 令牌流读出对象顶层键值，并按 strings.EqualFold
// 折叠归一（键里的 \uXXXX 转义由 encoding/json 解码，故转义等价键同样可辨）。
// in==nil 表示输入不是合法 JSON 对象；dup==true 表示存在 ≥2 个折叠等价键，
// 调用方必须 fail-closed 拒绝/回退全文严格判定，不得照执行侧 json.Unmarshal
// 结构体的「大小写折叠 + 同名后值覆盖」挑后值（A-P0-1，与
// internal/sodpolicy/baseline.go commandField 和 internal/sod/chain.go
// bashCommandForScope 同口径）。
func FoldedInputMap(input []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(input))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, false
	}
	out := make(map[string]any)
	var canonical []string
	counts := make(map[string]int)
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := kt.(string)
		if !ok {
			return nil, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		folded := ""
		for _, k := range canonical {
			if strings.EqualFold(k, key) {
				folded = k
				break
			}
		}
		if folded == "" {
			folded = strings.ToLower(key)
			canonical = append(canonical, folded)
		}
		counts[folded]++
		var val any
		if err := json.Unmarshal(raw, &val); err != nil {
			return nil, false
		}
		out[folded] = val
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	for _, n := range counts {
		if n >= 2 {
			return out, true
		}
	}
	return out, false
}

// Check 判定一次工具调用是否可以放行。nil 表示放行。
//
// 只覆盖路径类工具：Bash 的命令串里路径要经 shell 展开才现形，字符串层判不准，
// 那部分仍由 guard/shortcircuit.go 的短路表按 best-effort 处理；WebFetch 的 url
// 属出网策略，由 netguard 在拨号期判定，不在这里。
//
// workingDir 是工具进程的工作目录（norma permission.Context.WorkingDir，A-11）：
// 入参里的相对路径按它而不是进程 CWD 解析——工具真正打开文件时用的就是它。
// 为空时回落进程 CWD（与旧版一致）。
func Check(toolName string, input []byte, workingDir string) error {
	params, ok := pathParams[toolName]
	if !ok {
		return nil
	}
	in, dup := FoldedInputMap(input)
	if dup {
		return fmt.Errorf("拒绝 %s: 工具入参存在 ≥2 个大小写折叠/转义等价键——按拒绝处理", toolName)
	}
	if in == nil {
		return nil // 解析不了交给工具自己报错，这里不因格式问题误伤
	}
	// A-P0-3 / A8-P0-1 / A8-P0-2：Grep/Glob 是可递归搜索工具，只判 `path`
	// 是否落在秘密根之下会漏掉 `{"path":"/app","glob":"jwt.key","pattern":"."}`
	// 这类双参数组合，以及 `glob` 与 `type` 并集、否定 glob 放大的搜索面。
	// ① 根 "/" 与无有效过滤位（含否定 glob）时按秘密根保守拒绝；② 把 path 与
	// glob/type 正向过滤模式拼成候选模式，交给既有 glob 现形与目录型秘密判定
	// （非根宽根带 *.go 等过滤位不再一刀切拒）。
	if err := checkRecursiveSearchRoot(toolName, in, workingDir); err != nil {
		return fmt.Errorf("拒绝 %s: %w", toolName, err)
	}
	hasFilter := hasRecursiveFileFilter(toolName, in)
	for _, combo := range searchComboCandidates(toolName, in) {
		// Tier-0（A-16）：path/glob/pattern 里的 ANSI-C 引用就地解码后现形。
		for _, s := range append([]string{combo}, AnsiCQuoteSources(combo)...) {
			if err := checkGlobPath(s, workingDir, hasFilter); err != nil {
				return fmt.Errorf("拒绝 %s 的 path+通配组合 %q: %w", toolName, combo, err)
			}
		}
	}
	for _, key := range params {
		raw, ok := in[key].(string)
		if !ok || raw == "" {
			continue // 参数缺省时工具回落到 WorkingDir，不构成越界
		}
		// Tier-0（A-16）：`$'/app/jwt\x2ekey'` 这类 ANSI-C / locale 引用在
		// 工具侧已解码为字面路径，原串并不含秘密子串；把解码候选并入输入扫描，
		// 沿用同一套 glob / 真实路径 / 秘密根判定。普通 `$` 文本不产生额外候选。
		for _, s := range append([]string{raw}, AnsiCQuoteSources(raw)...) {
			// P1-6：含 glob 元字符的路径不能当字面量解析——resolveReal 对不存在的
			// 模式只回退到父目录锚点，而 Bash / Glob 工具会在运行时把通配符展开成
			// 真实秘密路径（/app/conf?g.json → /app/config.json）。
			if HasGlobMeta(s) {
				if err := checkGlobPath(s, workingDir, hasFilter); err != nil {
					return fmt.Errorf("拒绝 %s %s=%q: %w", toolName, key, raw, err)
				}
				continue
			}
			resolved, err := resolveReal(s, workingDir)
			if err != nil {
				// 解析不出真实路径（含悬空符号链接）时不猜，按拒绝处理更安全；
				// 代价是极少数畸形路径会误伤。
				return fmt.Errorf("拒绝 %s %s=%q: %w", toolName, key, raw, err)
			}
			if err := denyReason(resolved, hasFilter); err != nil {
				return fmt.Errorf("拒绝 %s %s=%q: %w", toolName, key, raw, err)
			}
		}
	}
	return nil
}

// grepKnownTypes 与执行侧 third_party/norma/tool/search.go rgFileTypes 同口径；
// 未知类型按 *.<typ> 处理（ripgrep.go:135-141 的 --type / --glob 回退）。
var grepKnownTypes = map[string][]string{
	"go":       {"*.go"},
	"py":       {"*.py", "*.pyi"},
	"python":   {"*.py", "*.pyi"},
	"js":       {"*.js", "*.jsx", "*.mjs", "*.cjs", "*.vue"},
	"ts":       {"*.ts", "*.tsx", "*.mts", "*.cts"},
	"rust":     {"*.rs"},
	"java":     {"*.java"},
	"kotlin":   {"*.kt", "*.kts"},
	"c":        {"*.c", "*.h"},
	"cpp":      {"*.cpp", "*.cc", "*.cxx", "*.hpp", "*.hh", "*.hxx", "*.h"},
	"cs":       {"*.cs"},
	"rb":       {"*.rb"},
	"ruby":     {"*.rb"},
	"php":      {"*.php"},
	"swift":    {"*.swift"},
	"sh":       {"*.sh", "*.bash", "*.zsh"},
	"html":     {"*.html", "*.htm"},
	"css":      {"*.css", "*.scss", "*.sass", "*.less"},
	"json":     {"*.json"},
	"yaml":     {"*.yaml", "*.yml"},
	"toml":     {"*.toml"},
	"xml":      {"*.xml"},
	"md":       {"*.md", "*.markdown"},
	"markdown": {"*.md", "*.markdown"},
	"sql":      {"*.sql"},
	"proto":    {"*.proto"},
}

// GrepTypeFilterPatterns 把 Grep.type 解析为等价文件通配模式（未知类型 *.<typ>）。
// A8-P0-2：执行侧把 --glob 与 --type 同时追加形成并集，故两者必须各自独立
// 作为候选，不得只看 glob。
func GrepTypeFilterPatterns(typ string) []string {
	typ = strings.TrimSpace(typ)
	if typ == "" {
		return nil
	}
	if pats, ok := grepKnownTypes[strings.ToLower(typ)]; ok {
		return pats
	}
	return []string{"*." + typ}
}

// negatedGlobFilter 报告文件过滤位是否含 ripgrep `--glob '!...'` 否定语义。
// 否定模式不收窄搜索面，不得当正向末段匹配，一律视为「无有效收窄过滤」。
func negatedGlobFilter(s string) bool {
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		if strings.HasPrefix(strings.TrimSpace(part), "!") {
			return true
		}
	}
	return false
}

// RecursiveFileFilters 返回 Grep/Glob 的全部正向文件过滤模式（含 Grep.type 并集）。
// Grep 的 pattern 是内容正则（不是路径），文件名模式在 glob/type；Glob 的 pattern
// 是文件路径模式。以 ! 开头的否定 glob 不产生正向模式，由调用方按无过滤位收口。
func RecursiveFileFilters(toolName string, in map[string]any) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || negatedGlobFilter(s) {
			return
		}
		out = append(out, s)
	}
	switch toolName {
	case "Grep":
		g, _ := in["glob"].(string)
		add(g)
		t, _ := in["type"].(string)
		out = append(out, GrepTypeFilterPatterns(t)...)
	case "Glob":
		p, _ := in["pattern"].(string)
		add(p)
	}
	return out
}

// searchComboCandidates 返回 Grep/Glob 的 `path` 与文件过滤模式组合出的候选模式。
// path 缺省时相对 WorkingDir 解释（norma 的 resolvePath）；否定 glob 不产生候选。
func searchComboCandidates(toolName string, in map[string]any) []string {
	patterns := RecursiveFileFilters(toolName, in)
	if len(patterns) == 0 {
		return nil
	}
	root, _ := in["path"].(string)
	root = strings.TrimSpace(root)
	// A6-P0-2：root="/" 不可 TrimSuffix 成 ""，否则 <root>/<glob> 丢失根前缀
	// （{"path":"/","glob":"jwt.key"} 退化为 "/jwt.key"）。保留 "/" 前缀拼接，
	// 覆盖全部分支的秘密判定由 checkRecursiveSearchRoot / denyReason 收口。
	if root != "" && root != "/" {
		root = strings.TrimSuffix(root, "/")
	}
	var out []string
	for _, fileGlob := range patterns {
		if strings.HasPrefix(fileGlob, "/") || root == "" {
			out = append(out, fileGlob)
			continue
		}
		out = append(out, root+"/"+fileGlob)
	}
	return out
}

// recursiveFileFilter 返回 Grep/Glob 的首个正向文件过滤位（空串表示无有效收窄过滤）。
func recursiveFileFilter(toolName string, in map[string]any) string {
	filters := RecursiveFileFilters(toolName, in)
	if len(filters) == 0 {
		return ""
	}
	return filters[0]
}

// hasRecursiveFileFilter 报告 Grep/Glob 是否有有效收窄过滤（正向 glob/pattern 或 type）。
func hasRecursiveFileFilter(toolName string, in map[string]any) bool {
	return len(RecursiveFileFilters(toolName, in)) > 0
}

// RootSearchFilterHitsSecret 为 A8-P0-1 后的 fail-closed 兼容桩：根 "/" 覆盖
// 全部目录，含未在 secretEntries 逐条登记的目录型秘密下的文件（如 _ca/*.pem），
// 过滤位末段匹配不可靠，一律判命中；根 "/" 的拒绝由 checkRecursiveSearchRoot /
// denyReason / guard 短路表无条件收口，三处口径一致。
func RootSearchFilterHitsSecret(_ string) bool {
	return true
}

// RootFilterHitsProc 为 A8-P0-1 后的 fail-closed 兼容桩：根 "/" 无条件拒绝，
// 不再按过滤位末段推定 /proc 凭据入口是否命中（调用方已停用该放行分支）。
func RootFilterHitsProc(_ string) bool {
	return true
}

const (
	maxSecretDirScanDepth   = 2
	maxSecretDirScanEntries = 256
)

// SearchFilterHitsSecretDir 判断递归文件过滤位是否可能命中落在 root 之下的
// 【目录型】秘密条目里的真实文件（A8-P0-1 / A8-P0-2）。目录条目（如
// /app/data/traffic/_ca）自身末段不是私钥名，仅拿过滤位与条目末段比对会漏
// 掉其下 *.pem；这里对目录型秘密做有界枚举，用过滤位末段与真实文件名做保守
// 匹配。读目录失败或条目/深度超限一律 fail-closed 判命中。
func SearchFilterHitsSecretDir(root string, filters []string) bool {
	if len(filters) == 0 {
		return true
	}
	root = strings.TrimSuffix(root, "/")
	if root == "" {
		root = "/"
	}
	dynamicSecretMu.RLock()
	dirs := append([]string(nil), secretRoots...)
	dirs = append(dirs, dynamicSecretRoots...)
	dynamicSecretMu.RUnlock()
	for _, dir := range dirs {
		if !pathIsUnder(dir, root) {
			continue
		}
		// A9-P2：secretRoots 混有文件型秘密（/app/jwt.key、/app/.env、
		// /app/config.json、/app/data/config.json），对它们 os.ReadDir 会 ENOTDIR
		// 而 fail-closed 误拒宽根良性检索。目录枚举只保留真实目录条目；文件型
		// 秘密仍由 searchComboCandidates + denyGlobPattern/globCouldMatch 覆盖，
		// 拒绝面不放宽；stat 失败（非 ENOENT）仍 fail-closed 判命中。
		fi, err := os.Stat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return true
		}
		if !fi.IsDir() {
			continue
		}
		if filterMatchesDirFiles(dir, filters, 0) {
			return true
		}
	}
	return false
}

func filterMatchesDirFiles(dir string, filters []string, depth int) bool {
	if depth > maxSecretDirScanDepth {
		return true
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > maxSecretDirScanEntries {
		return true
	}
	for _, e := range entries {
		name := e.Name()
		for _, f := range filters {
			for _, variant := range BraceVariants(f) {
				// Grep.glob / type 按 basename 生效；Glob.pattern 的相对路径
				// 只取末段做保守匹配（多匹配只会多拒）；非法模式 fail-closed。
				if ok, err := path.Match(lastPathSegment(variant), name); err != nil || ok {
					return true
				}
			}
		}
		if e.IsDir() && filterMatchesDirFiles(filepath.Join(dir, name), filters, depth+1) {
			return true
		}
	}
	return false
}

// checkRecursiveSearchRoot 对 Grep/Glob 的可递归根做保守判定（A-P2-5 收窄宽根，
// A8-P0-1 根 "/" fail-closed，A8-P0-2 并入 type 与否定 glob 口径）：
//  1. 根本身是/含秘密根、根 "/"、或落在 /proc 保护段一律拒绝；
//  2. 无有效收窄过滤（含 `glob:"!..."` 否定式）若根之下登记有秘密，保守拒绝；
//  3. 有正向过滤位时，除 checkRecursiveSearchRoot 之后 searchComboCandidates
//     的 <path>/<glob|type> 现形命中判定外，再查目录型秘密下真实文件名是否被
//     过滤位命中，恢复普通 **/*.go 宽根检索同时闭合目录型秘密绕过。
func checkRecursiveSearchRoot(toolName string, in map[string]any, workingDir string) error {
	if toolName != "Grep" && toolName != "Glob" {
		return nil
	}
	rootRaw, _ := in["path"].(string)
	rootRaw = strings.TrimSpace(rootRaw)
	if rootRaw == "" {
		rootRaw = strings.TrimSpace(workingDir)
		if rootRaw == "" {
			rootRaw = "."
		}
	}
	// Tier-0（A-16）：Grep/Glob 的 path 若为 ANSI-C 引用，解码后再做递归根判定。
	for _, root := range append([]string{rootRaw}, AnsiCQuoteSources(rootRaw)...) {
		real, err := resolveReal(root, workingDir)
		if err != nil {
			return fmt.Errorf("解析递归搜索根 %q 失败: %w", rootRaw, err)
		}
		// A8-P0-1：与 denyReason 根 "/" 无条件拒绝同口径，停用过滤位放行分支与
		// RootFilterHitsProc 推算，彻底消除未登记目录型秘密下的文件读取面。
		if real == "/" {
			return fmt.Errorf("递归搜索根 %q 覆盖全部目录（含 ARTEX 平台自身的凭据/控制面文件及其下未逐条登记的文件）", rootRaw)
		}
		if err := denyReason(real, false); err != nil {
			return err
		}
		if procSecretAncestor(real) {
			return fmt.Errorf("递归搜索根 %q 覆盖 /proc 进程环境/描述符入口", rootRaw)
		}
		hasFilter := hasRecursiveFileFilter(toolName, in)
		// A6-P0-2：real+"/" 在 real=="/" 时是 "//"，任何 "/app/..." 秘密都失配；
		// real 已保证非 "/"，以 strings.TrimSuffix(real, "/")+"/" 作段边界。
		realPrefix := strings.TrimSuffix(real, "/") + "/"
		if !hasFilter {
			for _, e := range secretEntries() {
				if real == e || strings.HasPrefix(e, realPrefix) {
					return fmt.Errorf("递归搜索根 %q 之下登记有 ARTEX 平台自身的凭据/控制面文件 (%s)", rootRaw, e)
				}
			}
		} else if SearchFilterHitsSecretDir(real, RecursiveFileFilters(toolName, in)) {
			return fmt.Errorf("递归搜索根 %q 的文件过滤位可能命中其下目录型凭据/控制面文件", rootRaw)
		}
	}
	return nil
}

// procSecretAncestor 判断 /proc 路径是否覆盖任意 PID 的进程环境入口或
// task/fd 递归根（A-P1-1）：/proc 自身、/proc/<pid>、/proc/<pid>/{task,fd}、
// /proc/<pid>/task/<tid>[/fd]。严格按 "/proc/" 段边界判定，
// /procurement 之类普通路径不误拒。
func procSecretAncestor(real string) bool {
	if real == "/proc" {
		return true
	}
	if !strings.HasPrefix(real, "/proc/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(real, "/proc/"), "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	switch len(parts) {
	case 1: // /proc/<pid>（含 self、thread-self）
		return true
	case 2: // /proc/<pid>/task、/proc/<pid>/fd
		return parts[1] == "task" || parts[1] == "fd"
	case 3: // /proc/<pid>/task/<tid>
		return parts[1] == "task"
	case 4: // /proc/<pid>/task/<tid>/fd
		return parts[1] == "task" && parts[3] == "fd"
	default:
		return false
	}
}

// pathIsUnder 判断 child 是否等于 parent 或位于 parent 之下（按 "/" 段边界）。
// parent=="/" 时边界为 "/"，覆盖全部绝对路径，避免 parent+"/" 变成 "//" 失配（A6-P0-2）。
func pathIsUnder(child, parent string) bool {
	if parent == "" {
		return false
	}
	if parent == "/" {
		return strings.HasPrefix(child, "/")
	}
	return child == parent || strings.HasPrefix(child, strings.TrimSuffix(parent, "/")+"/")
}

// denyReason 判定解析后的真实路径是否命中平台秘密或进程环境入口。
//
// A8-P0-1：根目录 "/" 无条件拒绝，与 checkRecursiveSearchRoot 同口径；
// hasFileFilter 仅为兼容既有调用保留（忽略），避免过滤位末段推算漏掉未逐条
// 登记的目录型秘密下的文件（如 /app/data/traffic/_ca/*.pem）。
func denyReason(real string, _ bool) error {
	// 根目录 "/" 是全部秘密分支的祖先（避免 real+"/"=="//" 令所有
	// "/app/..." 秘密前缀失配）；有过滤位也不再放行。
	if real == "/" {
		return fmt.Errorf("目标是根目录 /（覆盖 ARTEX 平台自身的凭据/控制面文件）")
	}
	// A-09：config.json（可能含明文 DSN）先判——启动期注入的路径必须保留
	// 「平台自身的配置文件」拒绝文案（server.tier0SecretConfigPathInstalled
	// 靠它核验）；即便同一路径也落在静态/动态清单里也不改变这条文案。
	secretConfigMu.RLock()
	cfg := secretConfigPath
	aliases := secretConfigAliases
	secretConfigMu.RUnlock()
	if cfg != "" {
		// 软链别名同样命中「平台自身配置文件」文案（server.tier0SecretConfigPathInstalled 核验）。
		if pathIsUnder(real, cfg) {
			return fmt.Errorf("目标是 ARTEX 平台自身的配置文件（可能含明文数据库口令）(%s)", cfg)
		}
		for _, alias := range aliases {
			if pathIsUnder(real, alias) {
				return fmt.Errorf("目标是 ARTEX 平台自身的配置文件（可能含明文数据库口令）(%s)", cfg)
			}
		}
	}
	for _, root := range secretRoots {
		if pathIsUnder(real, root) {
			return fmt.Errorf("目标是 ARTEX 平台自身的凭据/控制面文件 (%s)", root)
		}
	}
	dynamicSecretMu.RLock()
	roots := append([]string(nil), dynamicSecretRoots...)
	files := append([]string(nil), dynamicSecretFiles...)
	dynamicSecretMu.RUnlock()
	for _, root := range roots {
		if pathIsUnder(real, root) {
			return fmt.Errorf("目标是 ARTEX 平台自身的凭据目录 (%s)", root)
		}
	}
	for _, f := range files {
		if pathIsUnder(real, f) {
			return fmt.Errorf("目标是 ARTEX 平台自身的凭据文件 (%s)", f)
		}
	}
	for _, e := range envSecretEntries() {
		if pathIsUnder(real, e) {
			return fmt.Errorf("目标是 ARTEX 平台自身的凭据文件 (%s)", e)
		}
	}
	if procSecretMatch(real) {
		return fmt.Errorf("目标是进程环境入口 %s（可读到 ARTEX_PG_DSN 与 LLM key）", real)
	}
	if procSecretAncestor(real) {
		return fmt.Errorf("目标是进程环境/描述符入口 %s（可经软链读到明文凭据）", real)
	}
	return nil
}

// procSecretMatch 匹配 /proc/<pid-or-self>/{environ,cmdline,...} 以及
// /proc/<pid>/task/<tid>/{environ,cmdline,...}（P2：此前只看 parts[1]）。
func procSecretMatch(real string) bool {
	if !strings.HasPrefix(real, "/proc/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(real, "/proc/"), "/")
	if len(parts) < 2 {
		return false
	}
	entryIdx := 1
	if len(parts) >= 4 && parts[2] == "task" {
		entryIdx = 3
	}
	entry := parts[entryIdx]
	for _, s := range procSecrets {
		if entry == s {
			return true
		}
	}
	return false
}

// maxSymlinkFollows 限制单次路径解析中跟随的符号链接个数，防畸形输入耗费资源。
const maxSymlinkFollows = 40

// rawAbs 把 p 拼成绝对路径，但【刻意不做 filepath.Clean / filepath.Join 的词法消解】：
// `..` 必须留到 resolveLeftToRight 里逐段处理，否则 `s/../jwt.key`（s 是指向
// /app/data 的软链）会先被消成 `<work>/jwt.key`，与内核从左到右的解析相反。
func rawAbs(p, workingDir string) string {
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = strings.TrimSuffix(home, string(filepath.Separator)) + "/" +
				strings.TrimPrefix(strings.TrimPrefix(p, "~"), "/")
		}
	}
	if !filepath.IsAbs(p) {
		base := workingDir
		if base == "" {
			if cwd, err := os.Getwd(); err == nil {
				base = cwd
			} else {
				base = string(filepath.Separator)
			}
		}
		p = strings.TrimSuffix(base, string(filepath.Separator)) + "/" + p
	}
	if p == "" {
		return string(filepath.Separator)
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// lexicalAbs 保留历史词法归一行为，仅供 shellBases 在符号链接解析失败时的兜底
// （真正打开文件时仍由 resolveReal 逐段解析并 fail-closed）。
func lexicalAbs(p, base string) string {
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) && base != "" {
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

func splitRawSegments(p string) []string {
	var out []string
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." {
			continue
		}
		out = append(out, seg)
	}
	return out
}

func joinLiteral(base string, segs ...string) string {
	out := strings.TrimSuffix(base, string(filepath.Separator))
	for _, s := range segs {
		if s != "" {
			out += string(filepath.Separator) + s
		}
	}
	if out == "" {
		return string(filepath.Separator)
	}
	return out
}

// resolveLeftToRight 按内核语义从左到右解析绝对路径（P0-2，Tier-0 A-16）：
//   - `..` 弹出【已现形前缀】的最后一段，而不是对原始串做词法消解；
//   - 遇符号链接，先对「已现形前缀 + 链接目标」做 EvalSymlinks 现形（含整条链接链），
//     再继续处理后续段（含 `..`）：W 下 `ln -s /app/data s` 时 `s/../jwt.key`
//     现形为 `/app/jwt.key`，而不再被词法 Clean 误判为 `<W>/jwt.key`；
//   - 悬空/成环/非 ENOENT 错误（ENOTDIR、EACCES 等）一律报错 fail-closed；
//   - 首个不存在的段即停并把剩余字面段拼回（写新文件的常态），但若不存在段后
//     仍有 `..` 则内核必然失败，同样 fail-closed；
//   - stopAtGlob=true 时遇到首个含 glob 元字符的段即停，把该段及后续按字面拼回，
//     供 glob 模式层与展开层复用（prefix 中的软链已按内核口径现形）。
func resolveLeftToRight(abs string, stopAtGlob bool) (string, error) {
	queue := splitRawSegments(abs)
	cur := string(filepath.Separator)
	follows := 0
	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := joinLiteral(cur, seg)
		if stopAtGlob && HasGlobMeta(seg) {
			// A-P1-1：glob 段之后的 .. 不能交给 filepath.Clean/Glob 词法消解——
			// 内核对软链+.. 是从左到右现形的（s*/../jwt.key，s* 现形为指向 /app/data
			// 的软链 s），词法消解会丢掉软链语义而放行。含 glob 且余段含 .. 一律
			// fail-closed，不拼接余段返回。
			for _, rest := range queue {
				if rest == ".." {
					return "", fmt.Errorf("路径 %q 在 glob 段后仍有回溯（..）——按拒绝处理", abs)
				}
			}
			return joinLiteral(next, queue...), nil
		}
		fi, err := os.Lstat(next)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("无法解析真实路径 %q（%s: %w）", abs, next, err)
			}
			for _, rest := range queue {
				if rest == ".." {
					return "", fmt.Errorf("路径 %q 在不存在段后仍有回溯——按拒绝处理", abs)
				}
			}
			return joinLiteral(next, queue...), nil
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		follows++
		if follows > maxSymlinkFollows {
			return "", fmt.Errorf("符号链接链过长或成环 %q——按拒绝处理", abs)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", fmt.Errorf("无法读取符号链接 %q: %w", next, err)
		}
		targetPath := target
		if !filepath.IsAbs(target) {
			targetPath = joinLiteral(cur, target)
		}
		real, err := filepath.EvalSymlinks(targetPath)
		if err != nil {
			return "", fmt.Errorf("悬空符号链接 %q（跟随目标 %q 不存在或成环）——按拒绝处理", next, target)
		}
		cur = real
	}
	return cur, nil
}

// resolveReal 返回 p 的真实路径（A-11，0.15.80；P0-2 改为逐段解析）。
//   - 相对路径按 workingDir 拼全（为空回落进程 CWD）；~ 先展开；
//   - 每一段按内核顺序现形：软链先 EvalSymlinks，再处理后续 `..`；
//   - 路径尚不存在（写新文件的常态）→ 返回已现形前缀 + 剩余字面段；
//   - 悬空/成环符号链接及其余解析失败 → 直接报错，由调用方 fail-closed 拒绝。
//
// 全包的路径解析统一走这里（Check 与 tokens.go 的真实路径层共用）。
func resolveReal(p, workingDir string) (string, error) {
	return resolveLeftToRight(rawAbs(p, workingDir), false)
}
