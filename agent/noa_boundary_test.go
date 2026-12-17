package agent

// NOA-BOUNDARY-1（0.18.66）：noa 启用后的缓存断点重锚测试（确定性、零 DB/LLM）。
// 直接覆盖纯函数 reanchorNoaBoundary：noa 静态段移入缓存前缀、宿主动态 tail 与
// 记忆块留在断点之外、无追加段/无原断点/切片别名安全。

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/agentcore"
)

func TestNoaBoundaryReanchorMovesAddedSegmentBeforeTail(t *testing.T) {
	const (
		stable = "stable-segment"
		tail   = "per-intent-tail"
		noaSeg = "noa-static-prompt"
		memory = "memory-block"
	)
	opts := &agentcore.Options{
		SystemPrompt:       []string{stable, tail},
		AppendSystemPrompt: []string{memory, noaSeg},
		// 模拟 noaadapter.Enable 的覆写：把全部段划入缓存前缀。
		DynamicBoundary: 4,
	}
	reanchorNoaBoundary(opts, 1, 1)

	wantSystem := []string{stable, noaSeg, tail}
	if !reflect.DeepEqual(opts.SystemPrompt, wantSystem) {
		t.Fatalf("SystemPrompt = %v, want %v", opts.SystemPrompt, wantSystem)
	}
	if opts.DynamicBoundary != 2 {
		t.Fatalf("DynamicBoundary = %d, want 2", opts.DynamicBoundary)
	}
	wantAppend := []string{memory}
	if !reflect.DeepEqual(opts.AppendSystemPrompt, wantAppend) {
		t.Fatalf("AppendSystemPrompt = %v, want %v", opts.AppendSystemPrompt, wantAppend)
	}
	prefix := strings.Join(opts.SystemPrompt[:opts.DynamicBoundary], "\n\n")
	if !strings.Contains(prefix, noaSeg) {
		t.Fatalf("缓存前缀缺 noa 段: %q", prefix)
	}
	if strings.Contains(prefix, tail) {
		t.Fatalf("缓存前缀不得含宿主动态 tail: %q", prefix)
	}
	if !strings.Contains(strings.Join(opts.SystemPrompt[opts.DynamicBoundary:], "\n\n"), tail) {
		t.Fatalf("动态 tail 应在断点之后: %v", opts.SystemPrompt[opts.DynamicBoundary:])
	}
}

func TestNoaBoundaryReanchorNoAddedSegments(t *testing.T) {
	opts := &agentcore.Options{
		SystemPrompt:       []string{"stable", "tail"},
		AppendSystemPrompt: []string{"memory"},
		DynamicBoundary:    1,
	}
	reanchorNoaBoundary(opts, 1, 1)

	if opts.DynamicBoundary != 1 {
		t.Fatalf("DynamicBoundary = %d, want 1 (unchanged)", opts.DynamicBoundary)
	}
	if !reflect.DeepEqual(opts.SystemPrompt, []string{"stable", "tail"}) {
		t.Fatalf("SystemPrompt changed: %v", opts.SystemPrompt)
	}
	if !reflect.DeepEqual(opts.AppendSystemPrompt, []string{"memory"}) {
		t.Fatalf("AppendSystemPrompt changed: %v", opts.AppendSystemPrompt)
	}
}

func TestNoaBoundaryReanchorOrigZeroPreservesNoBreakpoint(t *testing.T) {
	opts := &agentcore.Options{
		SystemPrompt:       []string{"stable", "tail"},
		AppendSystemPrompt: []string{"memory", "noa"},
		// Enable 会覆写断点，但宿主原本明确不设断点（0）。
		DynamicBoundary: 4,
	}
	reanchorNoaBoundary(opts, 0, 1)

	// 宿主段序保持不变，noa 段追加到 SystemPrompt 末尾；断点保持 0（无缓存控制）。
	wantSystem := []string{"stable", "tail", "noa"}
	if !reflect.DeepEqual(opts.SystemPrompt, wantSystem) {
		t.Fatalf("SystemPrompt = %v, want %v", opts.SystemPrompt, wantSystem)
	}
	if opts.DynamicBoundary != 0 {
		t.Fatalf("DynamicBoundary = %d, want 0 (host asked for no breakpoint)", opts.DynamicBoundary)
	}
	if !reflect.DeepEqual(opts.AppendSystemPrompt, []string{"memory"}) {
		t.Fatalf("AppendSystemPrompt = %v, want [memory]", opts.AppendSystemPrompt)
	}
}

func TestNoaBoundaryReanchorSliceAliasSafety(t *testing.T) {
	sys := make([]string, 2, 6)
	sys[0], sys[1] = "stable", "tail"
	appendBacking := make([]string, 2, 6)
	appendBacking[0], appendBacking[1] = "memory", "noa"
	addedRef := appendBacking[1:]

	opts := &agentcore.Options{
		SystemPrompt:       sys,
		AppendSystemPrompt: appendBacking,
		DynamicBoundary:    len(sys) + len(appendBacking),
		SessionID:          "sess-keep",
		MaxTurns:           7,
	}
	reanchorNoaBoundary(opts, 1, 1)

	if opts.SessionID != "sess-keep" || opts.MaxTurns != 7 {
		t.Fatalf("reanchor 改动了无关字段: SessionID=%q MaxTurns=%d", opts.SessionID, opts.MaxTurns)
	}

	// 改 SystemPrompt 元素不得影响原 added 切片或 AppendSystemPrompt。
	opts.SystemPrompt[1] = "MUTATED-SYSTEM"
	if addedRef[0] != "noa" {
		t.Fatalf("修改 SystemPrompt 污染 added 底层数组: added=%q", addedRef[0])
	}
	if !reflect.DeepEqual(opts.AppendSystemPrompt, []string{"memory"}) {
		t.Fatalf("修改 SystemPrompt 污染 AppendSystemPrompt: %v", opts.AppendSystemPrompt)
	}

	// 反之：改 added 原底层数组不得影响已拷入 SystemPrompt 的 noa 段。
	opts.SystemPrompt[1] = "noa"
	addedRef[0] = "MUTATED-ADDED"
	if opts.SystemPrompt[1] != "noa" {
		t.Fatalf("修改 added 底层数组污染 SystemPrompt: %v", opts.SystemPrompt)
	}
	if opts.AppendSystemPrompt[0] != "memory" {
		t.Fatalf("memory 段被污染: %v", opts.AppendSystemPrompt)
	}
}
