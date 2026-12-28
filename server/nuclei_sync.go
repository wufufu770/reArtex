package server

// K-01（0.15.226）Nuclei 订阅同步器：拉取（git clone/pull）→ 解析（YAML 元数据）
// → 入库（ReplaceNucleiSourceTemplates）三步，任何一步失败都记同步 run，不静默。
//
// 纪律（卡面口径）：
//   - 模板目录只读引用：dataDir/nuclei/<源名>/ 只由同步器写（operator 触发或
//     cron 到点）；agent 侧无任何写入口（工具面只有 nuclei_search/nuclei_lookup
//     两个只读工具；pathguard 的工作区收敛本就把 agent 的可写面限在会话目录，
//     dataDir/nuclei 在会话目录之外 = agent 写模板文件天然被拒，无需改 pathguard）；
//   - 出网口径（差异登记）：git clone 走服务器进程（operator 配置订阅源 = 操作者
//     可信面动作，与上传 skill/配置 LLM 同信任级）；A-01 的任务级受控出口管的是
//     agent 运行期流量，管不到 operator 手动配置的订阅源。URL 只允许 https:// 与
//     本地已存在目录（测试/内网镜像用），凭据不进 URL（卡面：凭据走加密配置，
//     当前官方源无需凭据）；
//   - cron 用内置最小匹配器（5 字段：分 时 日 月 周；支持 * 与 */n 与列表），
//     不引外部 cron 依赖（磁盘 93%，能不引就不引）；空 schedule = 仅手动。
//     Scheduler 每 tick 扫一遍启用源：cron 命中且该分钟未跑过才同步，每 tick
//     最多一个源（同 J-04 的内联纪律，无 goroutine 增量）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"gopkg.in/yaml.v3"
)

// nucleiSyncTimeout 是单次同步的整体超时（官方源 shallow clone 也在分钟级）。
const nucleiSyncTimeout = 10 * time.Minute

// nucleiMaxTemplates 单源模板入库上限（防病态仓库拖死事务；官方源 ~9k 条远低于此）。
const nucleiMaxTemplates = 50000

// nucleiTemplateBodyExcerpt 是 nuclei_lookup 返回的正文摘要长度（模板正文只读引用，
// agent 拿元数据 + 摘要足够决策；完整正文在仓库文件里，走 Tier2/3 审批的执行类
// 工具才碰）。
const nucleiTemplateBodyExcerpt = 2000

// sanitizeNucleiSourceName 把订阅源名收敛成目录名安全串（防穿越：只留字母数字
// 与 .-_，拒绝纯 . 与 ..）。
func sanitizeNucleiSourceName(name string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		out = "source"
	}
	return out
}

// validateNucleiSourceURL 校验订阅源 URL：https:// 或本地已存在目录。
// 凭据不进 URL（与 :14 卡面口径对齐）：解析后拒 userinfo/query/fragment，
// 错误文案固定不回显原 URL，避免凭据经 400/审计/失败 run 外泄。
// 返回 (isLocal, error)。
func validateNucleiSourceURL(raw string) (bool, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return false, errors.New("订阅源 URL 不能为空")
	}
	parsed, perr := url.Parse(u)
	if perr != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false, errors.New("订阅源 URL 不允许 userinfo、query 或 fragment（凭据不进 URL）")
	}
	if strings.HasPrefix(u, "https://") {
		if parsed.Scheme != "https" || parsed.Host == "" {
			return false, errors.New("订阅源 URL 不是合法的 https 地址")
		}
		return false, nil
	}
	// 本地目录（绝对路径）：必须已存在（测试夹具/内网镜像）。相对路径拒绝——
	// 相对 cwd 的隐式解析是穿越面。
	if filepath.IsAbs(u) {
		if st, err := os.Stat(u); err == nil && st.IsDir() {
			return true, nil
		}
		return false, errors.New("本地订阅源目录不存在或不可读")
	}
	return false, errors.New("订阅源 URL 只允许 https:// 或本地绝对路径目录")
}

// nucleiYAMLMeta 是模板文件里同步器关心的最小元数据子集。
type nucleiYAMLMeta struct {
	ID   string `yaml:"id"`
	Info struct {
		Name     string   `yaml:"name"`
		Severity string   `yaml:"severity"`
		Tags     []string `yaml:"tags"`
	} `yaml:"info"`
}

// parseNucleiTemplateMeta 解析单模板文件的元数据。severity 校验沿用 nuclei 五档
// （info/low/medium/high/critical）；tags 里的 CVE-xxxx 串提升进 cve_ids。
//
// 只读限长（S3NZ-NUCLEI-BOUND）：先 Lstat 拒符号链接/非普通文件，再 Open +
// io.LimitReader(f, 512*1024+1) 限长读取——不再 os.ReadFile 全量吞进内存后
// 才判 512KiB；超限记「模板文件过大」并由 collectNucleiTemplates 计入 failed++。
func parseNucleiTemplateMeta(path string, relPath string) (db.NucleiTemplate, error) {
	t := db.NucleiTemplate{Path: filepath.ToSlash(relPath)}
	st, err := os.Lstat(path)
	if err != nil {
		return t, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return t, fmt.Errorf("模板文件不允许符号链接: %s", relPath)
	}
	if !st.Mode().IsRegular() {
		return t, fmt.Errorf("模板文件不是普通文件: %s", relPath)
	}
	f, err := os.Open(path)
	if err != nil {
		return t, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 512*1024+1))
	if err != nil {
		return t, err
	}
	if len(raw) > 512*1024 {
		return t, fmt.Errorf("模板文件过大: %s", relPath)
	}
	var meta nucleiYAMLMeta
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return t, err
	}
	if strings.TrimSpace(meta.ID) == "" {
		return t, fmt.Errorf("模板缺 id: %s", relPath)
	}
	t.ID = strings.TrimSpace(meta.ID)
	t.Name = strings.TrimSpace(meta.Info.Name)
	sev := strings.ToLower(strings.TrimSpace(meta.Info.Severity))
	switch sev {
	case "info", "low", "medium", "high", "critical":
		t.Severity = sev
	default:
		t.Severity = "info"
	}
	seen := map[string]bool{}
	for _, tag := range meta.Info.Tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		t.Tags = append(t.Tags, tag)
		if upper := strings.ToUpper(tag); strings.HasPrefix(upper, "CVE-") && !seen[upper] {
			seen[upper] = true
			t.CVEIDs = append(t.CVEIDs, upper)
		}
	}
	return t, nil
}

// collectNucleiTemplates 走仓库目录收集全部模板元数据。
func collectNucleiTemplates(root string) ([]db.NucleiTemplate, int, error) {
	out := []db.NucleiTemplate{}
	failed := 0
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			failed++ // 不可读的子树跳过并计入 failed
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".yaml" && ext != ".yml" {
			return nil
		}
		if len(out) >= nucleiMaxTemplates {
			return filepath.SkipAll
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = filepath.Base(path)
		}
		t, perr := parseNucleiTemplateMeta(path, rel)
		if perr != nil {
			failed++
			return nil
		}
		out = append(out, t)
		return nil
	})
	return out, failed, walkErr
}

// runNucleiGit 执行一条 git 命令（argv 直传，不经 shell；超时强杀）。
func runNucleiGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		// git argv（clone URL 带 userinfo/query）与输出都可能回显凭据，
		// 统一脱敏后上抛，调用方与失败 run 不得落明文。
		return fmt.Errorf("git %s: %s: %s",
			redactExternalURLsInText(strings.Join(args, " ")),
			redactExternalTransportError(err),
			redactExternalURLsInText(trunc(string(out), 300)))
	}
	return nil
}

// SyncNucleiSource 同步一个订阅源：拉取→解析→入库。成功落带计数的成功 run；
// 任何一步失败落 error run 并返回错误（调用方记日志，不重试堆积）。
func SyncNucleiSource(ctx context.Context, pg *db.DB, dataDir string, sub *db.NucleiSubscription) error {
	if sub == nil {
		return errors.New("订阅源为空")
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, nucleiSyncTimeout)
	defer cancel()
	isLocal, err := validateNucleiSourceURL(sub.URL)
	if err != nil {
		recordNucleiFailure(pg, sub.ID, started, err)
		return err
	}
	if dataDir == "" {
		err := errors.New("dataDir 未配置，无法落模板目录")
		recordNucleiFailure(pg, sub.ID, started, err)
		return err
	}
	target := filepath.Join(dataDir, "nuclei", sanitizeNucleiSourceName(sub.Name))
	if isLocal {
		// 本地源：直接在源目录上解析（不复制——只读引用，不产生第二份磁盘占用）。
		target = sub.URL
	} else {
		if _, stErr := os.Stat(filepath.Join(target, ".git")); stErr == nil {
			// 已有克隆：fetch + reset 到远端最新（pull 在 detached/浅克隆上不可靠）。
			if err := runNucleiGit(ctx, target, "fetch", "--depth", "1", "origin"); err != nil {
				recordNucleiFailure(pg, sub.ID, started, err)
				return err
			}
			if err := runNucleiGit(ctx, target, "reset", "--hard", "FETCH_HEAD"); err != nil {
				recordNucleiFailure(pg, sub.ID, started, err)
				return err
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				recordNucleiFailure(pg, sub.ID, started, err)
				return err
			}
			if err := runNucleiGit(ctx, filepath.Dir(target), "clone", "--depth", "1", strings.TrimSpace(sub.URL), target); err != nil {
				recordNucleiFailure(pg, sub.ID, started, err)
				return err
			}
		}
	}
	// 解析。
	templates, failed, err := collectNucleiTemplates(target)
	if err != nil {
		recordNucleiFailure(pg, sub.ID, started, err)
		return err
	}
	// 计数：与库中该源现有集合对账（added=新增 id、updated=已有 id、removed=消失 id）。
	oldIDs, err := pg.NucleiSourceTemplateIDs(sub.ID)
	if err != nil {
		recordNucleiFailure(pg, sub.ID, started, err)
		return err
	}
	newIDs := map[string]bool{}
	for _, t := range templates {
		newIDs[t.ID] = true
	}
	added, updated := 0, 0
	for id := range newIDs {
		if oldIDs[id] {
			updated++
		} else {
			added++
		}
	}
	removed := len(oldIDs) - updated // 旧集合里不在新集合的
	if removed < 0 {
		removed = 0
	}
	if _, err := pg.ReplaceNucleiSourceTemplates(sub.ID, templates, started, added, updated, removed); err != nil {
		recordNucleiFailure(pg, sub.ID, started, err)
		return err
	}
	if failed > 0 {
		log.Printf("[nuclei] 源 %q 同步完成但有 %d 个文件解析失败（跳过）", sub.Name, failed)
	}
	log.Printf("[nuclei] 源 %q 同步完成：+%d ~%d -%d（%s）", sub.Name, added, updated, removed, time.Since(started).Round(time.Second))
	return nil
}

// recordNucleiFailure 落失败 run（三步制的「任何一步失败都记」，不静默）。
func recordNucleiFailure(pg *db.DB, sourceID int64, started time.Time, cause error) {
	_, _ = pg.RecordNucleiSyncRun(&db.NucleiSyncRun{
		SourceID: sourceID, StartedAt: started,
		Error: trunc(redactExternalURLsInText(cause.Error()), 500),
	})
}

// ── 最小 cron 匹配器 ─────────────────────────────────────────────────────────

// cronFieldMatch 判单字段：v 是否命中 spec（支持 *、*/n、a、a-b、a-b/n、逗号列表）。
// */n 与 a-b/n 的锚点不同：* 基底锚 0（*/15 命中 0/15/30/45），区间基底锚区间下界。
func cronFieldMatch(spec string, v int) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "*" {
		return true
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(strings.TrimSpace(part[i+1:]))
			if err != nil || n <= 0 {
				continue
			}
			step = n
			part = part[:i]
		}
		if part == "*" || part == "" {
			// 星号基底：锚 0（标准 cron 语义——*/15 只命中 0,15,30,45）。
			if v%step == 0 {
				return true
			}
			continue
		}
		lo, hi := 0, 0
		if i := strings.Index(part, "-"); i >= 0 {
			a, aerr := strconv.Atoi(strings.TrimSpace(part[:i]))
			b, berr := strconv.Atoi(strings.TrimSpace(part[i+1:]))
			if aerr != nil || berr != nil {
				continue
			}
			lo, hi = a, b
		} else {
			a, aerr := strconv.Atoi(part)
			if aerr != nil {
				continue
			}
			lo, hi = a, a
		}
		if v < lo || v > hi {
			continue
		}
		if (v-lo)%step == 0 {
			return true
		}
	}
	return false
}

// CronMatches 判 spec（5 字段 cron：分 时 日 月 周）是否命中时刻 t。
// 字段数不对（含空 spec）返回 false——schedule 为空=仅手动（调用方先判空）。
// 日/周按标准 cron 语义：双受限取 OR，单边受限取 AND（未受限边恒真）。
func CronMatches(spec string, t time.Time) bool {
	fields := strings.Fields(strings.TrimSpace(spec))
	if len(fields) != 5 {
		return false
	}
	if !cronFieldMatch(fields[0], t.Minute()) || !cronFieldMatch(fields[1], t.Hour()) ||
		!cronFieldMatch(fields[3], int(t.Month())) {
		return false
	}
	domRestricted := fields[2] != "*" && fields[2] != ""
	dowRestricted := fields[4] != "*" && fields[4] != ""
	domMatch := cronFieldMatch(fields[2], t.Day())
	dowMatch := cronFieldMatch(fields[4], int(t.Weekday())) // Go: 0=周日，cron 0=周日同口径
	if domRestricted && dowRestricted {
		return domMatch || dowMatch
	}
	return domMatch && dowMatch
}

// dispatchNucleiSyncs 是 Scheduler 每 tick 的 nuclei 一路（J-04 同款内联纪律）：
// 启用源里 cron 命中且该分钟未跑过的，最多同步一个源（一轮一个，不堆积）。
func (sc *Scheduler) dispatchNucleiSyncs() {
	if sc.pg == nil || sc.s.dataDir == "" {
		return
	}
	subs, err := sc.pg.ListNucleiSubscriptions()
	if err != nil {
		log.Printf("[nuclei] 订阅源扫描失败: %v", err)
		return
	}
	now := sc.now()
	for i := range subs {
		sub := &subs[i]
		if !sub.Enabled || strings.TrimSpace(sub.Schedule) == "" {
			continue
		}
		if !CronMatches(sub.Schedule, now) {
			continue
		}
		// 同一分钟去重（最近 run 的 started_at 落在本分钟内 = 已跑过）。
		if last, lerr := sc.pg.LatestNucleiSyncStart(sub.ID); lerr == nil &&
			now.Sub(last) < time.Minute && last.Before(now.Add(time.Second)) {
			continue
		}
		if err := SyncNucleiSource(context.Background(), sc.pg, sc.s.dataDir, sub); err != nil {
			log.Printf("[nuclei] 源 %q 定时同步失败: %v", sub.Name, err)
		}
		return // 每 tick 至多一个源
	}
}
