package db

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// evolution（卡 CRSI-05：4.2 推荐 PostgreSQL 表）——SIM 主账本存储层。
//
// DDL 是 db/schema_evolution.sql（卡面 SQL 逐字），go:embed + 启动期应用
// （db.Open 调 EnsureEvolutionSchema，与 EnsureAutoExecutionSchema 同款：
// 库里没表要在启动期暴露，不等运行期首查报「关系不存在」；幂等 IF NOT
// EXISTS）。本文件是最小写入/读取面（建 run/problem/attempt/trial/lineage
// + 按 key 读 run）——Selector/Canary 的编排面在宿主层后续卡。

//go:embed schema_evolution.sql
var evolutionSchemaSQL string

// evolutionSchemaReady 按连接池标记 DDL 已就位（autoExecutionSchemaReady 同键）。
var evolutionSchemaReady sync.Map

// EvolutionRunStatus 是演化 run 状态流（schema CHECK 七值）。
const (
	EvolutionRunQueued    = "queued"
	EvolutionRunRunning   = "running"
	EvolutionRunSelecting = "selecting"
	EvolutionRunCanary    = "canary"
	EvolutionRunPromoted  = "promoted"
	EvolutionRunStopped   = "stopped"
	EvolutionRunFailed    = "failed"
)

// EvolutionRunMode 是演化 run 模式五值（schema CHECK）。
const (
	EvolutionModeSource        = "source"
	EvolutionModeContinual     = "continual"
	EvolutionModeModelTransfer = "model_transfer"
	EvolutionModeTaskTransfer  = "task_transfer"
	EvolutionModeRecovery      = "recovery"
)

// EnsureEvolutionSchema 幂等应用 SIM 五表+四索引（schema_evolution.sql 全文；
// 每个 pool 一次，运行期就位后跳过 DDL）。
func (d *DB) EnsureEvolutionSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := evolutionSchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(evolutionSchemaSQL); err != nil {
		return fmt.Errorf("应用 SIM evolution schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	evolutionSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// EvolutionRun 是 evolution_runs 行（JSONB 列收 RawMessage 原文）。
type EvolutionRun struct {
	ID                  int64
	RunKey              string
	ParentRunID         sql.NullInt64
	Mode                string
	Domain              string
	Status              string
	BaseHarnessSHA      string
	IncumbentHarnessSHA string
	PolicyModel         string
	PolicyModelVersion  string
	ProposerModel       string
	SelectorModel       string
	TaskDistribution    json.RawMessage
	ContractVersion     string
	SuiteManifest       json.RawMessage
	BudgetManifest      json.RawMessage
	StartedAt           sql.NullTime
	FinishedAt          sql.NullTime
	CreatedAt           time.Time
}

// CreateEvolutionRun 插入一条演化 run（status 缺省 queued 由列默认给）。
func (d *DB) CreateEvolutionRun(r *EvolutionRun) (int64, error) {
	if r == nil {
		return 0, errors.New("run 为空")
	}
	if err := d.EnsureEvolutionSchema(); err != nil {
		return 0, err
	}
	var id int64
	err := d.QueryRow(`INSERT INTO evolution_runs
		(run_key, parent_run_id, mode, domain, status, base_harness_sha, incumbent_harness_sha,
		 policy_model, policy_model_version, proposer_model, selector_model,
		 task_distribution, contract_version, suite_manifest, budget_manifest, started_at)
		VALUES ($1,$2,$3,$4,COALESCE(NULLIF($5,''),'queued'),$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)
		RETURNING id`,
		r.RunKey, r.ParentRunID, r.Mode, r.Domain, r.Status, r.BaseHarnessSHA, r.IncumbentHarnessSHA,
		r.PolicyModel, r.PolicyModelVersion, r.ProposerModel, r.SelectorModel,
		orb(r.TaskDistribution), r.ContractVersion, orb(r.SuiteManifest), orb(r.BudgetManifest), r.StartedAt,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("建 evolution run 失败: %w", err)
	}
	return id, nil
}

// GetEvolutionRun 按 run_key 读 run（不存在返回 nil,nil）。
func (d *DB) GetEvolutionRun(runKey string) (*EvolutionRun, error) {
	if err := d.EnsureEvolutionSchema(); err != nil {
		return nil, err
	}
	row := d.QueryRow(`SELECT id, run_key, parent_run_id, mode, domain, status,
		base_harness_sha, incumbent_harness_sha, policy_model, policy_model_version,
		proposer_model, selector_model, task_distribution, contract_version,
		suite_manifest, budget_manifest, started_at, finished_at, created_at
		FROM evolution_runs WHERE run_key=$1`, runKey)
	r := &EvolutionRun{}
	err := row.Scan(&r.ID, &r.RunKey, &r.ParentRunID, &r.Mode, &r.Domain, &r.Status,
		&r.BaseHarnessSHA, &r.IncumbentHarnessSHA, &r.PolicyModel, &r.PolicyModelVersion,
		&r.ProposerModel, &r.SelectorModel, &r.TaskDistribution, &r.ContractVersion,
		&r.SuiteManifest, &r.BudgetManifest, &r.StartedAt, &r.FinishedAt, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// UpsertEvolutionProblem 按 problem_key 幂等插入根因条目，返回行 id。
func (d *DB) UpsertEvolutionProblem(problemKey, title, rootCause, category string, firstRunID sql.NullInt64) (int64, error) {
	if err := d.EnsureEvolutionSchema(); err != nil {
		return 0, err
	}
	var id int64
	err := d.QueryRow(`INSERT INTO evolution_problems (problem_key, title, root_cause, category, first_run_id)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (problem_key) DO UPDATE SET title=EXCLUDED.title
		RETURNING id`,
		problemKey, title, rootCause, category, firstRunID,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("upsert evolution problem 失败: %w", err)
	}
	return id, nil
}

// CreateEvolutionAttempt 插入改进尝试（UNIQUE(run,round,candidate) 冲突原样
// 透出——同一轮同一候选号重复落库是调用方 bug，不静默吞）。
func (d *DB) CreateEvolutionAttempt(runID int64, problemID sql.NullInt64, roundNo, candidateNo int, baseSHA, rationale string) (int64, error) {
	if err := d.EnsureEvolutionSchema(); err != nil {
		return 0, err
	}
	var id int64
	err := d.QueryRow(`INSERT INTO evolution_attempts
		(run_id, problem_id, round_no, candidate_no, base_sha, rationale)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		runID, problemID, roundNo, candidateNo, baseSHA, rationale,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("建 evolution attempt 失败: %w", err)
	}
	return id, nil
}

// CreateEvolutionEvalTrial 插入评测单元结果（UNIQUE 七元组与 partition CHECK
// 冲突原样透出；evaluatorVersion 必填——评测器可信根身份随每条结果留痕）。
func (d *DB) CreateEvolutionEvalTrial(runID int64, attemptID sql.NullInt64, suiteID, partition, taskKey, policyModel, harnessSHA, evaluatorVersion string, passed bool) (int64, error) {
	if err := d.EnsureEvolutionSchema(); err != nil {
		return 0, err
	}
	if evaluatorVersion == "" {
		return 0, errors.New("eval trial 缺 evaluator_version（评测器可信根身份必填）")
	}
	var id int64
	err := d.QueryRow(`INSERT INTO evolution_eval_trials
		(run_id, attempt_id, suite_id, partition, task_key, policy_model, harness_sha, evaluator_version, passed)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`,
		runID, attemptID, suiteID, partition, taskKey, policyModel, harnessSHA, evaluatorVersion, passed,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("建 evolution eval trial 失败: %w", err)
	}
	return id, nil
}

// CreateEvolutionLineage 插入制品世系边（UNIQUE 三元组冲突原样透出）。
func (d *DB) CreateEvolutionLineage(parentSHA, childSHA string, attemptID sql.NullInt64, relation string) (int64, error) {
	if err := d.EnsureEvolutionSchema(); err != nil {
		return 0, err
	}
	var id int64
	err := d.QueryRow(`INSERT INTO evolution_lineage (parent_sha, child_sha, attempt_id, relation)
		VALUES ($1,$2,$3,$4) RETURNING id`,
		parentSHA, childSHA, attemptID, relation,
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("建 evolution lineage 失败: %w", err)
	}
	return id, nil
}

// orb 收 JSONB 原文（空值给 '{}'——列 NOT NULL DEFAULT 语义对齐）。
func orb(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("{}")
	}
	return raw
}
