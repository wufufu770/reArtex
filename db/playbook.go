package db

// I-02（0.15.212）Playbook 武器库——validator-PASS 的 critical/high finding
// 沉淀的成功攻击链快照。只读快照：不含真实目标地址（server 层写入前把关）；
// 同 playbook_key 命中 = SuccessCount+1，不重复建条目。
//
// 沉淀资格（server 层 Playbook.SnapshotFromFinding 把关）：finding confirmed +
// severity critical/high + oracle verdict=pass。本层只做确定性存储。

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

//go:embed schema_playbook.sql
var playbookSchemaSQL string

// playbookSchemaReady 记录某个连接已应用过本 DDL。
var playbookSchemaReady sync.Map

// EnsurePlaybookSchema 应用 Playbook DDL（幂等）。
func (d *DB) EnsurePlaybookSchema() error {
	if _, ok := playbookSchemaReady.Load(d.DB); ok {
		return nil
	}
	if _, err := d.Exec(playbookSchemaSQL); err != nil {
		return fmt.Errorf("应用 playbook schema 失败: %w", err)
	}
	playbookSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// PlaybookEntry 是一条成功攻击链快照。
type PlaybookEntry struct {
	ID           int64           `json:"id"`
	PlaybookKey  string          `json:"playbook_key"`
	Severity     string          `json:"severity"`
	VulnClass    string          `json:"vulnclass"`
	ChainSteps   []string        `json:"chain_steps"`
	AppliesTo    []string        `json:"applies_to"`
	ValidateMark string          `json:"validate_mark"`
	Fingerprint  uint64          `json:"fingerprint"`
	SuccessCount int64           `json:"success_count"`
	SourceFindingID int64        `json:"source_finding_id"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

// UpsertPlaybook 按 playbook_key 幂等沉淀：已存在 ⇒ success_count+1（不重复
// 建条目），否则新条目。返回 (entryID, 是否新建)。
func (d *DB) UpsertPlaybook(e *PlaybookEntry) (int64, bool, error) {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return 0, false, err
	}
	if e == nil {
		return 0, false, errors.New("playbook 参数为空")
	}
	if strings.TrimSpace(e.PlaybookKey) == "" {
		return 0, false, errors.New("playbook_key 不能为空")
	}
	if e.Severity != "critical" && e.Severity != "high" {
		return 0, false, fmt.Errorf("severity 只允许 critical/high: %q", e.Severity)
	}
	if len(e.ChainSteps) == 0 {
		return 0, false, errors.New("chain_steps 不能为空（快照必须可追溯意图链）")
	}
	steps, _ := json.Marshal(e.ChainSteps)
	applies, _ := json.Marshal(e.AppliesTo)
	var id int64
	var created bool
	err := d.QueryRow(`
INSERT INTO playbooks(playbook_key, severity, vulnclass, chain_steps, applies_to,
                      validate_mark, fingerprint, source_finding_id)
VALUES($1,$2,$3,$4,$5,$6,$7,$8)
ON CONFLICT (playbook_key) DO UPDATE SET
    success_count = playbooks.success_count + 1,
    validate_mark = EXCLUDED.validate_mark,
    updated_at = now()
RETURNING id, xmax = 0 AS created`,
		e.PlaybookKey, e.Severity, e.VulnClass, string(steps), string(applies),
		e.ValidateMark, int64(e.Fingerprint), e.SourceFindingID).Scan(&id, &created)
	if err != nil {
		return 0, false, fmt.Errorf("沉淀 playbook 失败: %w", err)
	}
	e.ID = id
	return id, created, nil
}

// playbookScanCols 是 playbooks 的读取列序。
const playbookScanCols = `id, playbook_key, severity, COALESCE(vulnclass,''), chain_steps,
	applies_to, COALESCE(validate_mark,''), fingerprint, success_count,
	COALESCE(source_finding_id,0), created_at, updated_at`

func scanPlaybook(scanner interface{ Scan(...any) error }) (*PlaybookEntry, error) {
	e := &PlaybookEntry{}
	var stepsJSON, appliesJSON string
	var fp int64
	if err := scanner.Scan(&e.ID, &e.PlaybookKey, &e.Severity, &e.VulnClass, &stepsJSON,
		&appliesJSON, &e.ValidateMark, &fp, &e.SuccessCount,
		&e.SourceFindingID, &e.CreatedAt, &e.UpdatedAt); err != nil {
		return nil, err
	}
	e.Fingerprint = uint64(fp)
	_ = json.Unmarshal([]byte(stepsJSON), &e.ChainSteps)
	_ = json.Unmarshal([]byte(appliesJSON), &e.AppliesTo)
	return e, nil
}

// GetPlaybookByKey 按 playbook_key 取条目（无行返回 (nil, nil)）。
func (d *DB) GetPlaybookByKey(key string) (*PlaybookEntry, error) {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return nil, err
	}
	e, err := scanPlaybook(d.QueryRow(`SELECT `+playbookScanCols+` FROM playbooks WHERE playbook_key=$1`, key))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("读 playbook 失败: %w", err)
	}
	return e, nil
}

// ListPlaybooksByFingerprint 全量 playbook 按指纹就近排序取 Top-N（量小全表扫；
// 汉明距离在 Go 侧算——SQL 无位函数跨方言口径）。maxDistance<=0 用默认阈值。
func (d *DB) ListPlaybooksByFingerprint(fingerprint uint64, maxDistance, limit int) ([]*PlaybookEntry, error) {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return nil, err
	}
	if maxDistance <= 0 {
		maxDistance = AssetSimHashThresholdDefault
	}
	if limit <= 0 {
		limit = 3
	}
	rows, err := d.Query(`SELECT ` + playbookScanCols + ` FROM playbooks ORDER BY success_count DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("读 playbooks 失败: %w", err)
	}
	defer rows.Close()
	var all []*PlaybookEntry
	for rows.Next() {
		e, err := scanPlaybook(rows)
		if err != nil {
			return nil, fmt.Errorf("扫描 playbook 失败: %w", err)
		}
		all = append(all, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*PlaybookEntry, 0, limit)
	for _, e := range all {
		if SimHashHammingDistance(fingerprint, e.Fingerprint) <= maxDistance {
			out = append(out, e)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// CountPlaybooks 返回 playbooks 总数（测试/观测用）。
func (d *DB) CountPlaybooks() (int64, error) {
	if err := d.EnsurePlaybookSchema(); err != nil {
		return 0, err
	}
	var n int64
	if err := d.QueryRow(`SELECT count(*) FROM playbooks`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
