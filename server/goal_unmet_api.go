package server

import (
	"log"

	"github.com/Autumn-27/artex/db"
)

// unmetGoalsForTask 返回这个任务还没了结的目标。
// UNMET-GOALS-ERR-1：读取失败必须上抛，由调用方省略 unmet_goals 并附
// unmet_goals_error；绝不返回空切片让前端谎称「无未达成目标（可记为完成）」
// （与 manager.go 的 fail-closed 终态闸门及 report_gen 的诚实文案同口径）。
func unmetGoalsForTask(pg *db.DB, taskID int64) ([]db.UnmetGoal, error) {
	if pg == nil || taskID <= 0 {
		return []db.UnmetGoal{}, nil
	}
	goals, err := pg.UnmetGoalsByTask(taskID)
	if err != nil {
		log.Printf("[task] 读取未达成目标失败 task=%d: %v", taskID, err)
		return nil, err
	}
	return goals, nil
}
