package db

// K-01（0.15.226）Nuclei POC 库与订阅的存取层。
//
// 纪律（卡面口径）：
//   - 模板只读引用：入库唯一路径是 SyncNucleiSourceTemplates（同步器事务写：
//     旧模板整替 + 新模板批量入 + 同步 run 记录同事务落），检索/详情/agent 工具
//     全部只读——db 层没有单模板写接口，模板本身不可被 agent 改写；
//   - 订阅源是 operator 配置面（Save/Delete 有审计在 server 层落链）；
//   - 同步 run 三步制：任何一步失败都 RecordNucleiSyncRun（error 字段），不静默。

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed schema_nuclei.sql
var nucleiSchemaSQL string

var nucleiSchemaReady sync.Map

// EnsureNucleiSchema 幂等补上 nuclei 三表。启动期用迁移连接调用。
func (d *DB) EnsureNucleiSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := nucleiSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(nucleiSchemaSQL); err != nil {
		return fmt.Errorf("应用 nuclei schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	nucleiSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// NucleiSubscription 是一个模板订阅源（official | custom）。
type NucleiSubscription struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Kind      string    `json:"kind"` // official | custom
	URL       string    `json:"url"`
	Schedule  string    `json:"schedule"` // cron 表达式；空 = 仅手动
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// NucleiTemplate 是一条模板元数据（正文在仓库文件里，Path 是仓库内相对路径）。
type NucleiTemplate struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Severity string   `json:"severity"`
	Tags     []string `json:"tags"`
	CVEIDs   []string `json:"cve_ids"`
	SourceID int64    `json:"source_id"`
	Path     string   `json:"path"`
}

// NucleiSyncRun 是一次同步的记录（成功与失败都记）。
type NucleiSyncRun struct {
	ID         int64      `json:"id"`
	SourceID   int64      `json:"source_id"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Added      int        `json:"added"`
	Updated    int        `json:"updated"`
	Removed    int        `json:"removed"`
	Error      string     `json:"error"`
}

// ValidNucleiKind 报告 s 是否合法订阅类型。
func ValidNucleiKind(s string) bool { return s == "official" || s == "custom" }

// ListNucleiSubscriptions 读全部订阅源（enabled 优先由调用方过滤——管理页要看全量）。
func (d *DB) ListNucleiSubscriptions() ([]NucleiSubscription, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id, name, kind, url, schedule, enabled, created_at, updated_at
FROM nuclei_subscriptions ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NucleiSubscription{}
	for rows.Next() {
		var s NucleiSubscription
		if err := rows.Scan(&s.ID, &s.Name, &s.Kind, &s.URL, &s.Schedule, &s.Enabled, &s.CreatedAt, &s.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetNucleiSubscription 按 id 读订阅源；无行返回 (nil, nil)。
func (d *DB) GetNucleiSubscription(id int64) (*NucleiSubscription, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return nil, err
	}
	var s NucleiSubscription
	err := d.QueryRow(`SELECT id, name, kind, url, schedule, enabled, created_at, updated_at
FROM nuclei_subscriptions WHERE id=$1`, id).Scan(&s.ID, &s.Name, &s.Kind, &s.URL, &s.Schedule, &s.Enabled, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// SaveNucleiSubscription 按 name upsert 订阅源（卡面骨架：name UNIQUE）。
func (d *DB) SaveNucleiSubscription(s *NucleiSubscription) (int64, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(s.Name) == "" {
		return 0, errors.New("订阅源名称不能为空")
	}
	if !ValidNucleiKind(s.Kind) {
		return 0, fmt.Errorf("订阅类型只允许 official|custom: %q", s.Kind)
	}
	var id int64
	err := d.QueryRow(`INSERT INTO nuclei_subscriptions(name, kind, url, schedule, enabled)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (name) DO UPDATE SET kind=EXCLUDED.kind, url=EXCLUDED.url,
    schedule=EXCLUDED.schedule, enabled=EXCLUDED.enabled, updated_at=now()
RETURNING id`, s.Name, s.Kind, s.URL, s.Schedule, s.Enabled).Scan(&id)
	return id, err
}

// DeleteNucleiSubscription 删订阅源及其模板（sync_runs 保留——同步历史不随源蒸发）。
func (d *DB) DeleteNucleiSubscription(id int64) error {
	if err := d.EnsureNucleiSchema(); err != nil {
		return err
	}
	_, err := d.Exec(`DELETE FROM nuclei_templates WHERE source_id=$1`, id)
	if err != nil {
		return err
	}
	_, err = d.Exec(`DELETE FROM nuclei_subscriptions WHERE id=$1`, id)
	return err
}

const nucleiTemplateCols = `id, COALESCE(name,''), COALESCE(severity,''),
	COALESCE(array_to_string(tags,','),''), COALESCE(array_to_string(cve_ids,','),''),
	COALESCE(source_id,0), path`

// nucleiTemplateWhere 构造检索与计数共用的过滤条件（防 total 与列表条件漂移）。
func nucleiTemplateWhere(q, severity, tag, cve string) (string, []any) {
	where := []string{"1=1"}
	args := []any{}
	if strings.TrimSpace(q) != "" {
		args = append(args, q)
		where = append(where, fmt.Sprintf("to_tsvector('english', coalesce(id,'')||' '||coalesce(name,'')) @@ plainto_tsquery('english', $%d)", len(args)))
	}
	if strings.TrimSpace(severity) != "" {
		args = append(args, severity)
		where = append(where, fmt.Sprintf("severity=$%d", len(args)))
	}
	if strings.TrimSpace(tag) != "" {
		args = append(args, tag)
		where = append(where, fmt.Sprintf("$%d = ANY(tags)", len(args)))
	}
	if strings.TrimSpace(cve) != "" {
		args = append(args, "%"+strings.ToUpper(strings.TrimSpace(cve))+"%")
		where = append(where, fmt.Sprintf("EXISTS (SELECT 1 FROM unnest(cve_ids) c WHERE c LIKE $%d)", len(args)))
	}
	return strings.Join(where, " AND "), args
}

// splitNucleiList 把 array_to_string 结果拆回 []string（nuclei 的 tag/CVE
// 不含逗号，安全）；空数组给空表不吐 null。
func splitNucleiList(raw string) []string {
	if raw == "" {
		return []string{}
	}
	return strings.Split(raw, ",")
}

// GetNucleiTemplateByID 按主键精确取单条模板；无行返回 (nil, nil)。
// 详情端点与 agent nuclei_lookup 用它，避免先取 limit=50 再线性扫描漏掉
// 排序靠后的模板（P1-10）。
func (d *DB) GetNucleiTemplateByID(id string) (*NucleiTemplate, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return nil, err
	}
	var t NucleiTemplate
	var tagsRaw, cvesRaw string
	err := d.QueryRow(`SELECT `+nucleiTemplateCols+` FROM nuclei_templates WHERE id=$1`, id).
		Scan(&t.ID, &t.Name, &t.Severity, &tagsRaw, &cvesRaw, &t.SourceID, &t.Path)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	t.Tags = splitNucleiList(tagsRaw)
	t.CVEIDs = splitNucleiList(cvesRaw)
	return &t, nil
}

// SearchNucleiTemplates 检索模板：q（FTS on id+name）、severity、tag、cve 可组合；
// 全空 = 全量（limit 封顶）。只读。
func (d *DB) SearchNucleiTemplates(q, severity, tag, cve string, limit int) ([]NucleiTemplate, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	where, args := nucleiTemplateWhere(q, severity, tag, cve)
	args = append(args, limit)
	qry := `SELECT ` + nucleiTemplateCols + `
FROM nuclei_templates WHERE ` + where +
		` ORDER BY severity='critical' DESC, severity='high' DESC, id LIMIT $` + fmt.Sprint(len(args))
	rows, err := d.Query(qry, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NucleiTemplate{}
	for rows.Next() {
		var t NucleiTemplate
		var tagsRaw, cvesRaw string
		if err := rows.Scan(&t.ID, &t.Name, &t.Severity, &tagsRaw, &cvesRaw, &t.SourceID, &t.Path); err != nil {
			return nil, err
		}
		t.Tags = splitNucleiList(tagsRaw)
		t.CVEIDs = splitNucleiList(cvesRaw)
		out = append(out, t)
	}
	return out, rows.Err()
}

// CountNucleiTemplatesByFilter 按与 SearchNucleiTemplates 完全一致的过滤条件
// 统计命中总数（返回给检索端点的 total，不再用 CountNucleiTemplates(0) 全库数）。
func (d *DB) CountNucleiTemplatesByFilter(q, severity, tag, cve string) (int64, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return 0, err
	}
	where, args := nucleiTemplateWhere(q, severity, tag, cve)
	var n int64
	err := d.QueryRow(`SELECT count(*) FROM nuclei_templates WHERE `+where, args...).Scan(&n)
	return n, err
}

// CountNucleiTemplates 数某源（或全库 sourceID<=0）的模板行数。
func (d *DB) CountNucleiTemplates(sourceID int64) (int64, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return 0, err
	}
	var n int64
	var err error
	if sourceID > 0 {
		err = d.QueryRow(`SELECT count(*) FROM nuclei_templates WHERE source_id=$1`, sourceID).Scan(&n)
	} else {
		err = d.QueryRow(`SELECT count(*) FROM nuclei_templates`).Scan(&n)
	}
	return n, err
}

// ReplaceNucleiSourceTemplates 是模板入库的唯一写路径（同步器专用，事务）：
// 整替该源的模板集（删旧插新——拉到的仓库快照就是真相），同事务落一条成功 run。
// 失败时调用方另行 RecordNucleiSyncRun（error 行不入本事务）。
func (d *DB) ReplaceNucleiSourceTemplates(sourceID int64, templates []NucleiTemplate, startedAt time.Time, added, updated, removed int) (int64, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return 0, err
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`DELETE FROM nuclei_templates WHERE source_id=$1`, sourceID); err != nil {
		return 0, err
	}
	for _, t := range templates {
		if _, err := tx.Exec(`INSERT INTO nuclei_templates(id, name, severity, tags, cve_ids, source_id, path)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (id) DO UPDATE SET name=EXCLUDED.name, severity=EXCLUDED.severity, tags=EXCLUDED.tags,
    cve_ids=EXCLUDED.cve_ids, source_id=EXCLUDED.source_id, path=EXCLUDED.path, updated_at=now()`,
			t.ID, t.Name, t.Severity, t.Tags, t.CVEIDs, sourceID, t.Path); err != nil {
			return 0, err
		}
	}
	now := time.Now()
	var runID int64
	if err := tx.QueryRow(`INSERT INTO nuclei_sync_runs(source_id, started_at, finished_at, added, updated, removed, error)
VALUES ($1,$2,$3,$4,$5,$6,'') RETURNING id`,
		sourceID, startedAt, now, added, updated, removed).Scan(&runID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return runID, nil
}

// RecordNucleiSyncRun 落一条失败 run（error 非空）。成功 run 走
// ReplaceNucleiSourceTemplates（同事务保证模板集与 run 一致）。
func (d *DB) RecordNucleiSyncRun(r *NucleiSyncRun) (int64, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return 0, err
	}
	if r.StartedAt.IsZero() {
		r.StartedAt = time.Now()
	}
	fin := r.FinishedAt
	if fin == nil {
		now := time.Now()
		fin = &now
	}
	var id int64
	err := d.QueryRow(`INSERT INTO nuclei_sync_runs(source_id, started_at, finished_at, added, updated, removed, error)
VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
		r.SourceID, r.StartedAt, fin, r.Added, r.Updated, r.Removed, r.Error).Scan(&id)
	return id, err
}

// ListNucleiSyncRuns 读同步历史（sourceID<=0 = 全部；最近在前，limit 封顶）。
func (d *DB) ListNucleiSyncRuns(sourceID int64, limit int) ([]NucleiSyncRun, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	qry := `SELECT id, source_id, started_at, finished_at, added, updated, removed, error
FROM nuclei_sync_runs`
	args := []any{}
	if sourceID > 0 {
		qry += ` WHERE source_id=$1`
		args = append(args, sourceID)
	}
	qry += fmt.Sprintf(` ORDER BY id DESC LIMIT %d`, limit)
	rows, err := d.Query(qry, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NucleiSyncRun{}
	for rows.Next() {
		var r NucleiSyncRun
		if err := rows.Scan(&r.ID, &r.SourceID, &r.StartedAt, &r.FinishedAt, &r.Added, &r.Updated, &r.Removed, &r.Error); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestNucleiSyncStart 读某源最近一条 run 的开始时间（cron 去重锚：同一分钟
// 只触发一次）。无 run 返回零值。
func (d *DB) LatestNucleiSyncStart(sourceID int64) (time.Time, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return time.Time{}, err
	}
	var t time.Time
	err := d.QueryRow(`SELECT started_at FROM nuclei_sync_runs WHERE source_id=$1 ORDER BY id DESC LIMIT 1`, sourceID).Scan(&t)
	if err != nil {
		return time.Time{}, err
	}
	return t, nil
}

// NucleiSourceTemplateIDs 读某源现有模板 id 集（同步对账：added/updated/removed）。
func (d *DB) NucleiSourceTemplateIDs(sourceID int64) (map[string]bool, error) {
	if err := d.EnsureNucleiSchema(); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT id FROM nuclei_templates WHERE source_id=$1`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// GetNucleiTemplateBody 读模板正文（仓库内相对路径；Clean+前导 / 归零穿越，
// Join 后前缀校验 + EvalSymlinks 真实路径边界校验双保险）。
// 被投毒的模板仓库里若有 symlink 指向 repoRoot 之外，解析后的真实路径会越界并
// 被拒（os.ErrNotExist，由调用方转 404）；合法相对路径关系用 Rel 还原后读取。
func (d *DB) GetNucleiTemplateBody(repoRoot, relPath string, maxRunes int) (string, error) {
	clean := filepath.Clean("/" + relPath)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" {
		return "", os.ErrNotExist
	}
	root := filepath.Clean(repoRoot)
	full := filepath.Join(root, filepath.FromSlash(clean))
	if !strings.HasPrefix(full, root+string(os.PathSeparator)) {
		return "", os.ErrNotExist
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	fullReal, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(rootReal, fullReal)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", os.ErrNotExist
	}
	raw, err := os.ReadFile(filepath.Join(rootReal, rel))
	if err != nil {
		return "", err
	}
	s := string(raw)
	if maxRunes > 0 && len([]rune(s)) > maxRunes {
		s = string([]rune(s)[:maxRunes])
	}
	return s, nil
}
