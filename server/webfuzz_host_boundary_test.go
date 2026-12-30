package server

import (
	"context"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// 卡4：WebFuzz host 匹配补右边界——finding 文本与证据快照 URL 两处
// 都不能让 host=example.com 误匹配 https://example.com.evil.net。
func TestCard4WebfuzzHostRightBoundary(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "卡4 WebFuzz host 右边界")
	tid := taskIDNum(t, task.ID)
	store := s.evidenceStore()
	ex := webfuzzExchange{Host: "example.com", URL: "https://example.com/path"}

	record := func(name string) int64 {
		t.Helper()
		rec, err := store.Record(context.Background(), db.RecordFindingInput{
			TaskID:        tid,
			ExplorationID: task.ExpID,
			Worker:        "card4-test",
			VulnClass:     "CARD4_TEST",
			Name:          name,
			Severity:      db.SeverityLow,
			Summary:       "卡4 host 右边界测试",
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, rec.FindingID) })
		return rec.FindingID
	}

	evil := record("前缀域名 https://example.com.evil.net 注入")
	path := record("路径 https://example.com/path 命中")
	port := record("端口 https://example.com:8443/x 命中")
	bare := record("https://example.com")

	check := func(label string, findingID int64, wantBind bool) {
		t.Helper()
		got, bind, err := s.webfuzzEvidenceFinding(context.Background(), store, tid, findingID, ex, 500, "auth", "card4")
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if bind != wantBind {
			t.Fatalf("%s: bind=%v want=%v (finding=%d got=%d)", label, bind, wantBind, findingID, got)
		}
		if wantBind && got != findingID {
			t.Fatalf("%s: 应挂回 finding %d，实际 %d", label, findingID, got)
		}
	}

	// (a) finding 文本的第 3 条 OR：前缀相似域名必须拒绝，三种合法形态必须命中。
	check("evil 前缀域名不得匹配", evil, false)
	check("https://host/path", path, true)
	check("https://host:port/x", port, true)
	check("文本恰为 https://host", bare, true)

	// (b) EXISTS 证据快照 URL：前缀相似域名必须拒绝，精确 host URL 必须命中。
	snapEvil := "card4-snap-evil-" + itoa(evil)
	curatorSnapshot(t, pg, snapEvil, "https://example.com.evil.net/x")
	if _, err := pg.Exec(`UPDATE traffic_evidence_snapshots SET task_id=$1 WHERE id=$2`, tid, snapEvil); err != nil {
		t.Fatal(err)
	}
	curatorBindSnapshot(t, pg, evil, snapEvil)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id=$1`, snapEvil) })
	check("快照 URL 前缀相似域名不得匹配", evil, false)

	snapGood := "card4-snap-good-" + itoa(evil)
	curatorSnapshot(t, pg, snapGood, "https://example.com/path")
	if _, err := pg.Exec(`UPDATE traffic_evidence_snapshots SET task_id=$1 WHERE id=$2`, tid, snapGood); err != nil {
		t.Fatal(err)
	}
	curatorBindSnapshot(t, pg, evil, snapGood)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id=$1`, snapGood) })
	check("快照 URL 精确 host 命中", evil, true)

	// findingHint<=0 的自动匹配路径（含 ORDER BY EXISTS）仍正常选中相关 finding。
	if _, bind, err := s.webfuzzEvidenceFinding(context.Background(), store, tid, 0, ex, 500, "auth", "card4"); err != nil || !bind {
		t.Fatalf("findingHint<=0 自动匹配失败: bind=%v err=%v", bind, err)
	}
}

// 卡4 补：host 中的正则元字符必须按字面比较——'.' 不变成任意字符，
// '.*' / 'a(b' 不得抛 SQL 正则错、更不得把相关性门变成空门。
func TestCard4WebfuzzHostMetaCharsAreLiteral(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "卡4 host 元字符字面比较")
	tid := taskIDNum(t, task.ID)
	store := s.evidenceStore()
	rec, err := store.Record(context.Background(), db.RecordFindingInput{
		TaskID:        tid,
		ExplorationID: task.ExpID,
		Worker:        "card4-test",
		VulnClass:     "CARD4_META",
		Name:          "https://exampleXcom/path 与 https://totally-unrelated.org/x",
		Severity:      db.SeverityLow,
		Summary:       "元字符字面断言",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, rec.FindingID) })

	// 给该 finding 绑一条无关快照，覆盖 EXISTS 子查询分支。
	snap := "card4-meta-snap-" + itoa(rec.FindingID)
	curatorSnapshot(t, pg, snap, "https://totally-unrelated.org/x")
	if _, err := pg.Exec(`UPDATE traffic_evidence_snapshots SET task_id=$1 WHERE id=$2`, tid, snap); err != nil {
		t.Fatal(err)
	}
	curatorBindSnapshot(t, pg, rec.FindingID, snap)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id=$1`, snap) })

	for _, host := range []string{"example.com", "a(b", ".*", "[a-z]+"} {
		for _, hint := range []int64{rec.FindingID, 0} {
			_, bind, err := s.webfuzzEvidenceFinding(context.Background(), store, tid, hint,
				webfuzzExchange{Host: host, URL: "https://probe.invalid/x"}, 500, "auth", "card4")
			if err != nil {
				t.Fatalf("host=%q hint=%d 不得抛 SQL 错: %v", host, hint, err)
			}
			if bind {
				t.Fatalf("host=%q hint=%d 不得把无关文本/快照判为相关", host, hint)
			}
		}
	}
}

// 卡4 补2：右边界应是「非 host 字符补集」——中文标点与常见分隔符均须命中，
// 同时 . - _ 必须排除以防相似前缀域名绕过；常量正则只作用于 host 后 1 字符。
func TestCard4WebfuzzHostBoundaryComplement(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task := drainTestTask(t, s, "卡4 右边界补集")
	tid := taskIDNum(t, task.ID)
	store := s.evidenceStore()
	ex := webfuzzExchange{Host: "example.com", URL: "https://probe.invalid/x"}

	record := func(name string) int64 {
		t.Helper()
		rec, err := store.Record(context.Background(), db.RecordFindingInput{
			TaskID:        tid,
			ExplorationID: task.ExpID,
			Worker:        "card4-test",
			VulnClass:     "CARD4_BOUNDARY",
			Name:          name,
			Severity:      db.SeverityLow,
			Summary:       "右边界补集测试",
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, rec.FindingID) })
		return rec.FindingID
	}
	check := func(label string, findingID int64, wantBind bool) {
		t.Helper()
		_, bind, err := s.webfuzzEvidenceFinding(context.Background(), store, tid, findingID, ex, 500, "auth", "card4")
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if bind != wantBind {
			t.Fatalf("%s: bind=%v want=%v", label, bind, wantBind)
		}
	}

	cases := []struct {
		label string
		text  string
		want  bool
	}{
		{"中文逗号", "证据见 https://example.com，点击", true},
		{"圆括号", "(https://example.com)", true},
		{"双引号", `"https://example.com"`, true},
		{"单引号与分号与尖括号", "x='https://example.com';<a>", true},
		{"中文句号顿号", "见 https://example.com。以及 https://example.com、其余", true},
		{"相似前缀域名", "证据见 https://example.com.evil.net，点击", false},
		{"点号替换字符", "https://exampleXcom/path", false},
		{"连字符后缀", "https://example.com-evil.net/path", false},
		{"下划线后缀", "https://example.com_evil/path", false},
		{"同一文本内既有相似域名又有精确 host", "https://example.com.evil.net 与 https://example.com，点击", true},
	}
	for _, tc := range cases {
		check(tc.label, record(tc.text), tc.want)
	}
}
