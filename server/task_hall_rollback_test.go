package server

// TASK-HALL-ROLLBACK-1：任务大厅发布失败时，大厅会话与成员会话也必须回滚，
// 不留孤立 conversation 行。

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestPublishTaskHallRollsBackConversations(t *testing.T) {
	s, pg := taskHallTestServer(t)
	assetID := taskHallInsertAsset(t, pg, fmt.Sprintf("hall-rollback-%d.example.test", time.Now().UnixNano()))

	// 临时移走额度表，让步骤 6 SetGroupQuotaBudget 在「大厅会话 + 成员会话 +
	// 群组」都已建出之后才失败 ⇒ 验证回滚把两条会话一并清掉。
	if _, err := pg.Exec(`ALTER TABLE group_quotas RENAME TO group_quotas_rollback_hidden`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`ALTER TABLE group_quotas_rollback_hidden RENAME TO group_quotas`)
	})
	_, groupID, err := s.PublishTask(PublishTaskRequest{
		Name: "hall-rollback-test", Goal: "测试发布回滚",
		AssetIDs: []int64{assetID}, CompanyIDs: []int64{testCompanyScope(t, pg)},
		Members: []string{"planner"}, BudgetTokens: taskHallBudget(),
	})
	if err == nil {
		t.Fatal("额度表缺失应让发布在额度步骤失败")
	}
	if !strings.Contains(err.Error(), "设群组额度失败") {
		t.Fatalf("错误应来自额度步骤（确保前面的会话已建出）: %v", err)
	}
	if groupID != 0 {
		t.Fatalf("失败时 groupID 应为 0，实际 %d", groupID)
	}
	var convCount int
	if err := pg.QueryRow(`SELECT count(*) FROM conversations WHERE origin=$1 AND title LIKE $2`,
		db.OriginHall, "%hall-rollback-test%").Scan(&convCount); err != nil {
		t.Fatal(err)
	}
	if convCount != 0 {
		t.Fatalf("发布回滚后残留 %d 条大厅/成员会话", convCount)
	}
}
