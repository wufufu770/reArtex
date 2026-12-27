package traffic

// W3E 完整性回归：blob 落盘权限、同秒 >10000 序号回绕覆盖、DeleteHost 的
// LIKE 通配符误删、出网拒绝审计明文凭据、未归属字面 IP 段规则缺口。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestW3EBlobPermissionsAndLegacyMigration 钉住 _blobs 树 0700/0600 权限，
// 与 evidence/store.go 一致；已有 0755/0644 的旧树在 Open 时被最小 chmod 迁移。
func TestW3EBlobPermissionsAndLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	oldBucket := filepath.Join(dir, "_blobs", "sha256", "aa")
	if err := os.MkdirAll(oldBucket, 0o755); err != nil {
		t.Fatal(err)
	}
	oldBlob := filepath.Join(oldBucket, strings.Repeat("a", 64)+".bin")
	if err := os.WriteFile(oldBlob, []byte("legacy-sensitive-body"), 0o644); err != nil {
		t.Fatal(err)
	}

	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	for _, d := range []string{
		dir,
		filepath.Join(dir, "_index"),
		filepath.Join(dir, "_blobs"),
		filepath.Join(dir, "_blobs", "sha256"),
		oldBucket,
	} {
		st, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != 0o700 {
			t.Errorf("目录 %s 权限=%04o，期望 0700", d, got)
		}
	}
	st, err := os.Stat(oldBlob)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Errorf("历史 blob 权限=%04o，期望 0600（Open 应做兼容迁移）", got)
	}

	// 新写入的大正文必须落严格权限。
	big := []byte(strings.Repeat("SENSITIVE-DATA-", maxInlineBody/15+64))
	tr.record(newFlow("perm.example.com", "GET", "/dump", nil, big))
	var hash string
	if err := tr.DB().QueryRow(`SELECT resp_blob FROM exchange_bodies LIMIT 1`).Scan(&hash); err != nil || len(hash) != 64 {
		t.Fatalf("大正文未落 blob: hash=%q err=%v", hash, err)
	}
	blob := filepath.Join(dir, "_blobs", "sha256", hash[:2], hash+".bin")
	st, err = os.Stat(blob)
	if err != nil {
		t.Fatalf("新 blob 未落盘: %v", err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Errorf("新 blob 权限=%04o，期望 0600", got)
	}
	if got := filepath.Base(filepath.Dir(blob)); len(got) != 2 {
		t.Fatalf("意外的 blob 桶路径: %s", blob)
	}
	bdir, err := os.Stat(filepath.Dir(blob))
	if err != nil {
		t.Fatal(err)
	}
	if got := bdir.Mode().Perm(); got != 0o700 {
		t.Errorf("新 blob 桶目录权限=%04o，期望 0700", got)
	}
}

// TestW3ERecordExchangeNoSameSecondWrapOverwrite 钉住 seq>10000 同秒不回绕、
// 显式 INSERT 冲突不覆盖既有取证正文。
func TestW3ERecordExchangeNoSameSecondWrapOverwrite(t *testing.T) {
	tr, _ := openTraffic(t)
	now := time.Now().Unix()
	wrapID := fmt.Sprintf("%d-0001", now)
	// 模拟同秒第 10001 条之前的既有记录（旧算法第 10001 条会回绕成 wrapID）。
	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,?,?,?,?,?,?,?,?,?,'')`, wrapID, now, "first.example.com", "GET", "/first", "http://first.example.com/first", 200, "text/plain", 0, 5); err != nil {
		t.Fatal(err)
	}

	tr.seq.Store(10000)
	tr.record(newFlow("second.example.com", "GET", "/second", nil, []byte("second")))

	n, err := tr.Count()
	if err != nil || n != 2 {
		t.Fatalf("同秒第 10001 条应新增一行而不是覆盖，Count=(%d,%v)", n, err)
	}
	var firstURL, secondURL string
	if err := tr.DB().QueryRow(`SELECT url FROM exchanges WHERE id=?`, wrapID).Scan(&firstURL); err != nil {
		t.Fatalf("既有记录被覆盖: %v", err)
	}
	if firstURL != "http://first.example.com/first" {
		t.Fatalf("既有记录正文被改写: %q", firstURL)
	}
	if err := tr.DB().QueryRow(`SELECT url FROM exchanges WHERE host='second.example.com'`).Scan(&secondURL); err != nil {
		t.Fatal(err)
	}
	var newID string
	if err := tr.DB().QueryRow(`SELECT id FROM exchanges WHERE host='second.example.com'`).Scan(&newID); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(newID, "-10001") {
		t.Fatalf("全量单调序号应产生 -10001 后缀，实际 %q", newID)
	}

	// 再制造一次确定的 id 冲突：把该 id 上的既有行标记成哨兵，seq 回退 1，
	// 下一条记录会撞同一个 id；显式 INSERT 必须报错放弃，绝不 REPLACE 旧行。
	conflictID := newID
	if _, err := tr.DB().Exec(`UPDATE exchanges SET host='sentinel.example.com', url='http://sentinel.example.com/sentinel' WHERE id=?`, conflictID); err != nil {
		t.Fatal(err)
	}
	tr.seq.Store(10000)
	tr.record(newFlow("third.example.com", "GET", "/third", nil, []byte("third")))
	var sentinel string
	if err := tr.DB().QueryRow(`SELECT url FROM exchanges WHERE id=?`, conflictID).Scan(&sentinel); err != nil {
		t.Fatalf("冲突覆盖了既有行: %v", err)
	}
	if sentinel != "http://sentinel.example.com/sentinel" {
		t.Fatalf("冲突后既有行被改写: %q", sentinel)
	}
	if n, err = tr.Count(); err != nil || n != 2 {
		t.Fatalf("冲突写入必须放弃新增，Count=(%d,%v)", n, err)
	}
}

// TestW3EDeleteHostLiteralWildcards 钉住 DeleteHost 是字面子串匹配：
// host="%"/"_" 不得被当成 LIKE 通配符删光全库。
func TestW3EDeleteHostLiteralWildcards(t *testing.T) {
	tr, _ := openTraffic(t)
	hosts := []string{"plain.example.com", "wild%card.example.com", "under_score.example.com"}
	for i, h := range hosts {
		if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,?,?,?,?,?,?,?,?,?,'')`, fmt.Sprintf("1-%04d", i+1), 1, h, "GET", "/", "http://"+h+"/", 200, "text/plain", 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	n, err := tr.DeleteHost("%")
	if err != nil || n != 1 {
		t.Fatalf("DeleteHost(%%)=(%d,%v)，应只删含字面 %% 的 1 行", n, err)
	}
	n, err = tr.DeleteHost("_")
	if err != nil || n != 1 {
		t.Fatalf("DeleteHost(_)=(%d,%v)，应只删含字面 _ 的 1 行", n, err)
	}
	total, err := tr.Count()
	if err != nil || total != 1 {
		t.Fatalf("剩余应为 1 行，实际 (%d,%v)", total, err)
	}
	var left string
	if err := tr.DB().QueryRow(`SELECT host FROM exchanges`).Scan(&left); err != nil || left != "plain.example.com" {
		t.Fatalf("误删普通主机: host=%q err=%v", left, err)
	}
}

// TestW3EEgressAuditRedactsCredentials 钉住出网拒绝进审计链的 payload 已剥
// userinfo/query/fragment，且保留 [agent 出网] 语义；流量取证正文不受影响。
func TestW3EEgressAuditRedactsCredentials(t *testing.T) {
	d := EgressDecision{
		TaskID:     5,
		Attributed: true,
		Host:       "a.example.com",
		URL:        "https://user:S3CRET@a.example.com/api/v1?api_key=SECRET&token=TOK#frag",
		Method:     "GET",
		Allowed:    false,
		Reason:     "[agent 出网] 拒绝 https://user:S3CRET@a.example.com/x?api_key=SECRET#frag（凭据不得回显）",
		ReasonCode: "blocked_address",
	}
	raw := string(d.auditPayload())
	for _, secret := range []string{"SECRET", "S3CRET", "TOK"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("审计 payload 泄漏 %s: %s", secret, raw)
		}
	}
	var audit map[string]any
	if err := json.Unmarshal([]byte(raw), &audit); err != nil {
		t.Fatalf("审计 payload 非合法 JSON: %v", err)
	}
	if audit["url"] != "https://a.example.com/api/v1" {
		t.Fatalf("审计 url 应剥 userinfo/query/fragment: %v", audit["url"])
	}
	reason, _ := audit["reason"].(string)
	if !strings.Contains(reason, "[agent 出网]") || !strings.Contains(reason, "凭据不得回显") {
		t.Fatalf("审计 reason 应保留前缀语义与中文说明: %q", reason)
	}

	// 走真实判定入口：d.URL 仍保留完整取证 URL，但审计 payload 不含凭据。
	tr := &Traffic{}
	tr.SetEgressScope(&egressScopeStub{hosts: map[int64][]string{5: {"b.example.com"}}})
	req := egressRequest(t, 5, "https://user:S3CRET@a.example.com/x?api_key=SECRET#frag")
	got := tr.egressDecide(context.Background(), req, 5, true)
	if got.Allowed {
		t.Fatal("范围外目的地必须拒绝")
	}
	if !strings.Contains(got.URL, "api_key=SECRET") {
		t.Fatalf("流量取证 URL 不应被脱敏: %q", got.URL)
	}
	if strings.Contains(string(got.auditPayload()), "SECRET") {
		t.Fatalf("拒绝判定的审计 chain 不得含明文凭据: %s", got.auditPayload())
	}
}

// TestW3EUnattributedLiteralIPBlocked 钉住未归属分支对字面受限 IP 也执行
// CheckHost 字面段规则（即使平台通道白名单写了 127.0.0.1 也不放开）。
func TestW3EUnattributedLiteralIPBlocked(t *testing.T) {
	t.Setenv("ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK", "")
	t.Setenv("ARTEX_TRAFFIC_EGRESS_ALLOW_LOCAL", "")
	tr := &Traffic{}
	tr.SetPlatformChannels(mustParseChannels(t, `[{"name":"enrich","hosts":["127.0.0.1"]}]`))
	req := egressRequest(t, 0, "http://127.0.0.1/x")
	d := tr.egressDecide(context.Background(), req, 0, false)
	if d.Allowed {
		t.Fatalf("未归属字面环回 IP 必须被 CheckHost 拦下: %+v", d)
	}
	if d.ReasonCode != "localhost" && d.ReasonCode != "blocked_address" {
		t.Fatalf("应归类为受限段拒绝，实际 %q（reason=%s）", d.ReasonCode, d.Reason)
	}
}
