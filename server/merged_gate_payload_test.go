package server

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// 合并闸交给审批层的载荷必须**永远是合法 JSON**：审批层把它直接写进
// intercept_pending.tool_input（JSONB），非法 JSON 的插入会硬失败，HandleAsk
// 静默按未批准返回 ⇒ 长载荷的每次 ask 都变成瞬时拒绝（「秒拒」）。
//
// 注意载荷填料的形状：连续 32 位以上的字母数字会被 RedactPreview 的规则 ⑤
// 整段替换成 «redacted»，预览反而变短变合法 —— 那不是本用例要复现的形态，
// 所以长字段用带分隔符的文本（「run --flag value 」）撑字节。
func TestMergedGateAskPayloadIsValidJSON(t *testing.T) {
	const secret = "sk-live-abcdefghijklmnop"
	const beyondLimit = "MARKER_BEYOND_LIMIT"
	cases := []struct {
		desc       string
		payload    string
		wantRaw    bool // 预览本身就是合法 JSON ⇒ 原样透传
		wantEmpty  bool // 预览为空 ⇒ {}
		wantRedact bool
		wantTrunc  bool
	}{
		{
			desc:      "超过 512 字节且截断点落在字符串中间",
			payload:   `{"command":"` + strings.Repeat("run --flag value ", 60) + `"}`,
			wantTrunc: true,
		},
		{
			desc: "截断点落在长字段里且秘密在前半段",
			payload: `{"command":"curl -H 'Authorization: Bearer ` + secret + `' https://example.test/api","note":"` +
				strings.Repeat("note-", 200) + beyondLimit + `"}`,
			wantRedact: true,
			wantTrunc:  true,
		},
		{
			desc:      "UTF-8 多字节字符被字节上限切开",
			payload:   `{"cmd":"` + strings.Repeat("中文测试", 200) + `"}`,
			wantTrunc: true,
		},
		{
			desc:      "空载荷（没有预览）",
			payload:   "",
			wantEmpty: true,
		},
		{
			desc:    "本身是合法 JSON 的短载荷",
			payload: `{"command":"id","limit":1}`,
			wantRaw: true,
		},
	}
	for _, c := range cases {
		t.Run(c.desc, func(t *testing.T) {
			preview := sod.RedactPreview([]byte(c.payload), sodpolicy.PayloadPreviewMaxBytes)
			got := mergedGateAskPayload(preview)
			if !json.Valid(got) {
				t.Fatalf("审批载荷不是合法 JSON：%s", got)
			}
			if !utf8.Valid(got) {
				t.Fatalf("审批载荷不是合法 UTF-8：%q", got)
			}
			if len(preview) > sodpolicy.PayloadPreviewMaxBytes {
				t.Fatalf("预览超过上限：%d", len(preview))
			}
			// 信封里只有脱敏后的预览：越过上限的原文与秘密原文都不得出现。
			if strings.Contains(string(got), beyondLimit) {
				t.Fatalf("信封里出现了越过上限的原文：%s", got)
			}
			if strings.Contains(string(got), secret) {
				t.Fatalf("信封里出现了未脱敏的秘密：%s", got)
			}
			if c.wantRedact && !strings.Contains(string(got), "«redacted»") {
				t.Fatalf("脱敏占位没有出现在载荷里：%s", got)
			}
			if c.wantEmpty {
				if string(got) != "{}" {
					t.Fatalf("空预览应落 {}，得到 %s", got)
				}
				return
			}
			if c.wantRaw {
				if string(got) != preview {
					t.Fatalf("合法 JSON 预览应原样透传，得到 %s", got)
				}
				return
			}
			if len(preview) == 0 {
				t.Fatalf("用例前提不成立：预览为空（%s）", c.desc)
			}
			var env struct {
				Preview      string `json:"_preview"`
				PreviewLen   int    `json:"_preview_len"`
				PreviewLimit int    `json:"_preview_limit"`
				Truncated    bool   `json:"_truncated"`
				Redacted     bool   `json:"_redacted"`
				Source       string `json:"_source"`
			}
			if err := json.Unmarshal(got, &env); err != nil {
				t.Fatalf("信封解析失败：%v（%s）", err, got)
			}
			if env.Preview != preview || env.PreviewLen != len(preview) {
				t.Fatalf("信封没有如实携带预览：%+v（%s）", env, got)
			}
			if env.PreviewLimit != sodpolicy.PayloadPreviewMaxBytes || !env.Redacted || env.Source != "merged_gate" {
				t.Fatalf("信封元信息不对：%+v", env)
			}
			if env.Truncated != c.wantTrunc {
				t.Fatalf("_truncated 应为 %v：%+v", c.wantTrunc, env)
			}
		})
	}
}

// 接线钉住：合并闸不得再把截断后的预览裸转字节交给审批层（卡面静态验收）。
func TestMergedGateAskPayloadWiring(t *testing.T) {
	raw, err := os.ReadFile("merged_gate_wiring.go")
	if err != nil {
		t.Fatalf("读 merged_gate_wiring.go 失败：%v", err)
	}
	src := string(raw)
	if strings.Contains(src, "[]byte(req.PayloadPreview)") {
		t.Fatal("合并闸仍把预览裸转字节交给 HandleAsk（非法 JSON 会写库失败 ⇒ 秒拒）")
	}
	if !strings.Contains(src, "mergedGateAskPayload(req.PayloadPreview)") {
		t.Fatal("合并闸的 HandleAsk 调用没有走 mergedGateAskPayload 规整")
	}
}

// 真库验收（两层一起）：>512 字节的载荷经「合并闸信封 → 入库兜底」后，审批表
// 真的落出一行 status='pending'（修复前同一段字节在写库处失败，表现为秒拒）。
func TestMergedGateAskPayloadLandsPendingRow(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("no test database configured")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })

	const scope = "sd3-merged-gate-payload"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, scope) })

	filler := strings.Repeat("run --flag value ", 60)
	payload := `{"command":"` + filler + `","note":"` + strings.Repeat("note-", 120) + `"}`
	preview := sod.RedactPreview([]byte(payload), sodpolicy.PayloadPreviewMaxBytes)
	if len(payload) <= sodpolicy.PayloadPreviewMaxBytes || json.Valid([]byte(preview)) {
		t.Fatalf("用例前提不成立：payload=%d previewValid=%v", len(payload), json.Valid([]byte(preview)))
	}
	envelope := mergedGateAskPayload(preview)
	id, err := d.CreateInterceptPending(0, 0, scope, "worker", "Bash", envelope, "合并闸升级：请求人工放行本次调用", nil)
	if err != nil {
		t.Fatalf("审批入库失败（秒拒根因回归）：%v", err)
	}
	var status, stored string
	if err := d.QueryRow(`SELECT status, tool_input::text FROM intercept_pending WHERE id=$1`, id).Scan(&status, &stored); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("应落出 pending 行，得到 %q", status)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(stored), &env); err != nil {
		t.Fatalf("解析库里的载荷失败：%v（%s）", err, stored)
	}
	if _, ok := env["_preview"]; !ok || env["_truncated"] != true || env["_source"] != "merged_gate" {
		t.Fatalf("库里的载荷不是合并闸信封：%s", stored)
	}
	// 越过上限的尾巴（note- 串的后半）不得出现在库里。
	if strings.Contains(stored, strings.Repeat("note-", 120)) {
		t.Fatalf("库里出现了越过上限的原文：%s", stored)
	}
}
