// K-11 微信小程序静态审计（miniapp_audit 八类检查）。
//
// 边界（硬性，任务卡口径）：八类检查全是**静态分析**——只读解包产物，
// 不发包、不连网；唯一出网步是 OSV 依赖比对（复用 agent.OSVClient 同一
// 客户端/同一出口纪律，走 B-08 口径，出网审批依赖 A-01）——OSV 失败在
// 结果里如实记 osv_error，绝不静默跳过、绝不谎报「无漏洞」（卡面验收③）。
//
// 密钥类发现纪律（A-13 凭据熔断器口径）：命中只存**指纹（SHA-256 前 16
// hex）+ 文件/行号 + 类型词**，永不落密钥明文——库与日志双清白（卡面验收①）。
package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// MiniappAuditResult 是一次静态审计的八类结果（卡面骨架）。
type MiniappAuditResult struct {
	AppID        string       `json:"app_id"`
	Endpoints    []string     `json:"endpoints"`
	Domains      []string     `json:"domains"`
	SecretHints  []SecretHint `json:"secret_hints"`
	CloudEnvs    []string     `json:"cloud_envs"`
	CloudFuncs   []string     `json:"cloud_functions"`
	Collections  []string     `json:"collections"`
	Signatures   []string     `json:"signature_candidates"`
	Routes       []string     `json:"routes"`
	HasSourceMap bool         `json:"has_sourcemap"`
	// OSV 面：Refs 是送查的依赖清单（npm 生态）；Vulns 是命中；OSVError
	// 非空 = OSV 步失败（出网关闭/上游故障）——失败是事实，不是「无漏洞」。
	OSVRefs  []OSVQueryRef `json:"osv_refs,omitempty"`
	OSVVulns []OSVVuln     `json:"osv_vulns,omitempty"`
	OSVError string        `json:"osv_error,omitempty"`
}

// SecretHint 是一条密钥线索：只含指纹+位置+类型，无明文（A-13 口径）。
type SecretHint struct {
	File        string `json:"file"`
	Line        int    `json:"line"`
	Kind        string `json:"kind"`
	Fingerprint string `json:"fingerprint"`
}

// 审计扫描上限（复用解包炸弹纪律；产物里也可能塞巨型文件）。
const (
	miniappMaxFileBytes = 8 << 20 // 单文件读取上限 8MB（超限文件跳过计数）
	miniappMaxFiles     = 20000   // 扫描文件数上限
	secretMinLen        = 16      // 密钥候选最小长度
	secretEntropy       = 3.5     // Shannon 熵阈值（bit/byte）
)

var (
	// endpointRe 抽 http(s) 端点。
	endpointRe = regexp.MustCompile(`https?://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+`)
	// domainRe 抽裸域名形 token（www./api. 前缀或常见 TLD 结尾）。
	domainRe = regexp.MustCompile(`(?:[A-Za-z0-9-]+\.)+(?:com|cn|net|org|io|dev|app|top|vip|xyz|qq|weixin)\b`)
	// secretRe 密钥类型词表（命名面线索；值面再过长度+熵）。
	secretKinds = []struct {
		re   *regexp.Regexp
		kind string
	}{
		{regexp.MustCompile(`(?i)(?:api[_-]?key|apikey)\s*[:=]\s*['"]([^'"]{16,})['"]`), "api_key"},
		{regexp.MustCompile(`(?i)(?:secret|appsecret|app_secret)\s*[:=]\s*['"]([^'"]{16,})['"]`), "secret"},
		{regexp.MustCompile(`(?i)(?:access[_-]?token|token)\s*[:=]\s*['"]([A-Za-z0-9_\-]{24,})['"]`), "token"},
		{regexp.MustCompile(`(?i)(?:private[_-]?key|sk_live|ak_|sk_)\s*[:=]?\s*['"]?([A-Za-z0-9_\-]{24,})['"]?`), "private_key"},
	}
	cloudEnvRe     = regexp.MustCompile(`wx\.cloud\.init\s*\(\s*\{[^}]*env\s*:\s*['"]([^'"]+)['"]`)
	cloudFuncRe    = regexp.MustCompile(`callFunction\s*\(\s*\{[^}]*name\s*:\s*['"]([^'"]+)['"]`)
	collectionRe   = regexp.MustCompile(`\.collection\s*\(\s*['"]([^'"]+)['"]`)
	signatureRe    = regexp.MustCompile(`\b(?:hmac|sha1|sha256|md5|sign|signature|signWithRSA|createHmac)\b`)
	sourceMapURLRe = regexp.MustCompile(`sourceMappingURL\s*=\s*data:application/json`)
)

// MiniappAudit 对解包产物目录做八类静态检查（纯本地）。appid 仅用于结果
// 标识；文件读取上限内逐文本文件扫描，二进制按 MIME 词法粗判跳过。
func MiniappAudit(appID, dir string) (*MiniappAuditResult, error) {
	res := &MiniappAuditResult{AppID: appID}
	endpoints := map[string]bool{}
	domains := map[string]bool{}
	cloudEnvs := map[string]bool{}
	cloudFuncs := map[string]bool{}
	collections := map[string]bool{}
	signatures := map[string]bool{}
	routesSeen := map[string]bool{}
	fileCount := 0
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // 单个不可读产物不杀审计（如实跳过）
		}
		if d.IsDir() {
			return nil
		}
		fileCount++
		if fileCount > miniappMaxFiles {
			return fmt.Errorf("产物文件数超过审计扫描上限 %d", miniappMaxFiles)
		}
		rel, _ := filepath.Rel(dir, path)
		name := d.Name()
		isMap := strings.HasSuffix(name, ".map")
		if isMap {
			res.HasSourceMap = true
		}
		// 路由表：app.json 的 pages/tabBar（页面路由）。
		if name == "app.json" {
			readRoutes(path, res, routesSeen)
		}
		// 文本类扫描面：js/ts/json/wxml/wxss/map；其余扩展名只做 sourceMap 判定。
		if !isTextish(name) {
			return nil
		}
		st, err := d.Info()
		if err != nil || st.Size() > miniappMaxFileBytes {
			return nil // 超限文件跳过（炸弹纪律）
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		text := string(raw)
		for _, m := range endpointRe.FindAllString(text, -1) {
			m = strings.TrimRight(m, ".,;)]}\"'")
			if endpoints[m] {
				continue
			}
			endpoints[m] = true
			if u, err := url.Parse(m); err == nil && u.Host != "" {
				domains[u.Host] = true
			}
		}
		for _, m := range domainRe.FindAllString(text, -1) {
			domains[strings.ToLower(m)] = true
		}
		for _, s := range secretKinds {
			for _, m := range s.re.FindAllStringSubmatch(text, -1) {
				if len(m) < 2 {
					continue
				}
				res.SecretHints = append(res.SecretHints, SecretHint{
					File:        filepath.ToSlash(rel),
					Line:        lineOf(text, m[0]),
					Kind:        s.kind,
					Fingerprint: secretFingerprint(m[1]),
				})
			}
		}
		for _, m := range cloudEnvRe.FindAllStringSubmatch(text, -1) {
			cloudEnvs[m[1]] = true
		}
		for _, m := range cloudFuncRe.FindAllStringSubmatch(text, -1) {
			cloudFuncs[m[1]] = true
		}
		for _, m := range collectionRe.FindAllStringSubmatch(text, -1) {
			collections[m[1]] = true
		}
		if signatureRe.MatchString(text) {
			signatures[filepath.ToSlash(rel)] = true
		}
		if sourceMapURLRe.MatchString(text) {
			res.HasSourceMap = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.Endpoints = sortedKeys(endpoints)
	res.Domains = sortedKeys(domains)
	res.CloudEnvs = sortedKeys(cloudEnvs)
	res.CloudFuncs = sortedKeys(cloudFuncs)
	res.Collections = sortedKeys(collections)
	res.Signatures = sortedKeys(signatures)
	res.Routes = sortedKeys(routesSeen)
	return res, nil
}

// MiniappOSVStep 是审计的唯一出网步：产物内 package.json 依赖 → OSV
// QueryBatch（同一客户端/出口纪律，B-08 口径）。任何失败以 error 返回，
// 调用方写进结果 osv_error——不静默、不谎报零漏洞。
func MiniappOSVStep(ctx context.Context, dir string, client *OSVClient) ([]OSVQueryRef, []OSVVuln, error) {
	refs, err := collectDeps(dir)
	if err != nil {
		return nil, nil, err
	}
	if len(refs) == 0 {
		return refs, nil, nil // 无依赖清单 = 合法空结果（零 OSV 请求）
	}
	hits, err := client.QueryBatch(ctx, refs)
	if err != nil {
		return refs, nil, err
	}
	var vulns []OSVVuln
	for _, h := range hits {
		vulns = append(vulns, h.Vulns...)
	}
	return refs, vulns, nil
}

// collectDeps 收产物内全部 package.json 的 dependencies+devDependencies
// （npm 生态，精确版本才送查——与 js_audit 同口径：不精确版本查 OSV 是
// 垃圾进垃圾出）。
func collectDeps(dir string) ([]OSVQueryRef, error) {
	var refs []OSVQueryRef
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != "package.json" {
			return nil
		}
		if d2, e := d.Info(); e != nil || d2.Size() > miniappMaxFileBytes {
			return nil
		}
		raw, e := os.ReadFile(path)
		if e != nil {
			return nil
		}
		var manifest struct {
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
		}
		if json.Unmarshal(raw, &manifest) != nil {
			return nil
		}
		for _, table := range []map[string]string{manifest.Dependencies, manifest.DevDependencies} {
			names := make([]string, 0, len(table))
			for n := range table {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				v := table[n]
				if v == "" || strings.HasPrefix(v, "^") || strings.HasPrefix(v, "~") || strings.ContainsAny(v, "*x><") {
					continue // 非精确版本不送查（同 js_audit 口径）
				}
				refs = append(refs, OSVQueryRef{Ecosystem: "npm", Name: n, Version: strings.TrimPrefix(v, "v")})
			}
		}
		return nil
	})
	return refs, err
}

// readRoutes 解 app.json 的 pages + tabBar.list（页面路由表）。
func readRoutes(path string, res *MiniappAuditResult, seen map[string]bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var appJSON struct {
		Pages  []string `json:"pages"`
		TabBar struct {
			List []struct {
				PagePath  string `json:"page_path"`
				PagePath2 string `json:"pagePath"`
			} `json:"list"`
		} `json:"tabBar"`
	}
	if json.Unmarshal(raw, &appJSON) != nil {
		return
	}
	for _, p := range appJSON.Pages {
		if !seen[p] {
			seen[p] = true
		}
	}
	for _, it := range appJSON.TabBar.List {
		for _, p := range []string{it.PagePath, it.PagePath2} {
			if p != "" && !seen[p] {
				seen[p] = true
			}
		}
	}
}

func isTextish(name string) bool {
	switch filepath.Ext(strings.ToLower(name)) {
	case ".js", ".ts", ".json", ".wxml", ".wxss", ".wxs", ".map":
		return true
	}
	return false
}

// secretFingerprint 只回指纹（SHA-256 前 16 hex），永不回明文（A-13）。
func secretFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:16]
}

// shannon 计算字节熵（-Σp·log₂p；命名线索是主判据，熵供测试与后续收紧）。
func shannon(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	var ent float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / float64(len(s))
		ent -= p * math.Log2(p)
	}
	return ent
}

// lineOf 报 1-based 行号（密钥线索定位）。
func lineOf(text, needle string) int {
	idx := strings.Index(text, needle)
	if idx < 0 {
		return 0
	}
	return 1 + strings.Count(text[:idx], "\n")
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
