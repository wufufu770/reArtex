package db

// K-05（0.15.231）idscan 离线身份扫描器的数据层：指纹库 + 候选表。
//
// 纪律（卡面口径）：
//   - 指纹条目**须带来源**，来源不明的条目不入库——SaveIDScanSignature 是唯一写
//     入口，空来源直接拒绝（内置条目逐条带官方出处，核实不到的不内置）；
//   - 匹配本身是纯函数（agent/idscan.go），本层只存取；扫描不写任何资产字段；
//   - 候选的复核状态只走 pending → confirmed/false_positive 单向迁移；复核
//     **不产生 finding**（转 finding 仍走 agent 的 report_finding 审批，本层没有
//     任何写 findings 的路径）；
//   - 重扫保留复核结论：命中的行 upsert（状态不动），本轮未命中的**仅 pending**
//     行被清理——复核过的行是历史事实。

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

//go:embed schema_idscan.sql
var idscanSchemaSQL string

var idscanSchemaReady sync.Map

// EnsureIDScanSchema 幂等补上 idscan 两表。启动期用迁移连接调用。
func (d *DB) EnsureIDScanSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := idscanSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(idscanSchemaSQL); err != nil {
		return err
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	idscanSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// 匹配字段（卡面枚举）。
const (
	IDScanFieldFavicon      = "favicon_mmh3" // 等值：assets.favicon_mmh3
	IDScanFieldPageTitle    = "page_title"   // 子串：assets.page_title
	IDScanFieldTechnologies = "technologies" // 等值：assets.technologies 任一元素
	// IDScanFieldBuildPath 的数据源是 assets.url（子串）。卡面枚举里有它但没核实
	// 过资产字段来源（卡面第 2 步只点名上面三个已核实的 Asset 字段），全仓也没有
	// build_path 字段——这里取 URL 做子串匹配，不让它成为存了却永不命中的死字段
	// （已登记差异）。
	IDScanFieldBuildPath = "build_path"
)

// 置信度（卡面枚举）。
const (
	IDScanConfidenceHigh   = "high"
	IDScanConfidenceMedium = "medium"
	IDScanConfidenceLow    = "low"
)

// 复核状态（卡面枚举）。
const (
	IDScanStatusPending       = "pending"
	IDScanStatusConfirmed     = "confirmed"
	IDScanStatusFalsePositive = "false_positive"
)

// IDScanConfidenceRank 给排序用：high 最前。
func IDScanConfidenceRank(c string) int {
	switch c {
	case IDScanConfidenceHigh:
		return 0
	case IDScanConfidenceMedium:
		return 1
	default:
		return 2
	}
}

// IDScanSignature 是一条指纹。
type IDScanSignature struct {
	ID         int64  `json:"id"`
	Product    string `json:"product"`
	Field      string `json:"field"` // favicon_mmh3 | page_title | technologies | build_path
	Pattern    string `json:"pattern"`
	Confidence string `json:"confidence"` // high | medium | low
	Source     string `json:"source"`
}

// IDScanCandidate 是一条候选（暴露的控制台/管理后台）。
type IDScanCandidate struct {
	ID          int64      `json:"id"`
	AssetID     int64      `json:"asset_id"`
	Product     string     `json:"product"`
	Confidence  string     `json:"confidence"`
	HasTraffic  bool       `json:"has_traffic"` // exchanges 表里有无该 host 的录制
	Status      string     `json:"status"`      // pending | confirmed | false_positive
	MatchedOn   string     `json:"matched_on,omitempty"`
	SignatureID int64      `json:"signature_id,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ReviewedAt  *time.Time `json:"reviewed_at,omitempty"`
	// Asset 是列表接口联表带出的展示摘要；匹配阶段不填。
	Asset *IDScanAssetInfo `json:"asset,omitempty"`
}

// IDScanAssetInfo 是候选所属资产的展示摘要。
type IDScanAssetInfo struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Domain    string `json:"domain"`
	IP        string `json:"ip"`
	URL       string `json:"url"`
	PageTitle string `json:"page_title"`
}

// ErrIDScanSourceRequired：指纹条目没有来源。
var ErrIDScanSourceRequired = errors.New("指纹条目必须带来源（来源不明不入库）")

// ValidateIDScanSignature 规整并校验一条指纹（就地规整字段）。
func ValidateIDScanSignature(s *IDScanSignature) error {
	if s == nil {
		return errors.New("指纹不能为空")
	}
	s.Product = strings.TrimSpace(s.Product)
	s.Pattern = strings.TrimSpace(s.Pattern)
	s.Source = strings.TrimSpace(s.Source)
	s.Field = strings.TrimSpace(s.Field)
	s.Confidence = strings.ToLower(strings.TrimSpace(s.Confidence))
	if s.Product == "" {
		return errors.New("产品名不能为空")
	}
	if s.Pattern == "" {
		return errors.New("匹配值不能为空")
	}
	switch s.Field {
	case IDScanFieldFavicon, IDScanFieldPageTitle, IDScanFieldTechnologies, IDScanFieldBuildPath:
	default:
		return errors.New("匹配字段只能是 favicon_mmh3|page_title|technologies|build_path")
	}
	if s.Confidence == "" {
		s.Confidence = IDScanConfidenceMedium
	}
	switch s.Confidence {
	case IDScanConfidenceHigh, IDScanConfidenceMedium, IDScanConfidenceLow:
	default:
		return errors.New("置信度只能是 high|medium|low")
	}
	if s.Source == "" {
		return ErrIDScanSourceRequired
	}
	return nil
}

// BuiltinIDScanSignatures 是初始内置指纹：只收能从官方来源逐条核实的标题/路径类
// 条目（来源字段即出处）。favicon 哈希类没有开源可核实的出处，不内置——operator
// 可自行录入（录入时同样必须带来源）。
func BuiltinIDScanSignatures() []IDScanSignature {
	return []IDScanSignature{
		{
			Product: "Kubernetes Dashboard", Field: IDScanFieldPageTitle, Pattern: "Kubernetes Dashboard",
			Confidence: IDScanConfidenceHigh,
			Source:     "https://github.com/kubernetes/dashboard/blob/master/modules/web/src/index.html（<title>Kubernetes Dashboard</title>）",
		},
		{
			Product: "Swagger UI", Field: IDScanFieldPageTitle, Pattern: "Swagger UI",
			Confidence: IDScanConfidenceHigh,
			Source:     "https://github.com/swagger-api/swagger-ui/blob/master/dist/index.html（<title>Swagger UI</title>）",
		},
		{
			Product: "Jenkins", Field: IDScanFieldPageTitle, Pattern: "- Jenkins",
			Confidence: IDScanConfidenceMedium,
			Source:     "https://github.com/jenkinsci/jenkins/blob/master/core/src/main/resources/lib/layout/layout.jelly（标题模板 appendIfNotNull(title, ' - Jenkins', 'Jenkins')）",
		},
		{
			Product: "Apache Tomcat Manager", Field: IDScanFieldBuildPath, Pattern: "/manager/html",
			Confidence: IDScanConfidenceHigh,
			Source:     "https://tomcat.apache.org/tomcat-10.1-doc/manager-howto.html（HTML 管理界面位于 /manager/html）",
		},
		{
			Product: "WordPress", Field: IDScanFieldBuildPath, Pattern: "/wp-login.php",
			Confidence: IDScanConfidenceHigh,
			Source:     "https://github.com/WordPress/WordPress/blob/master/wp-login.php（核心登录脚本）",
		},
		{
			Product: "WordPress", Field: IDScanFieldPageTitle, Pattern: "— WordPress",
			Confidence: IDScanConfidenceMedium,
			Source:     "https://github.com/WordPress/WordPress/blob/master/wp-login.php（登录页标题格式「%1$s ‹ %2$s — WordPress」）",
		},
		{
			Product: "Spring Boot Actuator", Field: IDScanFieldBuildPath, Pattern: "/actuator",
			Confidence: IDScanConfidenceMedium,
			Source:     "https://docs.spring.io/spring-boot/reference/actuator/endpoints.html（端点默认基路径 /actuator）",
		},
	}
}

// SeedIDScanSignatures 把内置指纹入库（首插优先：operator 改过的条目不被覆盖）。
// 回新插入的条数。
//
// 一次往返而不是逐条往返：db.Open 每次启动都调它，而首插优先意味着绝大多数
// 启动是全量 ON CONFLICT DO NOTHING 的空转——逐条 INSERT 把 N 次网络往返摊到
// 每一次启动上（server 套件实测 741 次 Open）。改成单条 UNNEST 批量插入后语义
// 不变：校验仍逐条先做（内置条目自身不合规仍是代码错误，直接暴露）、冲突仍是
// DO NOTHING（operator 改写不被覆盖）、返回值仍是新插入条数。唯一差别是校验
// 失败时**一条都不插**（原来会留下前 k 条）——内置条目是常量，校验失败只可能是
// 代码错误，全有或全无比留半份更正确。
func (d *DB) SeedIDScanSignatures() (int, error) {
	if err := d.EnsureIDScanSchema(); err != nil {
		return 0, err
	}
	builtins := BuiltinIDScanSignatures()
	if len(builtins) == 0 {
		return 0, nil
	}
	products := make([]string, 0, len(builtins))
	fields := make([]string, 0, len(builtins))
	patterns := make([]string, 0, len(builtins))
	confidences := make([]string, 0, len(builtins))
	sources := make([]string, 0, len(builtins))
	for _, s := range builtins {
		row := s
		if err := ValidateIDScanSignature(&row); err != nil {
			return 0, err // 内置条目自身不合规=代码错误，直接暴露
		}
		products = append(products, row.Product)
		fields = append(fields, row.Field)
		patterns = append(patterns, row.Pattern)
		confidences = append(confidences, row.Confidence)
		sources = append(sources, row.Source)
	}
	res, err := d.Exec(`INSERT INTO idscan_signatures(product, field, pattern, confidence, source)
SELECT * FROM UNNEST($1::text[], $2::text[], $3::text[], $4::text[], $5::text[])
ON CONFLICT (product, field, pattern) DO NOTHING`,
		products, fields, patterns, confidences, sources)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("读取内置指纹入库结果失败: %w", err)
	}
	return int(n), nil
}

// ListIDScanSignatures 读全部指纹（产品名、字段序）。
func (d *DB) ListIDScanSignatures() ([]*IDScanSignature, error) {
	if err := d.EnsureIDScanSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, product, field, pattern, confidence, source
FROM idscan_signatures ORDER BY product, field, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*IDScanSignature{}
	for rows.Next() {
		var s IDScanSignature
		if err := rows.Scan(&s.ID, &s.Product, &s.Field, &s.Pattern, &s.Confidence, &s.Source); err != nil {
			return nil, err
		}
		out = append(out, &s)
	}
	return out, rows.Err()
}

// ErrIDScanSignatureNotFound：按 id 更新/删除的指纹不存在。
var ErrIDScanSignatureNotFound = errors.New("指纹不存在")

// SaveIDScanSignature 是指纹的唯一写入口（校验不过即拒绝，不落库——含来源为空）。
// ID 为 0 = 新增：按 (product, field, pattern) upsert，回行 id；ID 非 0 = 改既有
// 条目：按 id 更新（否则操作者一改匹配值就会变成新插一行、旧行残留），回同一 id。
func (d *DB) SaveIDScanSignature(s *IDScanSignature) (int64, error) {
	if err := ValidateIDScanSignature(s); err != nil {
		return 0, err
	}
	if err := d.EnsureIDScanSchema(); err != nil {
		return 0, err
	}
	if s.ID > 0 {
		res, err := d.Exec(`UPDATE idscan_signatures SET product=$2, field=$3, pattern=$4, confidence=$5, source=$6
WHERE id=$1`, s.ID, s.Product, s.Field, s.Pattern, s.Confidence, s.Source)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("读取更新指纹结果失败: %w", err)
		}
		if n == 0 {
			return 0, ErrIDScanSignatureNotFound
		}
		return s.ID, nil
	}
	var id int64
	err := d.QueryRow(`INSERT INTO idscan_signatures(product, field, pattern, confidence, source)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (product, field, pattern) DO UPDATE SET confidence=EXCLUDED.confidence, source=EXCLUDED.source
RETURNING id`, s.Product, s.Field, s.Pattern, s.Confidence, s.Source).Scan(&id)
	return id, err
}

// DeleteIDScanSignature 删一条指纹。已产生的候选不在此处删——未复核的候选会在
// 下一次扫描时因不再命中被清理。
func (d *DB) DeleteIDScanSignature(id int64) error {
	if err := d.EnsureIDScanSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`DELETE FROM idscan_signatures WHERE id=$1`, id)
	return err
}

// ListIDScanAssets 读参与匹配的资产：至少有一个可匹配字段非空的行
// （favicon 哈希 / 标题 / 技术栈 / URL）。只填匹配与归属要用的字段。
func (d *DB) ListIDScanAssets() ([]*Asset, error) {
	rows, err := d.Query(`SELECT id, COALESCE(type,''), COALESCE(domain,''), COALESCE(ip,''), COALESCE(url,''),
       COALESCE(favicon_mmh3,''), COALESCE(page_title,''), COALESCE(array_to_string(technologies,','),'')
FROM assets
WHERE COALESCE(favicon_mmh3,'')<>'' OR COALESCE(page_title,'')<>'' OR COALESCE(url,'')<>''
   OR array_length(technologies,1) > 0
ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Asset{}
	for rows.Next() {
		var a Asset
		var techs string
		if err := rows.Scan(&a.ID, &a.Type, &a.Domain, &a.IP, &a.URL, &a.FaviconMMH3, &a.PageTitle, &techs); err != nil {
			return nil, err
		}
		if techs != "" {
			a.Technologies = strings.Split(techs, ",")
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// ApplyIDScanCandidates 把一轮扫描的命中结果落库：命中的行 upsert（复核状态
// 不动），本轮未命中的 pending 行与资产已不存在的行被清理。回落库的候选数。
func (d *DB) ApplyIDScanCandidates(cands []*IDScanCandidate) (int, error) {
	if err := d.EnsureIDScanSchema(); err != nil {
		return 0, err
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	hit := make([]int64, 0, len(cands))
	for _, c := range cands {
		var id int64
		err := tx.QueryRow(`INSERT INTO idscan_candidates(asset_id, product, confidence, has_traffic, matched_on, signature_id, updated_at)
VALUES ($1,$2,$3,$4,$5,$6,now())
ON CONFLICT (asset_id, product) DO UPDATE SET
  confidence=EXCLUDED.confidence, has_traffic=EXCLUDED.has_traffic,
  matched_on=EXCLUDED.matched_on, signature_id=EXCLUDED.signature_id, updated_at=now()
RETURNING id`, c.AssetID, c.Product, c.Confidence, c.HasTraffic, c.MatchedOn, c.SignatureID).Scan(&id)
		if err != nil {
			return 0, err
		}
		hit = append(hit, id)
	}
	// 本轮未命中的 pending 候选清理；复核过的行保留（复核结论是历史事实）。
	if _, err := tx.Exec(`DELETE FROM idscan_candidates WHERE status=$1 AND NOT (id = ANY($2))`, IDScanStatusPending, hit); err != nil {
		return 0, err
	}
	// 资产已不存在的候选（含复核过的）不再有意义。
	if _, err := tx.Exec(`DELETE FROM idscan_candidates WHERE asset_id NOT IN (SELECT id FROM assets)`); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(hit), nil
}

// ListIDScanCandidates 读候选（无流量覆盖的在前，置信度高的在前）。status 为空
// = 全部状态；onlyNoTraffic = 只看无流量覆盖。
func (d *DB) ListIDScanCandidates(status string, limit int, onlyNoTraffic bool) ([]*IDScanCandidate, error) {
	if err := d.EnsureIDScanSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	q := `SELECT c.id, c.asset_id, c.product, c.confidence, c.has_traffic, c.status, c.matched_on, c.signature_id,
       c.created_at, c.updated_at, c.reviewed_at,
       (a.id IS NOT NULL), COALESCE(a.type,''), COALESCE(a.domain,''), COALESCE(a.ip,''), COALESCE(a.url,''), COALESCE(a.page_title,'')
FROM idscan_candidates c LEFT JOIN assets a ON a.id=c.asset_id
WHERE 1=1`
	args := []any{}
	if status != "" {
		q += ` AND c.status=` + ph(&args, status)
	}
	if onlyNoTraffic {
		q += ` AND c.has_traffic = FALSE`
	}
	q += ` ORDER BY c.has_traffic ASC,
  CASE c.confidence WHEN 'high' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END, c.id DESC LIMIT ` + ph(&args, limit)
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*IDScanCandidate{}
	for rows.Next() {
		var c IDScanCandidate
		var exists bool
		info := &IDScanAssetInfo{}
		if err := rows.Scan(&c.ID, &c.AssetID, &c.Product, &c.Confidence, &c.HasTraffic, &c.Status, &c.MatchedOn, &c.SignatureID,
			&c.CreatedAt, &c.UpdatedAt, &c.ReviewedAt,
			&exists, &info.Type, &info.Domain, &info.IP, &info.URL, &info.PageTitle); err != nil {
			return nil, err
		}
		if exists {
			info.ID = c.AssetID
			c.Asset = info
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// IDScanCounts 是候选的分面计数（页头汇总）。
type IDScanCounts struct {
	Pending       int64 `json:"pending"`
	Confirmed     int64 `json:"confirmed"`
	FalsePositive int64 `json:"false_positive"`
	NoTraffic     int64 `json:"no_traffic"`
}

// CountIDScanCandidates 回候选分面计数。
func (d *DB) CountIDScanCandidates() (*IDScanCounts, error) {
	if err := d.EnsureIDScanSchema(); err != nil {
		return nil, err
	}
	c := &IDScanCounts{}
	err := d.QueryRow(`SELECT count(*) FILTER (WHERE status='pending'),
       count(*) FILTER (WHERE status='confirmed'),
       count(*) FILTER (WHERE status='false_positive'),
       count(*) FILTER (WHERE has_traffic = FALSE AND status='pending')
FROM idscan_candidates`).Scan(&c.Pending, &c.Confirmed, &c.FalsePositive, &c.NoTraffic)
	return c, err
}

// GetIDScanCandidate 按 id 读一条候选（不存在回 nil）。
func (d *DB) GetIDScanCandidate(id int64) (*IDScanCandidate, error) {
	if err := d.EnsureIDScanSchema(); err != nil {
		return nil, err
	}
	var c IDScanCandidate
	err := d.QueryRow(`SELECT id, asset_id, product, confidence, has_traffic, status, matched_on, signature_id,
       created_at, updated_at, reviewed_at
FROM idscan_candidates WHERE id=$1`, id).Scan(&c.ID, &c.AssetID, &c.Product, &c.Confidence, &c.HasTraffic, &c.Status,
		&c.MatchedOn, &c.SignatureID, &c.CreatedAt, &c.UpdatedAt, &c.ReviewedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ErrIDScanAlreadyReviewed：候选不存在或已复核（复核只能从 pending 出发一次）。
var ErrIDScanAlreadyReviewed = errors.New("候选不存在或已复核")

// ReviewIDScanCandidate 人工复核：仅 pending → confirmed/false_positive。
// 不产生 finding——转 finding 仍走 agent 的 report_finding 审批。
func (d *DB) ReviewIDScanCandidate(id int64, status string) error {
	if status != IDScanStatusConfirmed && status != IDScanStatusFalsePositive {
		return errors.New("复核状态只能是 confirmed|false_positive")
	}
	if err := d.EnsureIDScanSchema(); err != nil {
		return err
	}
	res, err := d.Exec(`UPDATE idscan_candidates SET status=$2, reviewed_at=now() WHERE id=$1 AND status=$3`,
		id, status, IDScanStatusPending)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取复核候选结果失败: %w", err)
	}
	if n == 0 {
		return ErrIDScanAlreadyReviewed
	}
	return nil
}
