package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func renderFixture() []*db.DBFinding {
	return []*db.DBFinding{
		{ID: 1, VulnClass: "idor", Name: "订单越权可读", Severity: "high", Status: "confirmed",
			Summary: "A 号会话可读 B 号订单", Evidence: "GET /api/order/456\n200 OK 含他人数据",
			TaskDescription: "订单系统核查", AssetIDs: []int64{7}},
		{ID: 2, VulnClass: "info_disclosure", Name: "", Severity: "info", Status: "pending",
			Summary: "报错栈回显", Evidence: "stack trace shows /app/internal/..."},
	}
}

func TestFindingDimensionExport(t *testing.T) {
	f := &db.DBFinding{ID: 9, VulnClass: "sqli", Name: "注入", Severity: "critical", Status: "pending",
		ImpactLevel: 4, EvidenceLevel: 2, Summary: "说明", Evidence: "只有说明"}
	if label := findingDimensionLabel(f); label != "影响 L4；证据 L2（证据不足）" {
		t.Fatalf("label=%q", label)
	}
	md := SingleFindingMarkdown(f, time.Unix(0, 0).UTC())
	if !strings.Contains(md, "证据不足") {
		t.Fatal(md)
	}
	csvText := string(FindingsCSV([]*db.DBFinding{f}))
	if !strings.Contains(csvText, "影响层级") || !strings.Contains(csvText, ",4,2,是") {
		t.Fatal(csvText)
	}
	body, err := FindingsSARIF([]*db.DBFinding{f}, time.Unix(0, 0).UTC())
	if err != nil || !strings.Contains(string(body), `"evidence_insufficient":true`) {
		t.Fatalf("sarif=%s err=%v", body, err)
	}
	if !strings.Contains(string(FindingsTXT([]*db.DBFinding{f}, time.Unix(0, 0).UTC())), "证据不足") {
		t.Fatal("txt 未透传")
	}
	if !strings.Contains(string(FindingsHTML([]*db.DBFinding{f}, time.Unix(0, 0).UTC())), "证据不足") {
		t.Fatal("html 未透传")
	}
}

func TestFindingsTXTSections(t *testing.T) {
	out := FindingsTXT(renderFixture(), time.Unix(0, 0).UTC())
	s := string(out)
	for _, want := range []string{"[1] 订单越权可读", "严重等级：高", "处置状态：已确认", "任务：订单系统核查", "GET /api/order/456", "[2] info_disclosure"} {
		if !strings.Contains(s, want) {
			t.Fatalf("TXT 缺少 %q", want)
		}
	}
}

func TestFindingsSARIFShape(t *testing.T) {
	body, err := FindingsSARIF(renderFixture(), time.Unix(0, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version string `json:"version"`
		Runs    []struct {
			Tool struct {
				Driver struct {
					Name  string `json:"name"`
					Rules []any  `json:"rules"`
				} `json:"driver"`
			} `json:"tool"`
			Results []struct {
				RuleId string `json:"ruleId"`
				Level  string `json:"level"`
			} `json:"results"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("SARIF 不是合法 JSON: %v", err)
	}
	if doc.Version != "2.1.0" || len(doc.Runs) != 1 {
		t.Fatalf("SARIF 版本/runs 形态不对: %s", body[:120])
	}
	driver := doc.Runs[0].Tool.Driver
	if driver.Name != "reArtex" || len(driver.Rules) != 2 {
		t.Fatalf("driver/rules 形态不对: %d rules", len(driver.Rules))
	}
	results := doc.Runs[0].Results
	if len(results) != 2 {
		t.Fatalf("应有 2 条 result: %d", len(results))
	}
	// severity 映射：high→error，info→note。
	if results[0].Level != "error" || results[1].Level != "note" {
		t.Fatalf("level 映射不对: %s %s", results[0].Level, results[1].Level)
	}
}

func TestFindingsHTMLEscapeAndShape(t *testing.T) {
	fs := renderFixture()
	fs[0].Evidence = `<script>alert("x&y")</script>`
	out := FindingsHTML(fs, time.Unix(0, 0).UTC())
	s := string(out)
	if strings.Contains(s, "<script>alert") {
		t.Fatal("HTML 证据必须转义（不得出现可执行 script 注入）")
	}
	for _, want := range []string{"&lt;script&gt;", "订单越权可读", "sev-high", "生成时间"} {
		if !strings.Contains(s, want) {
			t.Fatalf("HTML 缺少 %q", want)
		}
	}
}

// TestFindingsSARIFRulesDeterministic 锁定 SARIF rules 数组的字节顺序：
// 多个不同 vulnclass 连续两次调用必须字节相等（map 迭代随机回归）。
func TestFindingsSARIFRulesDeterministic(t *testing.T) {
	fs := []*db.DBFinding{
		{ID: 11, VulnClass: "sqli", Severity: "critical"},
		{ID: 12, VulnClass: "idor", Severity: "high"},
		{ID: 13, VulnClass: "xss", Severity: "medium"},
		{ID: 14, VulnClass: "sqli", Severity: "low"},
	}
	first, err := FindingsSARIF(fs, time.Unix(0, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		got, err := FindingsSARIF(fs, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, got) {
			t.Fatalf("第 %d 次 SARIF 输出字节不等:\n%s\nvs\n%s", i, first, got)
		}
	}
	// 规则表应按 ruleID 字典序稳定排列（与输入行序无关）。
	rulesPos := bytes.Index(first, []byte(`"rules":[`))
	if rulesPos < 0 {
		t.Fatal("SARIF 缺少 rules")
	}
	tail := first[rulesPos:]
	end := strings.Index(string(tail), `],"results"`)
	if end < 0 {
		end = len(tail)
	}
	section := string(tail[:end])
	idx := make(map[string]int, 3)
	for _, id := range []string{"idor", "sqli", "xss"} {
		pos := strings.Index(section, `"id":"`+id+`"`)
		if pos < 0 {
			t.Fatalf("SARIF 缺少规则 %s", id)
		}
		idx[id] = pos
	}
	if !(idx["idor"] < idx["sqli"] && idx["sqli"] < idx["xss"]) {
		t.Fatalf("rules 非字典序: %s", section)
	}
}

// TestFindingsExportTimeDeterministic 验证导出时间只由 findings 最大 CreatedAt 派生，
// 忽略外部墙钟；同批 findings 的 Markdown/TXT/SARIF/HTML/CSV 字节可复现。
func TestFindingsExportTimeDeterministic(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	fs := []*db.DBFinding{
		{ID: 2, VulnClass: "idor", Severity: "high", CreatedAt: at.Add(-time.Hour)},
		{ID: 1, VulnClass: "sqli", Severity: "critical", CreatedAt: at},
	}
	if got := ExportGeneratedAt(fs); !got.Equal(at) {
		t.Fatalf("ExportGeneratedAt=%v want=%v", got, at)
	}
	if got := ExportGeneratedAt(nil); !got.IsZero() {
		t.Fatalf("空集合应返回零值，实际 %v", got)
	}
	wall := time.Now().Add(48 * time.Hour)
	if string(FindingsTXT(fs, at)) != string(FindingsTXT(fs, wall)) {
		t.Fatal("TXT 受外部时间影响")
	}
	if FindingsMarkdown(fs, at) != FindingsMarkdown(fs, wall) {
		t.Fatal("Markdown 受外部时间影响")
	}
	if SingleFindingMarkdown(fs[0], at) != SingleFindingMarkdown(fs[0], wall) {
		t.Fatal("单条 Markdown 受外部时间影响")
	}
	if string(FindingsHTML(fs, at)) != string(FindingsHTML(fs, wall)) {
		t.Fatal("HTML 受外部时间影响")
	}
	if string(FindingsCSV(fs)) != string(FindingsCSV(fs)) {
		t.Fatal("CSV 不稳定")
	}
	a, err := FindingsSARIF(fs, at)
	if err != nil {
		t.Fatal(err)
	}
	b, err := FindingsSARIF(fs, wall)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("SARIF 受外部时间影响")
	}
	if !strings.Contains(FindingsMarkdown(fs, wall), at.Format("2006-01-02 15:04:05")) {
		t.Fatal("生成时间应等于 findings 最大 CreatedAt")
	}
}

// TestSortFindingsForExportTiebreaker 锁定同严重等级、同 created_at 行序的唯一兜底键。
func TestSortFindingsForExportTiebreaker(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	fs := []*db.DBFinding{
		{ID: 7, Severity: "high", CreatedAt: at},
		{ID: 3, Severity: "high", CreatedAt: at},
		{ID: 9, Severity: "high", CreatedAt: at},
	}
	sortFindingsForExport(fs)
	for i, want := range []int64{9, 7, 3} {
		if fs[i].ID != want {
			t.Fatalf("平手行序不稳定: 第 %d 项 ID=%d want=%d", i, fs[i].ID, want)
		}
	}
}
