package db

// J-05（0.15.223）任务进度/结果总结的存取层。
//
// 纪律：
//   - task_summaries 一行一任务（schema_task_summary.sql，DDL 按卡面）；
//   - 自动重算（终态收口 FinalizeTaskSummary）走 SaveTaskSummaryAuto：upsert
//     带 WHERE edited_by='' 守卫——人工编辑过的行数据库层直接拒绝覆盖，
//     「人工编辑后不被自动重算冲掉」不依赖调用方自觉；
//   - 人工编辑走 SetTaskSummaryHeadline：只改 headline + edited_by，保留
//     原有 result/llm_rejected（结构化数字是确定性口径，人工只改文案）。

import (
	_ "embed"
	"errors"
	"fmt"
	"sync"
)

//go:embed schema_task_summary.sql
var taskSummarySchemaSQL string

// taskSummarySchemaReady 按连接池标记 DDL 已就位（同 markRuntimeSchemasReady 口径）。
var taskSummarySchemaReady sync.Map

// TaskSummary 是 task_summaries 一行的读面。ResultJSON 是确定性数字的 JSONB 原文
// （结构由 server 层定义——本层不做语义解析）。
type TaskSummary struct {
	TaskID      int64
	Headline    string
	ResultJSON  string
	LLMRejected bool
	EditedBy    string
}

// EnsureTaskSummarySchema 幂等补上 task_summaries 表。启动期用迁移连接调用；
// 运行期连接被 markRuntimeSchemasReady 标成就位后不再执行 DDL。
func (d *DB) EnsureTaskSummarySchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := taskSummarySchemaReady.Load(d.DB); ok {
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
	if _, err := tx.Exec(taskSummarySchemaSQL); err != nil {
		return fmt.Errorf("应用任务总结 schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	taskSummarySchemaReady.Store(d.DB, struct{}{})
	return nil
}

// GetTaskSummary 读单任务总结行。无行返回 (nil, nil)——调用方按「尚未生成」呈现。
func (d *DB) GetTaskSummary(taskID int64) (*TaskSummary, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("数据库未装配")
	}
	if err := d.EnsureTaskSummarySchema(); err != nil {
		return nil, err
	}
	var s TaskSummary
	err := d.QueryRow(`SELECT task_id, headline, result, llm_rejected, edited_by
FROM task_summaries WHERE task_id=$1`, taskID).Scan(&s.TaskID, &s.Headline, &s.ResultJSON, &s.LLMRejected, &s.EditedBy)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// SaveTaskSummaryAuto 是终态收口的自动写入面。人工编辑保护在 SQL 里：
// ON CONFLICT 的 UPDATE 带 WHERE edited_by=”——编辑过的行静默跳过（不算错，
// 返回值只反映语句执行成败）。这正是卡面「人工编辑后不被覆盖（终态不重算）」。
func (d *DB) SaveTaskSummaryAuto(taskID int64, headline, resultJSON string, llmRejected bool) error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if err := d.EnsureTaskSummarySchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO task_summaries(task_id, headline, result, llm_rejected, edited_by)
VALUES ($1,$2,$3::jsonb,$4,'')
ON CONFLICT (task_id) DO UPDATE SET
    headline=EXCLUDED.headline, result=EXCLUDED.result, llm_rejected=EXCLUDED.llm_rejected
WHERE task_summaries.edited_by=''`, taskID, headline, resultJSON, llmRejected)
	return err
}

// SetTaskSummaryHeadline 是人工编辑面：只改文案与编辑标记，保留结构化数字。
// 无行时也允许落（人工先于自动生成编辑——自动路径此后永不覆盖此行）。
func (d *DB) SetTaskSummaryHeadline(taskID int64, headline, editor string) error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if err := d.EnsureTaskSummarySchema(); err != nil {
		return err
	}
	_, err := d.Exec(`INSERT INTO task_summaries(task_id, headline, result, llm_rejected, edited_by)
VALUES ($1,$2,'{}'::jsonb,FALSE,$3)
ON CONFLICT (task_id) DO UPDATE SET headline=EXCLUDED.headline, edited_by=EXCLUDED.edited_by`,
		taskID, headline, editor)
	return err
}
