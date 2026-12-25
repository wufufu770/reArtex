package evidence

// REPRO-TOOL-1：reproduction 在 Store.Record 内与 finding 同事务原子落库；
// 门/去重拒绝零落库，未传 reproduction 时返回与旧版逐字节等价。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestStoreRecordReproductionAtomicAndDedup(t *testing.T) {
	s, in, _ := evidenceFixture(t)
	ctx := context.Background()
	in.Evidence = `GET https://fixture.local/api/order/42 返回 200 {"owner":"user_a"}`
	in.Severity = "high"
	repro := json.RawMessage(`{"entry_point":"https://fixture.local/login","prerequisites":["普通用户"],"steps":[{"request":"GET /api/order/42 HTTP/1.1\r\nHost: fixture.local\r\n\r\n","response":"HTTP/1.1 200 OK\r\n\r\n{\"owner\":\"user_a\"}","expected":"他人订单","proves":"越权"}],"provenance":"test"}`)

	// 不合规 reproduction：事务整体失败，零落库。
	bad := in
	bad.Reproduction = json.RawMessage(`{"steps":[],"unknown":true}`)
	if _, err := s.Record(ctx, bad, nil); !errors.Is(err, db.ErrReproductionInvalid) {
		t.Fatalf("非法 reproduction 应被拒绝: %v", err)
	}
	assertFindingCount(t, s, in, 0)

	// 合法 reproduction：同事务落库并可由详情读回。
	valid := in
	valid.Reproduction = repro
	out, err := s.Record(ctx, valid, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.DB.GetFinding(out.FindingID)
	if err != nil || f == nil {
		t.Fatalf("详情回读失败: %+v %v", f, err)
	}
	var got db.Reproduction
	if err := json.Unmarshal(f.Reproduction, &got); err != nil || len(got.Steps) != 1 || got.Steps[0].Proves != "越权" {
		t.Fatalf("reproduction 落库内容与规范化结果不符: %q %v", f.Reproduction, err)
	}
	raw, _ := json.Marshal(out)
	if !strings.Contains(string(raw), `"reproduction":`) {
		t.Fatalf("RecordedFinding 应带出 reproduction: %s", raw)
	}
	assertFindingCount(t, s, in, 1)

	// DEDUP-1：同根因重复上报（即使带合法 reproduction）必须整单拒绝，
	// 不新增 finding，也不覆盖既有 reproduction。
	var dup *db.FindingDedupConflictError
	if _, err := s.Record(ctx, valid, nil); !errors.As(err, &dup) {
		t.Fatalf("期望 DEDUP-1 拒绝: %v", err)
	}
	assertFindingCount(t, s, in, 1)
	f2, err := s.DB.GetFinding(out.FindingID)
	if err != nil || string(f2.Reproduction) != string(f.Reproduction) {
		t.Fatalf("去重拒绝不得改写既有 reproduction: %q %v", f2.Reproduction, err)
	}

	// 未传 reproduction：返回 JSON 不出现 reproduction 字段（omitempty，与旧版等价）。
	legacy := in
	legacy.RootCauseKey = ""
	legacy.Evidence = `POST /api/no-repro 返回 204 无正文`
	legacyOut, err := s.Record(ctx, legacy, nil)
	if err != nil {
		t.Fatal(err)
	}
	legacyRaw, _ := json.Marshal(legacyOut)
	if strings.Contains(string(legacyRaw), `"reproduction"`) {
		t.Fatalf("未传 reproduction 时输出不应含该字段: %s", legacyRaw)
	}
}

func assertFindingCount(t *testing.T, s *Store, in db.RecordFindingInput, want int) {
	t.Helper()
	var got int
	if err := s.DB.QueryRow(`SELECT count(*) FROM findings WHERE task_id=$1`, in.TaskID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("finding 行数应为 %d，实际 %d", want, got)
	}
}
