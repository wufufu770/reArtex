package server

// UNMET-GOALS-ERR-1：未达成目标读取失败不得返回空切片（会被前端渲染成「全部达成」）。

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestUnmetGoalsForTaskPropagatesError(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	goals, err := unmetGoalsForTask(&db.DB{DB: raw}, 1)
	if err == nil || len(goals) != 0 {
		t.Fatalf("读取失败应报错而非返回空切片: goals=%v err=%v", goals, err)
	}
	b, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `body["unmet_goals"] = unmetGoalsForTask`) {
		t.Fatal("任务详情两条路径都必须区分读取失败与空目标列表")
	}
}
