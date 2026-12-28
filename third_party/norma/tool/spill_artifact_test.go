package tool

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

type spillCall struct {
	taskID int64
	data   []byte
}

// Task 1.2: >8KB OR >200 lines must be offloaded into a structured summary with
// exit_code / total_bytes / total_lines / blob_ref plus head+tail 30-line previews.
func TestCaptureArtifactThresholdAndStructuredSummary(t *testing.T) {
	var calls []spillCall
	SetSpillHook(func(taskID int64, data []byte) (string, error) {
		calls = append(calls, spillCall{taskID, append([]byte(nil), data...)})
		return fmt.Sprintf("blob:%064x:%d", len(calls), len(data)), nil
	})
	defer SetSpillHook(nil)

	tc := &ToolContext{TaskID: 7, OutputDir: t.TempDir()}

	// Exactly 8KB / 1 line stays inline.
	exact := strings.Repeat("x", 8<<10)
	if got := Capture(tc, exact); got != exact {
		t.Fatalf("8KB output should stay inline, got len=%d", len(got))
	}
	// Exactly 200 lines (< 8KB) stays inline.
	exactLines := strings.Join(make([]string, 200), "\n")
	if got := Capture(tc, exactLines); got != exactLines {
		t.Fatalf("200-line output should stay inline, got %q", got)
	}
	if len(calls) != 0 {
		t.Fatalf("inline output should not call SpillHook, got %d calls", len(calls))
	}

	// 201 lines (< 8KB) triggers offload.
	var many []string
	for i := 1; i <= 201; i++ {
		many = append(many, fmt.Sprintf("LINE-%03d-padding", i))
	}
	body := strings.Join(many, "\n")
	out := CaptureWithExitCode(tc, body, 2)
	if !strings.Contains(out, "<persisted-output>") {
		t.Fatalf("missing persisted-output marker: %q", out[:min(len(out), 300)])
	}
	for _, want := range []string{
		"exit_code=2",
		fmt.Sprintf("total_bytes=%d", len(body)),
		"total_lines=201",
		"blob_ref=blob:",
		"LINE-001-padding",
		"LINE-030-padding",
		"LINE-172-padding",
		"LINE-201-padding",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q: %q", want, out)
		}
	}
	if strings.Contains(out, "LINE-100-padding") {
		t.Fatalf("middle line should not be in preview: %q", out)
	}
	if len(calls) != 1 || calls[0].taskID != 7 || string(calls[0].data) != body {
		t.Fatalf("SpillHook called wrong: calls=%d taskID=%v dataLen=%d", len(calls), calls[0].taskID, len(calls[0].data))
	}
	// CaptureOnce must not double-spill the structured summary.
	before := len(calls)
	if again := CaptureOnce(tc, out); again != out || len(calls) != before {
		t.Fatalf("CaptureOnce not idempotent on artifact summary (calls %d -> %d)", before, len(calls))
	}

	// >8KB single line triggers offload too.
	big := strings.Repeat("z", (8<<10)+1)
	outBig := Capture(tc, big)
	if !strings.Contains(outBig, "blob_ref=blob:") || strings.Contains(outBig, big) {
		t.Fatalf(">8KB single line should be offloaded, len=%d", len(outBig))
	}
}

// Task 1.2: hook with no task identity is never called (fail-closed attribution);
// the existing local OutputDir spill fallback must remain bounded and absolute.
func TestCaptureSpillHookRequiresTaskID(t *testing.T) {
	called := false
	SetSpillHook(func(int64, []byte) (string, error) {
		called = true
		return "blob:should-not-be-used", nil
	})
	defer SetSpillHook(nil)

	dir := t.TempDir()
	tc := &ToolContext{OutputDir: dir} // TaskID == 0
	big := strings.Repeat("q", 9000)
	out := Capture(tc, big)
	if called {
		t.Fatal("SpillHook must not be called without a task identity")
	}
	if !strings.Contains(out, "<persisted-output>") {
		t.Fatalf("local spill fallback missing marker: %q", out)
	}
	ref := extractPointer(t, out)
	if !strings.HasPrefix(ref, dir) {
		t.Fatalf("local fallback pointer should be under OutputDir, got %q", ref)
	}
}

// Task 1.2: truncate keeps head+tail LINES (not just bytes) and stays rune-safe.
func TestTruncateKeepsHeadAndTailLinesRuneSafe(t *testing.T) {
	var lines []string
	for i := 1; i <= 80; i++ {
		lines = append(lines, fmt.Sprintf("%02d-%s", i, strings.Repeat("测", 4)))
	}
	s := strings.Join(lines, "\n")
	got := truncate(s, 200)
	if !utf8.ValidString(got) {
		t.Fatal("truncated output is not valid UTF-8")
	}
	if !strings.Contains(got, "characters truncated]") {
		t.Fatalf("truncation marker lost: %q", got)
	}
	if !strings.HasPrefix(got, "01-") || !strings.HasSuffix(got, strings.Repeat("测", 4)) {
		t.Fatalf("head/tail lines lost: %q", got)
	}
	if strings.Contains(got, "40-") {
		t.Fatalf("middle line should be omitted: %q", got)
	}
}
