package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	// defaultMaxOutput is the unified byte threshold (8KB) for offloading a
	// tool's output out of the model context (task 1.2). ToolContext.MaxOutputChars
	// may tighten it, never widen the line threshold.
	defaultMaxOutput = 8 << 10
	// defaultMaxOutputLines is the unified line threshold (200 lines).
	defaultMaxOutputLines = 200
	// artifactPreviewLines is how many head + tail lines survive in the summary.
	artifactPreviewLines = 30
	// previewCap bounds preview bytes when maxOut is the 8KB default, so the
	// structured summary plus previews never approach the original output size.
	previewCap = 4 << 10
)

// SpillHook persists oversized tool output in the host and returns an opaque
// blob_ref (never a filesystem path). The host is responsible for task
// ownership; norma passes ToolContext.TaskID so an unattributed run never
// writes host-owned blobs. A hook failure falls back to the bounded local spill
// / truncation path — overflow is never let through unbounded.
type SpillHook func(taskID int64, data []byte) (ref string, err error)

var (
	spillHookMu sync.RWMutex
	spillHook   SpillHook
	spillSeq    atomic.Int64
)

// SetSpillHook installs (or clears with nil) the host's output persistence hook.
func SetSpillHook(h SpillHook) {
	spillHookMu.Lock()
	defer spillHookMu.Unlock()
	spillHook = h
}

func activeSpillHook(tc *ToolContext) SpillHook {
	if tc == nil || tc.TaskID <= 0 {
		return nil // fail-closed: no task identity ⇒ no attributed spill
	}
	spillHookMu.RLock()
	defer spillHookMu.RUnlock()
	return spillHook
}

func maxOut(tc *ToolContext) int {
	if tc != nil && tc.MaxOutputChars > 0 {
		return tc.MaxOutputChars
	}
	return defaultMaxOutput
}

// Capture bounds a tool's textual output for the model. Output exceeding 8KB OR
// 200 lines is persisted and replaced in context by a structured summary
// (exit_code / total_bytes / total_lines / blob_ref) plus the first and last 30
// lines — so the model reads on demand through the host's deferred readback
// tools instead of overflowing the context window.
//
// Persistence order: registered SpillHook (with positive ToolContext.TaskID) →
// local OutputDir spill (absolute path, legacy fallback) → head+tail line
// truncation (overflow discarded, still bounded and rune-safe).
func Capture(tc *ToolContext, s string) string {
	return capture(tc, s, 0)
}

// CaptureWithExitCode is Capture with the tool's exit code included in the
// structured summary.
func CaptureWithExitCode(tc *ToolContext, s string, exitCode int) string {
	return capture(tc, s, exitCode)
}

func capture(tc *ToolContext, s string, exitCode int) string {
	max := maxOut(tc)
	totalBytes := len(s)
	totalLines := strings.Count(s, "\n") + 1
	if totalBytes <= max && totalLines <= defaultMaxOutputLines {
		return s
	}
	head, tail := linePreview(s, artifactPreviewLines, artifactPreviewLines)
	head, tail = boundPreview(head, tail, s, max)

	var ref string
	var err error
	if hook := activeSpillHook(tc); hook != nil {
		ref, err = hook(tc.TaskID, []byte(s))
	}
	if (ref == "" || err != nil) && tc != nil && tc.OutputDir != "" {
		ref, err = spillOutput(tc.OutputDir, s)
	}
	if ref == "" || err != nil {
		return truncateWithLines(s, max, defaultMaxOutputLines)
	}
	shown := countLines(head) + countLines(tail)
	omitted := totalLines - shown
	if omitted < 0 {
		omitted = 0
	}
	var b strings.Builder
	if head != "" {
		b.WriteString(head)
		if !strings.HasSuffix(head, "\n") {
			b.WriteByte('\n')
		}
	}
	if omitted > 0 {
		fmt.Fprintf(&b, "... [%d lines omitted] ...\n", omitted)
	}
	if tail != "" {
		b.WriteString(tail)
		if !strings.HasSuffix(tail, "\n") {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, "\n... <persisted-output>[Output too large: exit_code=%d total_bytes=%d total_lines=%d blob_ref=%s.Full output saved to  %s </persisted-output>",
		exitCode, totalBytes, totalLines, ref, ref)
	return b.String()
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// linePreview returns disjoint head (first headN lines) and tail (last tailN
// lines). When the output has at most headN+tailN lines the whole string is the
// head and the tail is empty.
func linePreview(s string, headN, tailN int) (head, tail string) {
	lines := strings.Split(s, "\n")
	if len(lines) <= headN+tailN {
		return s, ""
	}
	return strings.Join(lines[:headN], "\n"), strings.Join(lines[len(lines)-tailN:], "\n")
}

// boundPreview caps head+tail to max (and previewCap) while aligning every cut
// to UTF-8 rune boundaries. When only a head exists, its tail companion is cut
// from the original string so a short, single-line output still shows its end.
func boundPreview(head, tail, s string, max int) (string, string) {
	budget := max
	if budget > previewCap {
		budget = previewCap
	}
	if budget <= 0 {
		return "", ""
	}
	if len(head)+len(tail) <= budget {
		return head, tail
	}
	if tail == "" {
		return cutHead(head, budget), cutTail(s, budget/2)
	}
	hBudget := budget / 2
	tBudget := budget - hBudget
	h := cutHead(head, hBudget)
	t := cutTail(tail, tBudget)
	if len(h) < hBudget {
		t = cutTail(tail, budget-len(h))
	} else if len(t) < tBudget {
		h = cutHead(head, budget-len(t))
	}
	return h, t
}

// alreadyCaptured reports whether s already carries a marker Capture leaves
// behind — a spill pointer or a head+tail truncation notice. It is how a global
// post-tool net recognises output a tool already ran through Capture itself.
//
// A false negative (legitimate text that happens to contain a marker) only means
// the guard fails to re-cap already-large output; it never corrupts. The markers
// are distinctive enough that this is vanishingly rare.
func alreadyCaptured(s string) bool {
	return strings.Contains(s, "<persisted-output>") || strings.Contains(s, "characters truncated]")
}

// CaptureOnce is Capture with an idempotency guard: output a tool already ran
// through Capture (so it carries a spill pointer or truncation notice) is
// returned unchanged. This lets a single post-tool net cap every tool's output
// without re-truncating or re-spilling what built-in / MCP / custom tools
// already handled themselves. Output within the limit is a no-op either way,
// since Capture returns it unchanged.
func CaptureOnce(tc *ToolContext, s string) string {
	if alreadyCaptured(s) {
		return s
	}
	return Capture(tc, s)
}

func spillOutput(dir, s string) (string, error) {
	// Resolve the directory first: the returned pointer is what the model will
	// read, so it must not depend on anyone's current working directory.
	//
	// A failure here is reported rather than papered over with the relative
	// path. filepath.Abs only fails when dir is relative and os.Getwd fails —
	// i.e. the process's cwd has been deleted, which is precisely when a
	// relative pointer is most useless. Capture's caller falls back to
	// truncate(), which hands the model bounded output instead of a path it
	// cannot resolve.
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	name := fmt.Sprintf("output-%d-%d.txt", time.Now().Unix(), spillSeq.Add(1))
	path := filepath.Join(abs, name)
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// resolvePath joins a relative path against the working directory.
func resolvePath(tc *ToolContext, p string) string {
	if filepath.IsAbs(p) || tc == nil || tc.WorkingDir == "" {
		return p
	}
	return filepath.Join(tc.WorkingDir, p)
}

// truncate trims s to max bytes, keeping head and tail LINES (first/last 30)
// when the output is multi-line. Both cuts are aligned to rune boundaries (see
// cutHead/cutTail): slicing bytes blindly can split a multi-byte character, and
// the mojibake then travels into the model's context (and into transcripts) as
// invalid UTF-8.
func truncate(s string, max int) string {
	return truncateWithLines(s, max, 0)
}

// truncateWithLines is the line-aware bounded fallback. lineLimit > 0 also
// triggers truncation when the line count alone exceeds the unified threshold.
func truncateWithLines(s string, max, lineLimit int) string {
	totalLines := countLines(s)
	if max <= 0 || (len(s) <= max && (lineLimit <= 0 || totalLines <= lineLimit)) {
		return s
	}
	head, tail := linePreview(s, artifactPreviewLines, artifactPreviewLines)
	head, tail = boundPreview(head, tail, s, max)
	omitted := totalLines - countLines(head) - countLines(tail)
	if omitted < 0 {
		omitted = 0
	}
	notice := fmt.Sprintf("\n\n... [%d characters truncated] ...\n\n", len(s)-max)
	if omitted > 0 {
		notice = fmt.Sprintf("\n\n... [%d characters truncated]; [%d lines omitted] ...\n\n", len(s)-max, omitted)
	}
	return head + notice + tail
}

// byteSeq is string or []byte: both index to a byte, so the rune-boundary
// primitives below serve either without converting (and allocating) between them.
type byteSeq interface{ string | []byte }

// runeSafeLen returns the largest n <= max with b[:n] ending on a rune boundary.
func runeSafeLen[T byteSeq](b T, max int) int {
	if max <= 0 {
		return 0
	}
	if len(b) <= max {
		return len(b)
	}
	for max > 0 && !utf8.RuneStart(b[max]) {
		max--
	}
	return max
}

// runeSafeStart returns the smallest n with b[n:] starting on a rune boundary,
// i.e. the number of leading UTF-8 continuation bytes to drop. Use it when the
// length is already right and only the boundary is in question — after slicing a
// ring buffer, or seeking a file to an arbitrary byte offset.
func runeSafeStart[T byteSeq](b T) int {
	i := 0
	for i < len(b) && !utf8.RuneStart(b[i]) {
		i++
	}
	return i
}

// cutHead returns the longest prefix of s that is at most max bytes AND ends on a
// rune boundary. max<len(s) is assumed (callers check the length first).
func cutHead(s string, max int) string { return s[:runeSafeLen(s, max)] }

// cutTail returns the longest suffix of s that is at most max bytes AND starts on
// a rune boundary.
func cutTail(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	s = s[len(s)-max:]
	return s[runeSafeStart(s):]
}
