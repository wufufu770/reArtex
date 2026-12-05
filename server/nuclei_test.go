package server

// K-01（0.15.226）Nuclei POC 库测试：
//   - 同步三步制：本地夹具 git 仓（官方 URL 可配置但不真拉网）→ SyncNucleiSource
//     → 成功 run 落计数（added/updated/removed 对账）+ 模板入库可检索；
//   - 检索过滤：q（FTS）/severity/tag/cve 前缀组合；
//   - 只读边界：正文读取器穿越拒绝（../ 与绝对路径），摘要截断；
//   - cron 匹配器与订阅源 URL 校验的单测；
//   - dispatchNucleiSyncs：cron 命中触发 + 同分钟去重（sc.now 可注入时钟）。

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// writeNucleiFixtureRepo 造一个本地 git 仓库当订阅源（三个模板：CVE critical、
// info、tech low），git 元数据用 -c 注入避免依赖全局配置。
func writeNucleiFixtureRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"http/cves/cve-2024-1234-test.yaml": `id: http/cves/2024/cve-2024-1234-test
info:
  name: CVE-2024-1234 Test Template
  severity: critical
  tags:
    - cve
    - cve2024
    - cve-2024-1234
requests:
  - method: GET
    path: "{{BaseURL}}/"
`,
		"http/misc/info-probe.yaml": `id: http/misc/info-probe
info:
  name: Info Probe
  severity: info
  tags:
    - misc
    - probe
requests:
  - method: GET
    path: "{{BaseURL}}/"
`,
		"http/technologies/wp-detect.yaml": `id: http/technologies/wp-detect
info:
  name: WordPress Detection
  severity: low
  tags:
    - tech
    - wordpress
requests:
  - method: GET
    path: "{{BaseURL}}/"
`,
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	run("add", ".")
	run("-c", "user.email=test@local", "-c", "user.name=test", "commit", "-qm", "init")
	return dir
}

// nucleiSubHelper 订阅源读写助手（测试内统一 Save/Get/启停，源随用例清理）。
type nucleiSubHelper struct{ pg *db.DB }

func (h *nucleiSubHelper) save(t *testing.T, name, kind, url, schedule string) int64 {
	t.Helper()
	id, err := h.pg.SaveNucleiSubscription(&db.NucleiSubscription{Name: name, Kind: kind, URL: url, Schedule: schedule, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.pg.DeleteNucleiSubscription(id) })
	return id
}

func (h *nucleiSubHelper) get(t *testing.T, id int64) *db.NucleiSubscription {
	t.Helper()
	sub, err := h.pg.GetNucleiSubscription(id)
	if err != nil || sub == nil {
		t.Fatalf("读订阅源 %d: %v %v", id, err, sub)
	}
	return sub
}

func (h *nucleiSubHelper) setEnabled(t *testing.T, id int64, enabled bool) {
	t.Helper()
	sub := h.get(t, id)
	sub.Enabled = enabled
	if _, err := h.pg.SaveNucleiSubscription(sub); err != nil {
		t.Fatal(err)
	}
}

func TestNucleiSyncAndSearch(t *testing.T) {
	s, pg := taskHallTestServer(t)
	dataDir := t.TempDir()
	s.dataDir = dataDir
	repo := writeNucleiFixtureRepo(t)

	sub := &nucleiSubHelper{pg: pg}
	// 源名带 t.Name()：共享派生库上订阅源名 UNIQUE，避免与上次执行残留的行撞名
	//（upsert 会复用旧 id，把旧 run 带进断言）。
	id := sub.save(t, "test-source-"+t.Name(), "custom", repo, "")

	// 首次同步：三模板全为新增。
	if err := SyncNucleiSource(t.Context(), pg, dataDir, sub.get(t, id)); err != nil {
		t.Fatalf("首次同步: %v", err)
	}
	runs, err := pg.ListNucleiSyncRuns(id, 5)
	if err != nil || len(runs) != 1 {
		t.Fatalf("应有 1 条成功 run: %v %d", err, len(runs))
	}
	if runs[0].Error != "" || runs[0].Added != 3 || runs[0].Updated != 0 || runs[0].Removed != 0 {
		t.Fatalf("run 计数不符（应 +3 ~0 -0）: %+v", runs[0])
	}
	if n, _ := pg.CountNucleiTemplates(id); n != 3 {
		t.Fatalf("应有 3 条模板，实际 %d", n)
	}

	// 检索：q 命中（FTS on id+name）、severity、tag、cve 前缀组合。检索面是
	// 全库的，共享派生库上可能混有残留源行——按 source_id 过滤到本源再断言。
	for _, tc := range []struct {
		q, sev, tag, cve string
		want             int
	}{{"cve-2024-1234", "", "", "", 1}, {"wordpress", "", "", "", 1}, {"", "critical", "", "", 1},
		{"", "", "wordpress", "", 1}, {"", "", "", "CVE-2024", 1}, {"", "", "", "", 3}} {
		all, err := pg.SearchNucleiTemplates(tc.q, tc.sev, tc.tag, tc.cve, 50)
		if err != nil {
			t.Fatalf("检索 q=%q sev=%q: %v", tc.q, tc.sev, err)
		}
		got := 0
		for _, r := range all {
			if r.SourceID == id {
				got++
			}
		}
		if got != tc.want {
			t.Errorf("检索 q=%q sev=%q tag=%q cve=%q 本源应 %d 条，实际 %d", tc.q, tc.sev, tc.tag, tc.cve, tc.want, got)
		}
	}
	hits, _ := pg.SearchNucleiTemplates("cve-2024-1234", "", "", "", 20)
	if len(hits) == 1 && (hits[0].Severity != "critical" || len(hits[0].CVEIDs) != 1 || hits[0].CVEIDs[0] != "CVE-2024-1234") {
		t.Fatalf("CVE 提升与严重度不符: %+v", hits[0])
	}

	// 二次同步：改 1 条 + 加 1 条 + 删 1 条 → +1 ~2 -1。
	if err := os.Remove(filepath.Join(repo, "http", "misc", "info-probe.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "http/misc/extra.yaml"), []byte("id: http/misc/extra\ninfo:\n  name: Extra\n  severity: medium\n  tags:\n    - misc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SyncNucleiSource(t.Context(), pg, dataDir, sub.get(t, id)); err != nil {
		t.Fatalf("二次同步: %v", err)
	}
	runs, _ = pg.ListNucleiSyncRuns(id, 5)
	if len(runs) != 2 {
		t.Fatalf("应有 2 条 run，实际 %d", len(runs))
	}
	if runs[0].Added != 1 || runs[0].Updated != 2 || runs[0].Removed != 1 || runs[0].Error != "" {
		t.Fatalf("二次同步计数不符（应 +1 ~2 -1）: %+v", runs[0])
	}

	// 本地源不做克隆：dataDir/nuclei 下不应出现该源目录（只读引用不复制）。
	if _, err := os.Stat(filepath.Join(dataDir, "nuclei", "test-source")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("本地源不应复制到 dataDir/nuclei: %v", err)
	}
}

func TestNucleiSyncFailureRecorded(t *testing.T) {
	_, pg := taskHallTestServer(t)
	dataDir := t.TempDir()

	// 无效 URL（http:// 明文被拒）→ 失败 run 落库，不静默。
	sub := &nucleiSubHelper{pg: pg}
	id := sub.save(t, "bad-source-"+t.Name(), "custom", "http://insecure.example/repo.git", "")
	if err := SyncNucleiSource(t.Context(), pg, dataDir, sub.get(t, id)); err == nil {
		t.Fatal("http:// 订阅源应被拒绝")
	}
	runs, err := pg.ListNucleiSyncRuns(id, 5)
	if err != nil || len(runs) != 1 || runs[0].Error == "" {
		t.Fatalf("失败应落 error run: %v %+v", err, runs)
	}
}

func TestNucleiTemplateBodyReadOnly(t *testing.T) {
	_, pg := taskHallTestServer(t)
	root := writeNucleiFixtureRepo(t)

	// 正文读取 + 摘要截断。
	body, err := pg.GetNucleiTemplateBody(root, "http/cves/cve-2024-1234-test.yaml", 20)
	if err != nil {
		t.Fatalf("正文读取: %v", err)
	}
	if len([]rune(body)) > 20 || body == "" {
		t.Fatalf("摘要应非空且 ≤20 rune: %q", body)
	}

	// 穿越拒绝：../ 与多级绝对化路径都到不了仓库外。
	for _, bad := range []string{"../escape.yaml", "../../etc/passwd", "/etc/passwd", "..%2fescape.yaml"} {
		if _, err := pg.GetNucleiTemplateBody(root, bad, 100); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("穿越路径 %q 应 os.ErrNotExist，实际 %v", bad, err)
		}
	}
}

func TestNucleiSourceValidation(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		url      string
		isLocal  bool
		hasError bool
	}{{"", false, true}, {"http://x.example/a.git", false, true}, {"ftp://y", false, true},
		{"relative/path", false, true}, {"https://github.com/pd/nuclei-templates", false, false},
		{dir, true, false}, {filepath.Join(dir, "no-such-dir"), false, true}} {
		isLocal, err := validateNucleiSourceURL(tc.url)
		if tc.hasError && err == nil {
			t.Errorf("URL %q 应报错", tc.url)
		}
		if !tc.hasError && err != nil {
			t.Errorf("URL %q 不应报错: %v", tc.url, err)
		}
		if !tc.hasError && isLocal != tc.isLocal {
			t.Errorf("URL %q isLocal 应 %v，实际 %v", tc.url, tc.isLocal, isLocal)
		}
	}

	// 源名收敛：穿越串收敛为安全目录名（无路径分隔符、不能是 .. 或空）。
	for _, in := range []string{"../../etc", "..", "..\\..\\win", "  ", ""} {
		got := sanitizeNucleiSourceName(in)
		if got == "" || got == "." || got == ".." || strings.ContainsAny(got, "/\\") {
			t.Errorf("sanitize %q 应收敛为安全目录名，实际 %q", in, got)
		}
	}
}

func TestNucleiCronMatches(t *testing.T) {
	mk := func(min, hour, day, mon, dow int) time.Time {
		return time.Date(2026, time.Month(mon), day, hour, min, 0, 0, time.Local)
	}
	for _, tc := range []struct {
		spec string
		t    time.Time
		want bool
	}{{"* * * * *", mk(7, 4, 15, 6, 1), true},
		{"0 4 * * *", mk(0, 4, 15, 6, 1), true},
		{"0 4 * * *", mk(1, 4, 15, 6, 1), false},
		{"*/15 * * * *", mk(45, 0, 15, 6, 1), true},
		{"*/15 * * * *", mk(7, 0, 15, 6, 1), false},
		{"0 4,8 * * *", mk(0, 8, 15, 6, 1), true},
		{"0 4,8 * * *", mk(0, 6, 15, 6, 1), false},
		{"0 0 1 * *", mk(0, 0, 1, 6, 1), true},
		{"0 0 1 * *", mk(0, 0, 2, 6, 1), false},
		// 日/周双受限 = OR：1 号或周日任一命中即可（Go 周日=0；2026-06-01 是周一，
		// 06-07 是周日——两条分别踩 OR 的两边，第三条两边都不中）。
		{"0 0 1 * 0", mk(0, 0, 1, 6, 1), true},
		{"0 0 1 * 0", mk(0, 0, 7, 6, 2), true},
		{"0 0 1 * 0", mk(0, 0, 9, 6, 3), false},
		// 单边受限 = AND：周限了周日、日没限 → 只在周日命中。
		{"0 0 * * 0", mk(0, 0, 7, 6, 2), true},
		{"0 0 * * 0", mk(0, 0, 8, 6, 3), false},
		{"", mk(0, 4, 15, 6, 1), false},
		{"* * * *", mk(7, 4, 15, 6, 1), false}} {
		if got := CronMatches(tc.spec, tc.t); got != tc.want {
			t.Errorf("CronMatches(%q, %s) 应 %v，实际 %v", tc.spec, tc.t.Format("01-02 15:04 周一"), tc.want, got)
		}
	}
}

func TestNucleiDispatchCronAndDedup(t *testing.T) {
	s, pg := taskHallTestServer(t)
	dataDir := t.TempDir()
	s.dataDir = dataDir
	repo := writeNucleiFixtureRepo(t)

	sub := &nucleiSubHelper{pg: pg}
	id := sub.save(t, "cron-source-"+t.Name(), "custom", repo, "* * * * *")
	disabled := sub.save(t, "off-source-"+t.Name(), "custom", repo, "* * * * *")
	sub.setEnabled(t, disabled, false)

	now := time.Now()
	sc := &Scheduler{s: s, pg: pg, now: func() time.Time { return now }}
	sc.dispatchNucleiSyncs() // 命中：同步 cron-source
	runs, err := pg.ListNucleiSyncRuns(id, 10)
	if err != nil || len(runs) != 1 || runs[0].Error != "" || runs[0].Added != 3 {
		t.Fatalf("cron 命中应同步成功: %v %+v", err, runs)
	}
	offRuns, _ := pg.ListNucleiSyncRuns(disabled, 10)
	if len(offRuns) != 0 {
		t.Fatalf("停用源不应被同步: %+v", offRuns)
	}

	sc.dispatchNucleiSyncs() // 同分钟去重：不新增 run
	runs2, _ := pg.ListNucleiSyncRuns(id, 10)
	if len(runs2) != 1 {
		t.Fatalf("同一分钟应去重（仍 1 条 run），实际 %d", len(runs2))
	}

	// 推进时钟过冷却锚 → 可再次同步。
	now = now.Add(2 * time.Minute)
	sc.dispatchNucleiSyncs()
	runs3, _ := pg.ListNucleiSyncRuns(id, 10)
	if len(runs3) != 2 {
		t.Fatalf("过分钟后应可再同步（2 条 run），实际 %d", len(runs3))
	}
	// 二轮是全量对账：集合没变 → +0 ~3 -0。
	if runs3[0].Added != 0 || runs3[0].Updated != 3 || runs3[0].Removed != 0 {
		t.Fatalf("二轮计数不符（应 +0 ~3 -0）: %+v", runs3[0])
	}
}
