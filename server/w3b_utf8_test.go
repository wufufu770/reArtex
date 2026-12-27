package server

// W1c 范围外发现（S3-22A 1/2、V4 P2-10/P2-11 邻域）定点回归：
//   - recon verify_error 500B / netguard deny reason 300B 字节截断劈碎 UTF-8
//     → PG 22021，令验证门 fail-open、append-only deny 审计丢失；
//   - MarkReconSourceVerified 错误被 `_ =` 吞掉 ⇒ 落库失败不可见；
//   - sodSuggestionDecide adopted 分支因 db 层占位符跳号恒 500。
//
// 先红后绿：全部跑真路由/真 PostgreSQL（隔离派生库）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/netguard"
)

// w3bServer 与 taskHallTestServer 同装配，但 DB 不可用时 fail-closed（t.Fatalf
// 而非 Skip）——避免并发测试拆派生库时本批用例被静默跳过、出现假绿。
func w3bServer(t *testing.T) (*Server, *db.DB, http.Handler, string) {
	t.Helper()
	strategyAPIResetSoDSlot(t)
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatalf("postgres unavailable (%v) — fail-closed", err)
	}
	t.Cleanup(func() { m.Close() })
	if m.pg == nil {
		t.Fatal("postgres unavailable — fail-closed")
	}
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	t.Cleanup(func() {
		agent.ToolAugment = nil
		agent.ToolResolve = nil
	})
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return s, m.pg, s.Handler(), tok
}

// w3bReconEnv 起一个已验证通过的 fofa 源（挂载门开启），供 verify 失败用例
// 断言「失效源必须被收回」。
func w3bReconEnv(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	reconTestMasterKey(t)
	s, pg, _, _ := w3bServer(t)
	resetReconSource(t, pg, "fofa")
	if err := pg.SetReconSourceEnabled("fofa", true); err != nil {
		t.Fatal(err)
	}
	if err := pg.SaveReconSourceCredential("fofa", "a@b.c:key123"); err != nil {
		t.Fatal(err)
	}
	if err := pg.MarkReconSourceVerified("fofa", ""); err != nil {
		t.Fatal(err)
	}
	usable, err := pg.ListUsableReconSources()
	if err != nil || len(usable) != 1 || usable[0] != "fofa" {
		t.Fatalf("前置 usable 应含 fofa: %v, %v", usable, err)
	}
	return s, pg
}

// w3bAssertReconFailClosed 断言 verify_error 合法 UTF-8、≤500B，且已清空
// verified_at 并从 usable（agent 挂载门）中收回。
func w3bAssertReconFailClosed(t *testing.T, pg *db.DB, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("verify HTTP 语义应保持 200 ok=false: %d %s", rec.Code, rec.Body.String())
	}
	row, err := pg.GetReconSource("fofa")
	if err != nil || row == nil {
		t.Fatalf("读源态失败: %v, %+v", err, row)
	}
	if row.VerifiedAt != nil {
		t.Fatal("验证失败后 verified_at 必须清空（否则失效源仍挂载）")
	}
	if row.VerifyErr == "" || len(row.VerifyErr) > 500 || !utf8.ValidString(row.VerifyErr) {
		t.Fatalf("verify_error 越界或不是合法 UTF-8: len=%d valid=%v", len(row.VerifyErr), utf8.ValidString(row.VerifyErr))
	}
	usable, err := pg.ListUsableReconSources()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range usable {
		if u == "fofa" {
			t.Fatalf("验证失败的 fofa 仍在 usable 名单（fail-open）: %v", usable)
		}
	}
	var auditReason string
	err = pg.QueryRow(`SELECT reason FROM audit_events WHERE action='recon_verify_failed' ORDER BY seq DESC LIMIT 1`).Scan(&auditReason)
	if err != nil {
		t.Fatalf("verify 失败审计缺失: %v", err)
	}
	if !utf8.ValidString(auditReason) {
		t.Fatal("verify 失败审计 reason 不是合法 UTF-8")
	}
}

func w3bVerifyRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/recon/sources/fofa/verify", nil)
	req.SetPathValue("name", "fofa")
	return req
}

// TestW3BReconVerifyUTF8ErrorFailClosed 覆盖 reconVerifyHandler 两条失败分支：
//   - buildReconClient 错误（:109）与 client.Verify 错误（:116）都带 >500B
//     中文且第 500 字节落在多字节字符中间的错误；
//   - 另钉住 MarkReconSourceVerified 报错时必须显式记日志、且不破坏 HTTP 语义。
func TestW3BReconVerifyUTF8ErrorFailClosed(t *testing.T) {
	t.Run("client_error_long_chinese", func(t *testing.T) {
		s, pg := w3bReconEnv(t)
		// 用超长中文路径的坏主密钥文件触发 buildReconClient 返回中文长错误。
		// 在【第 500 字节之前】的目录段补 1/2 字节 ASCII，使第 500 字节精确
		// 落在汉字中间（补在文件名末尾不会改变前 500 字节的对齐）。
		base := t.TempDir()
		var keyErr error
		for n := 0; n < 3; n++ {
			dir := base
			for i := 0; i < 3; i++ {
				seg := strings.Repeat("密钥目录", 20)
				if i == 0 {
					seg += strings.Repeat("a", n)
				}
				dir = filepath.Join(dir, seg)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			keyPath := filepath.Join(dir, strings.Repeat("坏密钥", 20))
			if err := os.WriteFile(keyPath, []byte(strings.Repeat("测", 100)), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv(config.MasterKeyFileEnv, keyPath)
			_, keyErr = config.MasterKey()
			if keyErr != nil && len(keyErr.Error()) > 500 && !utf8.RuneStart(keyErr.Error()[500]) {
				break
			}
		}
		if keyErr == nil || len(keyErr.Error()) <= 500 || utf8.RuneStart(keyErr.Error()[500]) {
			t.Fatalf("断言前提不成立：len=%d, byte500 是 rune 起点", len(keyErr.Error()))
		}
		rec := httptest.NewRecorder()
		s.reconVerifyHandler(rec, w3bVerifyRequest())
		w3bAssertReconFailClosed(t, pg, rec)
	})

	t.Run("verify_error_long_chinese", func(t *testing.T) {
		s, pg := w3bReconEnv(t)
		longReason := strings.Repeat("测", 200) // Verify 拼装后 >500B
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"error": true, "reason": longReason})
		}))
		t.Cleanup(proxy.Close)
		s.m.globalProxy = proxy.URL
		fullErr := "FOFA 校验失败: " + longReason
		if len(fullErr) <= 500 || utf8.RuneStart(fullErr[500]) {
			t.Fatalf("断言前提不成立：len=%d, byte500 是 rune 起点", len(fullErr))
		}
		rec := httptest.NewRecorder()
		s.reconVerifyHandler(rec, w3bVerifyRequest())
		w3bAssertReconFailClosed(t, pg, rec)
	})

	t.Run("verify_error_write_failure_logged", func(t *testing.T) {
		s, pg := w3bReconEnv(t)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":true,"reason":"短错误"}`))
		}))
		t.Cleanup(proxy.Close)
		s.m.globalProxy = proxy.URL

		// 强制 MarkReconSourceVerified 的 UPDATE 报错，钉住显式判错记日志。
		if _, err := pg.Exec(`
			CREATE OR REPLACE FUNCTION w3b_block_verify_error() RETURNS trigger AS $$
			BEGIN RAISE EXCEPTION 'w3b 强制验证态写失败'; END;
			$$ LANGUAGE plpgsql`); err != nil {
			t.Fatal(err)
		}
		if _, err := pg.Exec(`
			CREATE TRIGGER w3b_block_verify_error_trg BEFORE UPDATE ON recon_sources
			FOR EACH ROW WHEN (NEW.verify_error <> '') EXECUTE FUNCTION w3b_block_verify_error()`); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pg.Exec(`DROP TRIGGER IF EXISTS w3b_block_verify_error_trg ON recon_sources`)
			_, _ = pg.Exec(`DROP FUNCTION IF EXISTS w3b_block_verify_error()`)
		})
		var buf bytes.Buffer
		log.SetOutput(&buf)
		defer log.SetOutput(os.Stderr)
		rec := httptest.NewRecorder()
		s.reconVerifyHandler(rec, w3bVerifyRequest())
		logged := buf.String()
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":false`) {
			t.Fatalf("HTTP 语义不得被 DB 落库错误破坏: %d %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(logged, "[recon] 验证失败态落库失败") || !strings.Contains(logged, "w3b 强制验证态写失败") {
			t.Fatalf("MarkReconSourceVerified 错误未显式记日志: %s", logged)
		}
	})
}

// TestW3BNetguardDenialUTF8ReasonAudit 钉住 append-only deny 审计：
// 中文长拒绝 reason 超过 300B、且第 300 字节落在字符中间时，审计行必须落链，
// reason 必须是合法 UTF-8 且保留 300B 上界。
func TestW3BNetguardDenialUTF8ReasonAudit(t *testing.T) {
	s, pg, _, _ := w3bServer(t)
	policy := netguard.AgentEgress.Name
	target := "169.254.169.254-w3b-utf8"
	longReason := "[" + policy + "] 拒绝连接 " + target + "（" + strings.Repeat("说明", 100) + "）"
	if len(longReason) <= 300 || utf8.RuneStart(longReason[300]) {
		t.Fatalf("断言前提不成立：len=%d, byte300 是 rune 起点", len(longReason))
	}
	s.auditNetguardDenial(policy, target, errors.New(longReason))

	var reason, payload string
	err := pg.QueryRow(`SELECT reason, payload FROM audit_events
		WHERE actor='netguard' AND action='deny' ORDER BY seq DESC LIMIT 1`).Scan(&reason, &payload)
	if err != nil {
		t.Fatalf("append-only deny 审计丢失（PG 22021）: %v", err)
	}
	if !strings.Contains(payload, target) {
		t.Fatalf("审计行非本用例产生: %s", payload)
	}
	if !utf8.ValidString(reason) {
		t.Fatalf("deny reason 不是合法 UTF-8（len=%d）", len(reason))
	}
	if len(reason) > 300 || len(reason) == 0 {
		t.Fatalf("deny reason 突破 300B 上界: %d", len(reason))
	}
	if !strings.HasPrefix(longReason, strings.TrimSuffix(reason, "…")) {
		t.Fatalf("deny reason 应保留原拒绝前缀: %q", reason)
	}
}

// TestW3BSoDSuggestionAdoptedBranch 钉住 POST /api/sod/category-suggestions/{id}/decide
// 的 adopted 分支：占位符跳号 $1/$3 缺 $2 会让其恒 500（PG 42P18）。
func TestW3BSoDSuggestionAdoptedBranch(t *testing.T) {
	_, pg, h, tok := w3bServer(t)
	name := fmt.Sprintf("w3b-adopt-http-%d", time.Now().UnixNano())
	pattern := `^grep w3b-[a-z]+ /app/data$`
	if err := pg.CreateSodCategorySuggestion(name, "custom", pattern, "ask", "W3B 采纳断言", nil); err != nil {
		t.Fatal(err)
	}
	sugs, err := pg.ListSodCategorySuggestions("pending", 200)
	if err != nil {
		t.Fatal(err)
	}
	var sugID int64
	for _, s := range sugs {
		if s.Name == name {
			sugID = s.ID
			break
		}
	}
	if sugID == 0 {
		t.Fatal("找不到刚创建的建议")
	}
	code, body := p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/sod/category-suggestions/%d/decide", sugID),
		map[string]any{"decision": "adopted", "operator": p12ForgedActor})
	if code != http.StatusOK || !strings.Contains(body, `"adopted":true`) {
		t.Fatalf("adopted 分支失败（占位符跳号 PG 42P18）: %d %s", code, body)
	}
	var status, decidedBy string
	if err := pg.QueryRow(`SELECT status, decided_by FROM sod_category_suggestions WHERE id=$1`, sugID).Scan(&status, &decidedBy); err != nil {
		t.Fatal(err)
	}
	if status != "adopted" || decidedBy != "ARTEX" {
		t.Fatalf("建议状态/权威归因失配: status=%q decided_by=%q", status, decidedBy)
	}
	var catID int64
	if err := pg.QueryRow(`SELECT id FROM sod_categories WHERE name=$1 AND suggestion_id=$2`, name, sugID).Scan(&catID); err != nil {
		t.Fatalf("采纳未落成种类行: %v", err)
	}
	code, body = p12Do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/sod/category-suggestions/%d/decide", sugID),
		map[string]any{"decision": "adopted", "operator": p12ForgedActor})
	if code != http.StatusConflict {
		t.Fatalf("重复采纳应返回 409: %d %s", code, body)
	}
}
