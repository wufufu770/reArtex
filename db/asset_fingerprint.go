package db

// I-02（0.15.212）资产 SimHash 指纹——原创实现（不抄任何现有实现）。
//
// 语义：对归一化特征词集算 64 位 SimHash（每个特征 FNV-1a 64 散列，逐位加权
// 求和后按位取符号）；汉明距离 ≤ 阈值判同簇。特征哈希有固定种子 ⇒ 同一特征集
// 在任何进程/任何重跑下得到同一指纹（确定性，可测试断言）。
//
// 安全口径：阈值是代码常量不进 settings（§8 红线：安全阈值不可热改）。

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// AssetSimHashThresholdDefault 是同簇判定的汉明距离阈值（64 位指纹默认 3）。
const AssetSimHashThresholdDefault = 3

// fnv1a64 是特征词的 64 位 FNV-1a 散列（固定偏移/质数 ⇒ 确定性）。
func fnv1a64(s string) uint64 {
	const offset64 = 14695981039346656037
	const prime64 = 1099511628211
	h := uint64(offset64)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

// ComputeAssetSimHash 对特征词集算 64 位 SimHash：逐特征逐位，+1/-1 加权累计，
// 每位按和的符号取值。空特征集返回 0（调用方据 features 非空自行判定有效）。
func ComputeAssetSimHash(features []string) uint64 {
	var weights [64]int
	for _, f := range features {
		if f == "" {
			continue
		}
		h := fnv1a64(f)
		for bit := 0; bit < 64; bit++ {
			if h&(1<<uint(bit)) != 0 {
				weights[bit]++
			} else {
				weights[bit]--
			}
		}
	}
	var out uint64
	for bit := 0; bit < 64; bit++ {
		if weights[bit] > 0 {
			out |= 1 << uint(bit)
		}
	}
	return out
}

// SimHashHammingDistance 返回两个 64 位指纹的汉明距离。
func SimHashHammingDistance(a, b uint64) int {
	x := a ^ b
	n := 0
	for x != 0 {
		x &= x - 1
		n++
	}
	return n
}

// AssetFingerprintFeaturesFromAsset 从 assets 行特征列构造 SimHash 特征词集：
// 技术栈 token / 类型 / 服务类型 / 类别 / URL 路径词干 / 参数名 / 页面标题词。
// 全部归一化（小写、trim）；空值跳过。
func AssetFingerprintFeaturesFromAsset(assetType, serviceType, category, url, pageTitle string,
	technologies, params []string) []string {
	seen := map[string]struct{}{}
	add := func(parts ...string) {
		for _, p := range parts {
			if p == "" {
				continue
			}
			seen[normalizeFingerprintToken(p)] = struct{}{}
		}
	}
	add("type:"+assetType, "svc:"+serviceType, "cat:"+category)
	for _, t := range technologies {
		add("tech:" + t)
	}
	for _, stem := range urlPathStems(url) {
		add("path:" + stem)
	}
	for _, p := range params {
		add("param:" + p)
	}
	for _, w := range splitWords(pageTitle) {
		add("title:" + w)
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

// AssetFingerprint 是一条资产端点指纹行。
type AssetFingerprint struct {
	AssetID  int64    `json:"asset_id"`
	SimHash  uint64   `json:"simhash"`
	Features []string `json:"features"`
}

// UpsertAssetFingerprint 记/刷新一条资产指纹（enrich 重算的落点；差异登记：
// 现挂于 playbook 沉淀/查询路径懒算 + upsert，不做 enrich 实时钩子）。
func (d *DB) UpsertAssetFingerprint(assetID int64, fingerprint uint64, features []string) error {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return err
	}
	if assetID <= 0 {
		return fmt.Errorf("资产 id 不合法: %d", assetID)
	}
	fj, _ := json.Marshal(features)
	_, err := d.Exec(`
INSERT INTO playbook_asset_fingerprints(asset_id, simhash, features, updated_at)
VALUES($1,$2,$3,now())
ON CONFLICT (asset_id) DO UPDATE SET simhash=EXCLUDED.simhash, features=EXCLUDED.features, updated_at=now()`,
		assetID, int64(fingerprint), string(fj))
	if err != nil {
		return fmt.Errorf("写资产指纹失败: %w", err)
	}
	return nil
}

// FindSameClusterAssets 返回与给定指纹汉明距离 <= maxDistance 的资产 id 列表
// （指纹量不大时全表扫 + 汉明比较；量大时再分段索引优化——登记）。
func (d *DB) FindSameClusterAssets(fingerprint uint64, maxDistance int) ([]int64, error) {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT asset_id, simhash FROM playbook_asset_fingerprints`)
	if err != nil {
		return nil, fmt.Errorf("读资产指纹失败: %w", err)
	}
	defer rows.Close()
	out := []int64{}
	for rows.Next() {
		var id int64
		var fp int64
		if err := rows.Scan(&id, &fp); err != nil {
			return nil, fmt.Errorf("扫描资产指纹失败: %w", err)
		}
		if SimHashHammingDistance(fingerprint, uint64(fp)) <= maxDistance {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// AssetFingerprintByID 读单条资产指纹（无行返回 (nil, nil)）。
func (d *DB) AssetFingerprintByID(assetID int64) (uint64, []string, error) {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return 0, nil, err
	}
	var fp int64
	var fj string
	err := d.QueryRow(`SELECT simhash, features FROM playbook_asset_fingerprints WHERE asset_id=$1`, assetID).
		Scan(&fp, &fj)
	if err != nil && errors.Is(err, sql.ErrNoRows) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("读资产指纹失败: %w", err)
	}
	var features []string
	_ = json.Unmarshal([]byte(fj), &features)
	return uint64(fp), features, nil
}

// normalizeFingerprintToken / urlPathStems / splitWords 是特征归一化的小工具
//（本文件私有；JSONB 序列化在调用方）。
func normalizeFingerprintToken(s string) string {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			out = append(out, r+('a'-'A'))
		case r == ' ' || r == '\t':
			out = append(out, '-')
		default:
			out = append(out, r)
		}
	}
	return string(out)
}

// urlPathStems 取 URL 路径的段词干（前 3 段，去掉查询串）。
func urlPathStems(rawURL string) []string {
	// 去 scheme://host
	s := rawURL
	for _, sep := range []string{"://"} {
		if i := indexSubstring(s, sep); i >= 0 {
			s = s[i+len(sep):]
			if j := indexSubstring(s, "/"); j >= 0 {
				s = s[j:]
			} else {
				s = ""
			}
		}
	}
	if i := indexSubstring(s, "?"); i >= 0 {
		s = s[:i]
	}
	stems := []string{}
	cur := ""
	for _, r := range s {
		if r == '/' {
			if cur != "" {
				stems = append(stems, cur)
				if len(stems) >= 3 {
					return stems
				}
				cur = ""
			}
			continue
		}
		cur += string(r)
	}
	if cur != "" && len(stems) < 3 {
		stems = append(stems, cur)
	}
	return stems
}

func indexSubstring(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// splitWords 按非字母数字切词（标题词袋）。
func splitWords(s string) []string {
	out := []string{}
	cur := ""
	for _, r := range s {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if isAlnum {
			cur += string(r)
			continue
		}
		if cur != "" {
			out = append(out, cur)
			cur = ""
		}
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
