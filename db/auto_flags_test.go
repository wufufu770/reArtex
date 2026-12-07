package db

// AUTO-37（12.2 功能开关）开关合同测试。t.Setenv 逐测隔离自动还原；
// 空串在本仓解析语义=未设置（取默认），用作「关掉 env 回默认」的对照腿。

import (
	"testing"
)

// TestAutoFlagsDefaults 未设置/空串=全部默认：AUTO 开、single 结构真、删除
// 审批结构真、配额=契约 2、拓扑开。
func TestAutoFlagsDefaults(t *testing.T) {
	for _, name := range []string{
		"ARTEX_AUTO_EXECUTION_ENABLED", "ARTEX_SINGLE_AGENT_DEFAULT",
		"ARTEX_DELETE_APPROVAL_REQUIRED", "ARTEX_MAX_SPECIALISTS",
		"ARTEX_AUTO_TOPOLOGY_ENABLED",
	} {
		t.Setenv(name, "") // 空串=未设置语义
	}
	if !AutoExecutionEnabled() {
		t.Fatal("AUTO 执行默认应开")
	}
	if !SingleAgentDefault() || !DeleteApprovalRequired() {
		t.Fatal("两结构面默认应恒真")
	}
	if got := MaxSpecialistsCap(); got != AutoMaxSpecialists {
		t.Fatalf("未设置配额 = %d, want 契约 %d", got, AutoMaxSpecialists)
	}
	if !AutoTopologyEnabled() {
		t.Fatal("AUTO 拓扑默认应开")
	}
}

// TestAutoFlagsBooleanParsing 布尔解析：1/true 生效；0/false 生效；坏值回落
// 默认（告警不打断）。
func TestAutoFlagsBooleanParsing(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "T"} {
		t.Setenv("ARTEX_AUTO_EXECUTION_ENABLED", v)
		if !AutoExecutionEnabled() {
			t.Fatalf("ARTEX_AUTO_EXECUTION_ENABLED=%s 应解析为开", v)
		}
	}
	for _, v := range []string{"0", "false", "FALSE", "f"} {
		t.Setenv("ARTEX_AUTO_EXECUTION_ENABLED", v)
		if AutoExecutionEnabled() {
			t.Fatalf("ARTEX_AUTO_EXECUTION_ENABLED=%s 应解析为关", v)
		}
	}
	t.Setenv("ARTEX_AUTO_EXECUTION_ENABLED", "banana")
	if !AutoExecutionEnabled() {
		t.Fatal("坏值应回落默认（开）")
	}
	t.Setenv("ARTEX_AUTO_TOPOLOGY_ENABLED", "0")
	if AutoTopologyEnabled() {
		t.Fatal("ARTEX_AUTO_TOPOLOGY_ENABLED=0 应解析为关")
	}
}

// TestAutoFlagsStructuralFacesCannotLower 两结构面（single 默认/删除审批必
// 确认）env=false 只告警不生效——恒真合同。
func TestAutoFlagsStructuralFacesCannotLower(t *testing.T) {
	t.Setenv("ARTEX_SINGLE_AGENT_DEFAULT", "false")
	if !SingleAgentDefault() {
		t.Fatal("single 默认是结构面：env=false 不得降低")
	}
	t.Setenv("ARTEX_DELETE_APPROVAL_REQUIRED", "false")
	if !DeleteApprovalRequired() {
		t.Fatal("删除审批必确认是结构面：env=false 不得降低（闸从不读本开关）")
	}
}

// TestAutoFlagsMaxSpecialistsClamp 配额钳制：只能下调——1/2 原样；>2 钳回
// 契约；<1 钳到 1；非数字回落契约。
func TestAutoFlagsMaxSpecialistsClamp(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"1", 1}, {"2", 2},
		{"3", 2}, {"5", 2}, {"99", 2}, // 上越界钳回契约（开关只能下调）
		{"0", 1}, {"-3", 1}, // 下越界钳到 1（0 配额会让派生面失去意义）
		{"abc", 2}, {"1.5", 2}, // 非数字回落契约
	} {
		t.Setenv("ARTEX_MAX_SPECIALISTS", tc.raw)
		if got := MaxSpecialistsCap(); got != tc.want {
			t.Fatalf("ARTEX_MAX_SPECIALISTS=%q → %d, want %d", tc.raw, got, tc.want)
		}
	}
}
