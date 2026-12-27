package server

// I-02（0.15.212）Playbook 武器库（server 侧）——validator-PASS 的 critical/high
// finding 自动沉淀成功攻击链快照；planner 每轮注入最相关 Top-3 历史先例。
//
// 沉淀资格（卡面第 1 点，缺一不可）：finding confirmed + severity critical/high
// + oracle verdict='pass'（E-02 程序化验证探针）。未过验证的 finding 永不进
// Playbook。快照只读、不含真实目标地址（CreateStrategy 同款把关思路：链步骤
// 取自意图链摘要，目标地址形态的字符串在入链前剔除）。
//
// 注入只读：playbookContext 走宿主侧装配（同 strategyContext 模式，不经工具门），
// ≤3 条；变体验证意图由 planner 经 propose_intent 归一化去重路径派发（不走
// addOneIntent 无去重路径），块内给出 playbook_id 引用与单簇 ≤3 的派发上限。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// Playbook 是 Playbook 武器库的 server 侧门面（只做资格判定与编排，存储在 db 层）。
type Playbook struct {
	pg *db.DB
}

// NewPlaybook 建一个 Playbook 门面。
func NewPlaybook(pg *db.DB) *Playbook { return &Playbook{pg: pg} }

// SnapshotFromFinding 只接受 E-02 验证通过的 critical/high confirmed finding；
// 否则返回 ErrNotValidated。同 playbook_key 重复沉淀 = success_count+1。
func (p *Playbook) SnapshotFromFinding(ctx context.Context, findingID int64) (*db.PlaybookEntry, bool, error) {
	if p == nil || p.pg == nil {
		return nil, false, fmt.Errorf("playbook 未初始化")
	}
	_ = ctx
	f, err := p.pg.GetFinding(findingID)
	if err != nil {
		return nil, false, fmt.Errorf("读 finding 失败: %w", err)
	}
	if f == nil {
		return nil, false, fmt.Errorf("finding %d 不存在", findingID)
	}
	if f.Status != db.FindingConfirmed {
		return nil, false, ErrNotValidated
	}
	sev := strings.ToLower(f.Severity)
	if sev != "critical" && sev != "high" {
		return nil, false, ErrNotValidated
	}
	// oracle 探针 verdict=pass（沉淀资格凭证）。
	var token string
	err = p.pg.QueryRow(`SELECT token FROM finding_oracle_runs
WHERE finding_id=$1 AND verdict='pass' ORDER BY id DESC LIMIT 1`, findingID).Scan(&token)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, ErrNotValidated
		}
		return nil, false, fmt.Errorf("读 oracle 结论失败: %w", err)
	}
	// 攻击链：yields 边回溯产出意图（与知识引擎同一条 SQL 口径）。
	chain, err := p.chainSteps(findingID)
	if err != nil {
		return nil, false, err
	}
	if len(chain) == 0 {
		return nil, false, fmt.Errorf("finding %d 无意图链可追溯", findingID)
	}
	// 去重键：SHA-256(vulnclass | 归一化攻击链摘要)，口径同 root_cause_key 思路。
	norm := db.NormalizeIntentSummary(strings.Join(chain, " -> "))
	sum := sha256.Sum256([]byte(f.VulnClass + "|" + norm))
	key := hex.EncodeToString(sum[:16])
	// 适用条件：来源资产的签名扁平值；指纹：适用特征的 SimHash。
	applies, fp := p.appliesAndFingerprint(f)
	entry := &db.PlaybookEntry{
		PlaybookKey:     key,
		Severity:        sev,
		VulnClass:       f.VulnClass,
		ChainSteps:      chain,
		AppliesTo:       applies,
		ValidateMark:    "validate:" + token + ":pass",
		Fingerprint:     fp,
		SourceFindingID: findingID,
	}
	id, created, err := p.pg.UpsertPlaybook(entry)
	if err != nil {
		return nil, false, err
	}
	entry.ID = id
	return entry, created, nil
}

// ErrNotValidated 是「未过验证/不合格」哨兵（调用方按需降级为跳过）。
var ErrNotValidated = fmt.Errorf("finding 未通过程序化验证（或不满足 critical/high confirmed），不沉淀 playbook")

// chainSteps 从 finding 节点沿 yields 边回溯产出意图摘要（按意图 id 序去重）。
func (p *Playbook) chainSteps(findingID int64) ([]string, error) {
	rows, err := p.pg.Query(`
SELECT ee.src_id, COALESCE(n2.payload->>'summary','')
FROM findings f
JOIN exploration_nodes n  ON n.id = f.node_id
JOIN exploration_edges ee ON ee.exploration_id = n.exploration_id
                         AND ee.dst_id = f.node_id AND ee.rel = 'yields'
JOIN exploration_nodes n2 ON n2.id = ee.src_id
                         AND n2.exploration_id = n.exploration_id
WHERE f.id = $1
ORDER BY ee.src_id`, findingID)
	if err != nil {
		return nil, fmt.Errorf("读攻击链失败: %w", err)
	}
	defer rows.Close()
	var steps []string
	seen := map[string]bool{}
	for rows.Next() {
		var intentID int64
		var s string
		if err := rows.Scan(&intentID, &s); err != nil {
			return nil, err
		}
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		steps = append(steps, s)
	}
	return steps, rows.Err()
}

// appliesAndFingerprint 从来源资产算适用条件与 SimHash 指纹（资产指纹懒算 +
// upsert 落 playbook_asset_fingerprints；无来源资产时用 vulnclass 兜底特征）。
func (p *Playbook) appliesAndFingerprint(f *db.DBFinding) ([]string, uint64) {
	features := []string{"vuln:" + strings.ToLower(f.VulnClass)}
	if len(f.AssetIDs) > 0 {
		for _, aid := range f.AssetIDs {
			af := p.assetFeatures(aid)
			features = append(features, af...)
			fp := db.ComputeAssetSimHash(af)
			if fp != 0 {
				_ = p.pg.UpsertAssetFingerprint(aid, fp, af) // best-effort
			}
		}
	}
	sig, err := p.pg.Assets().TaskAssetSignature(derefInt64(f.TaskID))
	if err == nil {
		features = append(features, sig.Flattened()...)
	}
	if len(features) == 0 {
		return []string{}, 0
	}
	fp := db.ComputeAssetSimHash(features)
	applies := dedupePlaybookStrings(features)
	return applies, fp
}

// assetFeatures 读单个资产的特征词集（标量列 + technologies 数组；params 形状
// 不定不入特征——差异登记）。
func (p *Playbook) assetFeatures(assetID int64) []string {
	var typ, svc, cat, url, title, techs string
	err := p.pg.QueryRow(`
SELECT COALESCE(type,''), COALESCE(service_type,''), COALESCE(category,''),
       COALESCE(url,''), COALESCE(page_title,''), COALESCE(array_to_string(technologies, '|'), '')
FROM assets WHERE id=$1`, assetID).Scan(&typ, &svc, &cat, &url, &title, &techs)
	if err != nil {
		return nil
	}
	var techList []string
	for _, t := range strings.Split(techs, "|") {
		if t = strings.TrimSpace(t); t != "" {
			techList = append(techList, t)
		}
	}
	return db.AssetFingerprintFeaturesFromAsset(typ, svc, cat, url, title, techList, nil)
}

// TaskFingerprint 算任务资产的 SimHash（Top-3 先例匹配的查询侧指纹）。
// 任一行迭代错误直接上抛，避免基于截断特征列算出错误指纹。
func (p *Playbook) TaskFingerprint(taskID int64) (uint64, error) {
	var features []string
	rows, err := p.pg.Query(`
SELECT COALESCE(type,''), COALESCE(service_type,''), COALESCE(category,''),
       COALESCE(url,''), COALESCE(page_title,''), COALESCE(array_to_string(technologies, '|'), '')
FROM assets WHERE $1 = ANY(task_ids) LIMIT 50`, taskID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var typ, svc, cat, url, title, techs string
		if err := rows.Scan(&typ, &svc, &cat, &url, &title, &techs); err != nil {
			return 0, err
		}
		var techList []string
		for _, t := range strings.Split(techs, "|") {
			if t = strings.TrimSpace(t); t != "" {
				techList = append(techList, t)
			}
		}
		features = append(features, db.AssetFingerprintFeaturesFromAsset(typ, svc, cat, url, title, techList, nil)...)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(features) == 0 {
		return 0, nil
	}
	return db.ComputeAssetSimHash(features), nil
}

// TopPrecedents 取与当前任务资产指纹最相关的 Top-N 历史先例（≤3，按成功次数降序）。
func (p *Playbook) TopPrecedents(ctx context.Context, taskID int64, limit int) ([]*db.PlaybookEntry, error) {
	if p == nil || p.pg == nil {
		return nil, fmt.Errorf("playbook 未初始化")
	}
	_ = ctx
	if limit <= 0 {
		limit = 3
	}
	fp, err := p.TaskFingerprint(taskID)
	if err != nil {
		return nil, err
	}
	if fp == 0 {
		return []*db.PlaybookEntry{}, nil
	}
	return p.pg.ListPlaybooksByFingerprint(fp, db.AssetSimHashThresholdDefault, limit)
}

// RenderPlaybookSummaries 渲染注入块正文（≤3 条，每条带 playbook_id 引用）。
func RenderPlaybookSummaries(entries []*db.PlaybookEntry) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	for i, e := range entries {
		fmt.Fprintf(&b, "%d. [playbook_id=%d][%s] %s：攻击链=%s（成功 %d 次，验证标记 %s）\n",
			i+1, e.ID, e.Severity, e.VulnClass, strings.Join(e.ChainSteps, " → "),
			e.SuccessCount, e.ValidateMark)
	}
	return strings.TrimRight(b.String(), "\n")
}

// playbookContextBlock 是宿主侧装配的注入实现（Engine 持有；taskID 为数字任务号，
// 与 strategyProvider 同一口径）。返回空串 = 不注入。
func (e *Engine) playbookContextBlock(taskID int64) string {
	if e == nil || e.m == nil || e.m.pg == nil || taskID <= 0 {
		return ""
	}
	pb := NewPlaybook(e.m.pg)
	entries, err := pb.TopPrecedents(context.Background(), taskID, 3)
	if err != nil {
		return ""
	}
	body := RenderPlaybookSummaries(entries)
	if body == "" {
		return ""
	}
	return body + "\n（变体验证：命中簇内尚未验证的同类端点可经 propose_intent 派发变体验证意图，摘要带 playbook_id 引用，同簇每轮至多 3 条，重复意图走归一化去重。）"
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func dedupePlaybookStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
