package agent

// K-05（0.15.231）idscan 离线身份扫描的匹配内核。
//
// 这是**纯函数**：输入资产行 + 指纹表，输出候选；不读网络、不写资产表。扫描的
// 编排（读资产、查流量录制覆盖率、落库）在 server/idscan_api.go——本文件不持有
// 任何 I/O 依赖，是「全程离线比对、不主动发包」的结构性保证。
//
// 卡面把类型与 (d *DB) 方法都写在 package agent：Go 里无法给别的包的类型定义
// 方法，所以持久化类型与 DB 方法落 db/idscan.go，这里只留匹配函数（签名按卡面）。

import (
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// MatchIDScanSignatures：输入资产行 + 指纹表，输出候选；不读网络，不写资产表。
//
// 匹配规则（一律不区分大小写）：
//
//	favicon_mmh3  等值        assets.favicon_mmh3
//	page_title    子串        assets.page_title
//	technologies  任一元素等值 assets.technologies
//	build_path    子串        assets.url（数据源差异见 db.IDScanFieldBuildPath）
//
// 同一产品的多条命中聚合成一个候选：置信度取最高、SignatureID 取最佳命中、
// MatchedOn 列出全部「字段:匹配值」（可复核）。不命中不产出——调用方对未产出
// 的资产不写库。
func MatchIDScanSignatures(asset db.Asset, sigs []db.IDScanSignature) []db.IDScanCandidate {
	type agg struct {
		best    db.IDScanSignature
		matched []string
	}
	byProduct := map[string]*agg{}
	order := []string{}

	favicon := strings.ToLower(strings.TrimSpace(asset.FaviconMMH3))
	title := strings.ToLower(asset.PageTitle)
	rawURL := strings.ToLower(asset.URL)
	techs := make([]string, 0, len(asset.Technologies))
	for _, t := range asset.Technologies {
		techs = append(techs, strings.ToLower(strings.TrimSpace(t)))
	}

	for _, s := range sigs {
		pat := strings.ToLower(strings.TrimSpace(s.Pattern))
		if pat == "" {
			continue // 空匹配值不参与（库层校验本就拒绝，纯函数自身也要稳）
		}
		var hit bool
		switch s.Field {
		case db.IDScanFieldFavicon:
			hit = favicon != "" && favicon == pat
		case db.IDScanFieldPageTitle:
			hit = title != "" && strings.Contains(title, pat)
		case db.IDScanFieldTechnologies:
			hit = len(techs) > 0 && slices.Contains(techs, pat)
		case db.IDScanFieldBuildPath:
			hit = rawURL != "" && strings.Contains(rawURL, pat)
		}
		if !hit {
			continue
		}
		a := byProduct[s.Product]
		if a == nil {
			a = &agg{best: s}
			byProduct[s.Product] = a
			order = append(order, s.Product)
		}
		a.matched = append(a.matched, s.Field+":"+s.Pattern)
		if db.IDScanConfidenceRank(s.Confidence) < db.IDScanConfidenceRank(a.best.Confidence) {
			a.best = s
		}
	}
	if len(order) == 0 {
		return nil
	}
	slices.Sort(order) // 产品名序稳定：输出不随指纹表顺序漂移
	out := make([]db.IDScanCandidate, 0, len(order))
	for _, p := range order {
		a := byProduct[p]
		out = append(out, db.IDScanCandidate{
			AssetID: asset.ID, Product: p, Confidence: a.best.Confidence,
			SignatureID: a.best.ID, MatchedOn: strings.Join(a.matched, "; "),
		})
	}
	return out
}

// IDScanHostOf 给出资产用于流量覆盖率比对的 host：域名优先、其次 IP、再次取
// URL 的主机名；一律经 idScanNormHost 归一化（端口不计——录制侧 host 有带/不带
// 端口两种写法，两边归一化到同一个主机名）。无法得出时回空串（调用方按「无录制」
// 处理）。
func IDScanHostOf(asset db.Asset) string {
	if v := idScanNormHost(asset.Domain); v != "" {
		return v
	}
	if v := idScanNormHost(asset.IP); v != "" {
		return v
	}
	raw := strings.TrimSpace(asset.URL)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil {
		return idScanNormHost(u.Hostname())
	}
	return ""
}

// idScanNormHost：小写、去空白、去端口、IPv6 字面量去方括号。
func idScanNormHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil && host != "" {
		h = host
	}
	return strings.Trim(h, "[]")
}

// IDScanCoveredHosts 把流量录制侧的 host 列表归一化成集合（去端口、小写）。
func IDScanCoveredHosts(hosts []string) map[string]bool {
	out := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		if h = idScanNormHost(h); h != "" {
			out[h] = true
		}
	}
	return out
}
