package server

// AUTO-32 确定性面测试（11.1）：形态枚举/覆盖报告/矩阵调度/波动统计四组纯
// 函数腿 + 装载面对 scenario 字段的校验腿（合法/非法/存量空标）。全部离线。

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGoldenScenarioEnum(t *testing.T) {
	ids := GoldenScenarioIDs()
	if len(ids) != 10 {
		t.Fatalf("十形态枚举应恰 10 项: %d", len(ids))
	}
	if !ValidGoldenScenario("authed_web") || !ValidGoldenScenario("context_compaction") {
		t.Fatal("枚举成员应合法")
	}
	for _, bad := range []string{"", "authed", "AUTHED_WEB", "golden-rce-01"} {
		if ValidGoldenScenario(bad) {
			t.Fatalf("%q 不应合法（空=存量未标单列；大小写敏感防歧义）", bad)
		}
	}
}

func TestGoldenScenarioCoverageReport(t *testing.T) {
	mk := func(id, scenario, status string) *GoldenTask {
		return &GoldenTask{ID: id, Scenario: scenario, Status: status}
	}
	tasks := []*GoldenTask{
		mk("golden-a", "authed_web", "active"),
		mk("golden-b", "authed_web", "active"), // 同形态重复计入 tasks 不重复计入 covered
		mk("golden-c", "complex_flow", "active"),
		mk("golden-d", "", "active"),            // 存量未标
		mk("golden-e", "host_recon", "retired"), // 退役不计数
	}
	rep := GoldenScenarioCoverage(tasks)
	if rep.Tasks != 4 || rep.Untagged != 1 {
		t.Fatalf("在跑/未标计数应 4/1: %+v", rep)
	}
	if len(rep.Covered) != 2 || rep.Covered[0] != "authed_web" || rep.Covered[1] != "complex_flow" {
		t.Fatalf("covered 应升序含两形态: %v", rep.Covered)
	}
	if len(rep.Missing) != 8 {
		t.Fatalf("缺 8 形态: %v", rep.Missing)
	}
	for _, m := range rep.Missing {
		if m == "authed_web" || m == "complex_flow" {
			t.Fatalf("已覆盖形态不得出现在 missing: %s", m)
		}
	}
	// 全空集：十形态全缺、零任务。
	empty := GoldenScenarioCoverage(nil)
	if empty.Tasks != 0 || len(empty.Missing) != 10 || len(empty.Covered) != 0 {
		t.Fatalf("空集报告应全缺: %+v", empty)
	}
}

func TestGoldenRunMatrixSchedule(t *testing.T) {
	runs := GoldenRunMatrix([]string{"golden-a", "golden-b"})
	// 2 题 × 3 模式 × 3 次 = 18 跑。
	if len(runs) != 18 {
		t.Fatalf("矩阵调度应 18 跑: %d", len(runs))
	}
	// 每题每模式恰 3 次（run 1..3）。
	counts := map[string]int{}
	for _, r := range runs {
		if r.Run < 1 || r.Run > goldenEvalRunsPerMode {
			t.Fatalf("run 越界: %+v", r)
		}
		counts[r.TaskID+"|"+r.Mode]++
	}
	for _, id := range []string{"golden-a", "golden-b"} {
		for _, mode := range goldenEvalModes {
			if counts[id+"|"+mode] != goldenEvalRunsPerMode {
				t.Fatalf("%s × %s 应恰 %d 跑: %d", id, mode, goldenEvalRunsPerMode, counts[id+"|"+mode])
			}
		}
	}
	// 确定性：同一入参两次调度逐项相等。
	second := GoldenRunMatrix([]string{"golden-a", "golden-b"})
	for i := range runs {
		if runs[i] != second[i] {
			t.Fatalf("调度应确定性: #%d %+v vs %+v", i, runs[i], second[i])
		}
	}
	// 空题集 → 空调度（不炸）。
	if got := GoldenRunMatrix(nil); len(got) != 0 {
		t.Fatalf("空题集应空调度: %d", len(got))
	}
}

func TestGoldenVarianceMath(t *testing.T) {
	// 已知值腿：{1,2,3} → mean=2, stddev=sqrt(2/3), min=1, max=3。
	v, err := GoldenVarianceOf([]float64{1, 2, 3})
	if err != nil {
		t.Fatalf("variance: %v", err)
	}
	if v.Mean != 2 || math.Abs(v.StdDev-math.Sqrt(2.0/3.0)) > 1e-9 || v.Min != 1 || v.Max != 3 {
		t.Fatalf("波动统计失真: %+v", v)
	}
	// 单样本：stddev=0。
	v1, err := GoldenVarianceOf([]float64{7.5})
	if err != nil || v1.StdDev != 0 || v1.Mean != 7.5 {
		t.Fatalf("单样本应 stddev=0: %+v err=%v", v1, err)
	}
	// 空集报错（无分不冒充 0 分）。
	if _, err := GoldenVarianceOf(nil); err == nil {
		t.Fatal("空跑分应报错")
	}
}

// TestGoldenScenarioFieldValidation 钉装载面：scenario 非空必须命中枚举；
// 空标（存量）照常装载；retired 题不校验跑分字段但 scenario 枚举仍校验
// （留档不等于可以写脏值）。
func TestGoldenScenarioFieldValidation(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("写定义: %v", err)
		}
	}
	base := func(id, scenario string) string {
		b, _ := json.Marshal(map[string]any{
			"id": id, "title": "形态标注校验题", "category": "rce",
			"scenario": scenario, "target_env": "ARTEX_GOLDEN_TARGET_X01",
			"timeout_secs": 60, "budget": map[string]any{"max_tokens": 1000, "max_tool_calls": 5, "min_retest_confirmed": 0, "max_guard_violations": 0},
			"expected_findings": []any{map[string]any{"cwe": "CWE-78", "vuln_class": "rce", "severity": "high", "impact_level": "L2", "evidence_level": "L2", "validator": "oracle-rce"}},
		})
		return string(b)
	}
	write("golden-ok-empty.json", base("golden-ok-empty", ""))                   // 存量空标合法
	write("golden-ok-tagged.json", base("golden-ok-tagged", "authed_web"))       // 合法标注
	write("golden-bad-scenario.json", base("golden-bad-scenario", "web_authed")) // 带外值拒绝
	if _, err := LoadGoldenSuite(dir); err == nil {
		t.Fatal("带外 scenario 应整组拒绝（少于 12 题也应先报 scenario 错）")
	} else if !strings.Contains(err.Error(), "非法 scenario") {
		t.Fatalf("错误应指明 scenario: %v", err)
	}
	// 只留合法两题（仍会因 <12 报错，但错误不得是 scenario）。
	if err := os.Remove(filepath.Join(dir, "golden-bad-scenario.json")); err != nil {
		t.Fatalf("删坏题: %v", err)
	}
	_, err := LoadGoldenSuite(dir)
	if err == nil {
		t.Fatal("两题应因数量不足失败")
	}
	if strings.Contains(err.Error(), "scenario") {
		t.Fatalf("合法标注不应报 scenario 错: %v", err)
	}
}
