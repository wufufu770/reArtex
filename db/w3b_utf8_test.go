package db

// W1c 范围外发现（S3-22A 1/2、V4 P2-10/P2-11 邻域）定点回归：
//   - verify_error 500B 字节截断劈碎 UTF-8 → PG 22021 使验证门 fail-open；
//   - AdoptSodCategorySuggestion 的 SQL 占位符跳号 $1/$3 缺 $2 → PG 42P18
//     令 sodSuggestionDecide 的 adopted 分支恒 500。
//
// 两条用例都跑真 PostgreSQL（隔离派生库），先红后绿钉住失败面。

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// w3bOpen 打开隔离测试库；无 DB 配置时跳过（与包内其它用例同口径）。
func w3bOpen(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// TestW3BMarkReconSourceVerifiedUTF8Boundary 钉住验证门 fail-closed：
// 中文长错误 >500B 且第 500 字节落在多字节字符中间时，落库不得报 PG 22021，
// verified_at 必须清空、usable 名单必须收回该源，verify_error 必须是合法 UTF-8
// 且不超过 500 字节上界。
func TestW3BMarkReconSourceVerifiedUTF8Boundary(t *testing.T) {
	d := w3bOpen(t)
	if err := d.EnsureReconSchema(); err != nil {
		t.Fatal(err)
	}
	const name = "fofa"
	// 先建行并置验证成功，再补 enabled/凭据密文，建立「可用源」前置态。
	if err := d.MarkReconSourceVerified(name, ""); err != nil {
		t.Fatalf("前置验证成功失败: %v", err)
	}
	if _, err := d.Exec(`UPDATE recon_sources SET enabled=true, credential_cipher='w3b-dummy-cipher' WHERE name=$1`, name); err != nil {
		t.Fatal(err)
	}
	usable, err := d.ListUsableReconSources()
	if err != nil || len(usable) != 1 || usable[0] != name {
		t.Fatalf("前置 usable 应含 %s: %v, %v", name, usable, err)
	}

	longErr := strings.Repeat("测", 300) // 900B；500 % 3 = 2 ⇒ s[:500] 劈碎第 167 个汉字
	if len(longErr) <= 500 || utf8.RuneStart(longErr[500]) {
		t.Fatalf("断言前提不成立：longErr len=%d, byte500 是 rune 起点", len(longErr))
	}
	if err := d.MarkReconSourceVerified(name, longErr); err != nil {
		t.Fatalf("中文长错误落库失败（验证门 fail-open）: %v", err)
	}

	row, err := d.GetReconSource(name)
	if err != nil || row == nil {
		t.Fatalf("读源态失败: %v, %+v", err, row)
	}
	if row.VerifiedAt != nil {
		t.Fatal("验证失败后 verified_at 必须清空")
	}
	if !utf8.ValidString(row.VerifyErr) {
		t.Fatalf("verify_error 不是合法 UTF-8（len=%d）", len(row.VerifyErr))
	}
	if len(row.VerifyErr) > 500 || row.VerifyErr == "" {
		t.Fatalf("verify_error 长度越界: %d", len(row.VerifyErr))
	}
	if !strings.HasPrefix(longErr, row.VerifyErr) {
		t.Fatal("verify_error 必须是原错误的前缀截断")
	}
	usable, err = d.ListUsableReconSources()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range usable {
		if u == name {
			t.Fatalf("验证失败源 %s 仍列为可用（fail-open）: %v", name, usable)
		}
	}
}

// TestW3BAdoptSodCategorySuggestion 钉住原子采纳链路的 SQL 占位符：
// $1/$3 缺 $2 会因 PG 42P18 失败，导致 HTTP adopted 分支恒 500。
func TestW3BAdoptSodCategorySuggestion(t *testing.T) {
	d := w3bOpen(t)
	if err := d.EnsureSoDSchema(); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("w3b-adopt-db-%d", time.Now().UnixNano())
	pattern := `^grep w3b-[a-z]+ /app/data$`
	if err := d.CreateSodCategorySuggestion(name, "custom", pattern, "ask", "W3B 采纳断言", nil); err != nil {
		t.Fatal(err)
	}
	sugs, err := d.ListSodCategorySuggestions("pending", 200)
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
	cat := sodpolicy.SodCategory{
		Name: name, Kind: "custom", Pattern: pattern, Action: "ask",
		Fallback: sodpolicy.CategoryFallbackAsk, Enabled: true, Priority: 40,
		Reason: "W3B 采纳", CreatedBy: "operator", SuggestionID: sugID,
	}
	row, err := d.AdoptSodCategorySuggestion(sugID, cat, "operator")
	if err != nil {
		t.Fatalf("原子采纳失败（占位符跳号）: %v", err)
	}
	if row.Name != name || row.SuggestionID != sugID {
		t.Fatalf("采纳返回种类失配: %+v", row)
	}
	var status, decidedBy string
	if err := d.QueryRow(`SELECT status, decided_by FROM sod_category_suggestions WHERE id=$1`, sugID).Scan(&status, &decidedBy); err != nil {
		t.Fatal(err)
	}
	if status != "adopted" || decidedBy != "operator" {
		t.Fatalf("建议状态/归因失配: status=%q decided_by=%q", status, decidedBy)
	}
	if _, err := d.AdoptSodCategorySuggestion(sugID, cat, "operator"); !errors.Is(err, ErrSodSuggestionNotPending) {
		t.Fatalf("重复采纳应返回 ErrSodSuggestionNotPending: %v", err)
	}
}
