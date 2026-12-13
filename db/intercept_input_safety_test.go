package db

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// sd3Truncated 造「按字节截断后的载荷预览」：714 字节的载荷在 512 处被切断，
// 截断点落在字符串值中间 ⇒ json.Valid 为 false。这正是合并闸此前喂给审批层、
// 也是 RedactPreview 对任何长载荷必然产生的形态（internal/sod/redact.go 的
// truncateUTF8 只保证不切半个 UTF-8 字符，不保证 JSON 合法）。
func sd3Truncated() (full, cut string) {
	full = `{"command":"` + strings.Repeat("A", 700) + `"}`
	return full, full[:512]
}

// jsonSafeInput 三档口径：空 ⇒ {}；合法 JSON ⇒ 原样；非法 ⇒ 只落摘要。
func TestJsonSafeInput(t *testing.T) {
	t.Run("空载荷落 {}", func(t *testing.T) {
		for _, in := range [][]byte{nil, {}} {
			if got := string(jsonSafeInput(in)); got != "{}" {
				t.Fatalf("空载荷应落 {}，得到 %s", got)
			}
		}
	})

	t.Run("合法 JSON 原样", func(t *testing.T) {
		in := []byte(`{"command":"ls -la","limit":1}`)
		if got := string(jsonSafeInput(in)); got != string(in) {
			t.Fatalf("合法 JSON 被改写了：%s", got)
		}
	})

	t.Run("非法 JSON 只落摘要", func(t *testing.T) {
		full, cut := sd3Truncated()
		if len(full) <= 512 || json.Valid([]byte(cut)) {
			t.Fatalf("用例前提不成立：full=%d jsonValid=%v", len(full), json.Valid([]byte(cut)))
		}
		got := jsonSafeInput([]byte(cut))
		if !json.Valid(got) {
			t.Fatalf("摘要信封本身不是合法 JSON：%s", got)
		}
		text := string(got)
		// 绝不落原文片段：既不能出现载荷正文，也不能出现字段名。
		if strings.Contains(text, strings.Repeat("A", 16)) || strings.Contains(text, "command") {
			t.Fatalf("摘要信封泄露了原文片段：%s", text)
		}
		var env struct {
			InvalidJSON bool   `json:"_invalid_json"`
			SHA256      string `json:"_sha256"`
			Len         int    `json:"_len"`
		}
		if err := json.Unmarshal(got, &env); err != nil {
			t.Fatalf("解析摘要信封失败：%v（%s）", err, text)
		}
		sum := sha256.Sum256([]byte(cut))
		if !env.InvalidJSON || env.SHA256 != hex.EncodeToString(sum[:]) || env.Len != len(cut) {
			t.Fatalf("摘要信封字段不对：%+v（期望 len=%d）", env, len(cut))
		}
	})

	t.Run("非法 UTF-8 只落摘要", func(t *testing.T) {
		// 语法合法但 UTF-8 残缺（「中」的最后一个续字节被切掉）——json.Valid 只看
		// 语法，PostgreSQL 的 text 协议却会拒（SQLSTATE 22021），同样属于「写不进」。
		in := []byte("\"\xe4\xb8\"")
		if !json.Valid(in) || utf8.Valid(in) {
			t.Fatalf("用例前提不成立：jsonValid=%v utf8Valid=%v", json.Valid(in), utf8.Valid(in))
		}
		got := jsonSafeInput(in)
		var env struct {
			InvalidJSON bool `json:"_invalid_json"`
		}
		if err := json.Unmarshal(got, &env); err != nil || !env.InvalidJSON {
			t.Fatalf("非法 UTF-8 应落摘要信封，得到 %s（%v）", got, err)
		}
	})

	t.Run("输出永远是合法 JSON", func(t *testing.T) {
		for _, in := range [][]byte{
			nil, []byte("{"), []byte("abc"), []byte(`{"a":1}`),
			{0xff, 0xfe}, []byte(`[]`), []byte("null"), []byte("  "),
			[]byte(strings.Repeat("A", 700)),
		} {
			if got := jsonSafeInput(in); !json.Valid(got) {
				t.Fatalf("%q → 非合法 JSON：%s", in, got)
			}
		}
	})
}

// 真库验收：同一段截断字节，旧形态直塞 JSONB 列会硬失败（HandleAsk 随即静默
// return false ⇒ 合并闸按未批准 ⇒ 秒拒）；新入口落出 pending 行。
func TestInterceptInputSafetyPG(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	const taskID = "sd3-input-safety"
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_pending WHERE task_id=$1`, taskID) })

	full, cut := sd3Truncated()
	if len(full) <= 512 || json.Valid([]byte(cut)) {
		t.Fatalf("用例前提不成立：full=%d jsonValid=%v", len(full), json.Valid([]byte(cut)))
	}
	rowCount := func(t *testing.T) int {
		t.Helper()
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM intercept_pending WHERE task_id=$1`, taskID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sum := sha256.Sum256([]byte(cut))
	wantDigest := hex.EncodeToString(sum[:])

	t.Run("修复前直塞同一段字节会失败（秒拒根因）", func(t *testing.T) {
		_, err := d.Exec(`INSERT INTO intercept_pending(task_id, tool_name, tool_input, reason)
VALUES ($1, 'Bash', $2, '旧形态复现')`, taskID, cut)
		if err == nil {
			t.Fatal("旧形态（raw 直塞 JSONB）竟然写成功了——复现前提失效")
		}
		if !strings.Contains(err.Error(), "invalid input syntax for type json") {
			t.Fatalf("失败原因不是非法 JSON：%v", err)
		}
		if n := rowCount(t); n != 0 {
			t.Fatalf("失败的插入留下了 %d 行", n)
		}
	})

	t.Run("CreateInterceptPending 长载荷落出 pending 行", func(t *testing.T) {
		id, err := d.CreateInterceptPending(0, 0, taskID, "worker", "Bash", []byte(cut), "长载荷请求人工放行", nil)
		if err != nil {
			t.Fatalf("写库失败（修复后不应再失败）：%v", err)
		}
		var status, input string
		if err := d.QueryRow(`SELECT status, tool_input::text FROM intercept_pending WHERE id=$1`, id).Scan(&status, &input); err != nil {
			t.Fatal(err)
		}
		if status != "pending" {
			t.Fatalf("状态应为 pending，得到 %q", status)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(input), &env); err != nil {
			t.Fatalf("库里的 tool_input 不是合法 JSON：%v（%s）", err, input)
		}
		if env["_invalid_json"] != true || env["_sha256"] != wantDigest {
			t.Fatalf("库里的载荷不是摘要信封：%s", input)
		}
		if got, ok := env["_len"].(float64); !ok || int(got) != len(cut) {
			t.Fatalf("_len 应为 %d：%s", len(cut), input)
		}
		if strings.Contains(input, strings.Repeat("A", 16)) {
			t.Fatalf("库里落了原文片段：%s", input)
		}
	})

	t.Run("CreateDecidedIntercept 同样覆盖", func(t *testing.T) {
		id, err := d.CreateDecidedIntercept(0, 0, taskID, "worker", "Bash", []byte(cut), "allowed", "到点放行（timeout_action=allow）", nil)
		if err != nil {
			t.Fatalf("已决记录写库失败：%v", err)
		}
		var status, input string
		if err := d.QueryRow(`SELECT status, tool_input::text FROM intercept_pending WHERE id=$1`, id).Scan(&status, &input); err != nil {
			t.Fatal(err)
		}
		if status != "allowed" {
			t.Fatalf("状态应为 allowed，得到 %q", status)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(input), &env); err != nil || env["_sha256"] != wantDigest {
			t.Fatalf("已决记录的载荷不是摘要信封：%s（%v）", input, err)
		}
	})

	t.Run("合法 JSON 原样入库", func(t *testing.T) {
		in := `{"command":"curl -s https://example.test/","note":"` + strings.Repeat("B", 600) + `"}`
		if !json.Valid([]byte(in)) {
			t.Fatal("用例前提不成立")
		}
		id, err := d.CreateInterceptPending(0, 0, taskID, "worker", "Bash", []byte(in), "合法长载荷", nil)
		if err != nil {
			t.Fatalf("合法 JSON 写库失败：%v", err)
		}
		var stored string
		if err := d.QueryRow(`SELECT tool_input::text FROM intercept_pending WHERE id=$1`, id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		var a, b any
		if json.Unmarshal([]byte(in), &a) != nil || json.Unmarshal([]byte(stored), &b) != nil {
			t.Fatalf("解析失败：%s", stored)
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("合法 JSON 被改写：%s", stored)
		}
		if strings.Contains(stored, "_invalid_json") {
			t.Fatalf("合法 JSON 被误判成非法：%s", stored)
		}
	})

	t.Run("既有行不被改写（allow 结案的等待行载荷原样）", func(t *testing.T) {
		original := `{"command":"id","risk":"low"}`
		id, err := d.CreateInterceptPending(0, 0, taskID, "worker", "Bash", []byte(original), "等待中", nil)
		if err != nil {
			t.Fatal(err)
		}
		before := rowCount(t)
		if ok, err := d.ResolveIntercept(id, "timeout", "allow", "到点放行（timeout_action=allow）"); err != nil || !ok {
			t.Fatalf("allow 结案失败：ok=%v err=%v", ok, err)
		}
		got, err := d.GetInterceptPending(id)
		if err != nil || got == nil {
			t.Fatalf("读回失败：%v", err)
		}
		if got.Status != "timeout" {
			t.Fatalf("状态应为 timeout，得到 %q", got.Status)
		}
		var a, b any
		_ = json.Unmarshal([]byte(original), &a)
		if err := json.Unmarshal(got.ToolInput, &b); err != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("结案改写了载荷：%s（%v）", got.ToolInput, err)
		}
		if after := rowCount(t); after != before {
			t.Fatalf("结案凭空增删了行：before=%d after=%d", before, after)
		}
	})
}
