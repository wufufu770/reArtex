package tool

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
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
	// maxSpillFiles / maxSpillBytes bound the local fallback spill directory so
	// long-running or compromised callers cannot fill the disk with root-owned
	// 0600 files. Exceeding either bound falls back to bounded truncation.
	maxSpillFiles = 64
	maxSpillBytes = 32 << 20
)

// SpillHook persists oversized tool output in the host and returns an opaque
// blob_ref (never a filesystem path). The host is responsible for task
// ownership; norma passes ToolContext.TaskID so an unattributed run never
// writes host-owned blobs. A hook failure falls back to the bounded local spill
// / truncation path — overflow is never let through unbounded.
type SpillHook func(taskID int64, data []byte) (ref string, err error)

var (
	spillHookMu  sync.RWMutex
	spillHook    SpillHook
	spillLimitMu sync.Mutex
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
var (
	persistedOutputMarkerRe = regexp.MustCompile(`<persisted-output>\[Output too large:[^\n]*?</persisted-output>`)
	truncatedNoticeRe       = regexp.MustCompile(`(?m)^\.\.\. \[\d+ characters truncated\](?:; \[\d+ lines omitted\])? \.\.\.$`)
)

func alreadyCaptured(s string) bool {
	// P2-2：只认 Capture 实际生成的结构化标记，不再用裸子串
	//（任意工具输出带 "<persisted-output>" 字面量即可绕过全局输出上限）。
	return persistedOutputMarkerRe.MatchString(s) || truncatedNoticeRe.MatchString(s)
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

// spillOutput 是本地溢出兜底（无 SpillHook / 无 TaskID 时）。
//
// P1-9：OutputDir（如 agent 的 cmd-output）归降权 UID 65534，agent 可在其中
// 预置软链与可预测文件名。这里不再用可预测名 + os.WriteFile(0644)，而是：
//   - 目录 Lstat 排除软链/非常规目录，校验属主仅为本进程或平台 agent UID，
//     权限收紧到 0700；
//   - 文件名取 crypto/rand 128bit，不再含时间戳/自增序号；
//   - O_WRONLY|O_CREATE|O_EXCL|openNoFollow + 0600，fd 上复核类型/权限/属主；
//   - 溢出文件数与总字节有界，超限回落有界截断。
//
// 残余风险（已收敛）：若降权调用方在 Lstat 与 OpenFile 之间将目录整体换为
// 软链，仍可能在别处创建一个不可预测名、root 属主 0600 的空/溢出文件；
// 既不跟随写既有文件，也不可被 agent 读取或覆盖。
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
	if err := ensureSpillDir(abs); err != nil {
		return "", err
	}
	spillLimitMu.Lock()
	defer spillLimitMu.Unlock()
	if err := checkSpillBudget(abs, len(s)); err != nil {
		return "", err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return writeSpillFile(abs, fmt.Sprintf("output-%x.txt", nonce), s)
}

func ensureSpillDir(abs string) error {
	fi, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(abs, spillDirPerm); err != nil {
			return err
		}
		fi, err = os.Lstat(abs)
	}
	if err != nil {
		return err
	}
	if err := checkSpillDir(fi); err != nil {
		return err
	}
	if !spillDirPermOK(fi) {
		// N-1：os.Chmod(abs) 在 Unix 上跟随末段软链，Lstat→Chmod 有 TOCTOU；
		// 改用 O_NOFOLLOW 打开目录 fd 后 fchmod，权限变更只作用于已校验的 fd。
		f, err := os.OpenFile(abs, os.O_RDONLY|openNoFollow, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		dfi, err := f.Stat()
		if err != nil {
			return err
		}
		if err := checkSpillDir(dfi); err != nil {
			return err
		}
		if err := f.Chmod(spillDirPerm); err != nil {
			return err
		}
		dfi, err = f.Stat()
		if err != nil {
			return err
		}
		if err := checkSpillDir(dfi); err != nil {
			return err
		}
		if !spillDirPermOK(dfi) {
			return fmt.Errorf("spill 目录权限收紧失败: mode=%v", dfi.Mode())
		}
	}
	return nil
}

func checkSpillBudget(abs string, incoming int) error {
	if incoming > maxSpillBytes {
		return fmt.Errorf("spill 输出超过单文件字节上限 %d", maxSpillBytes)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return err
	}
	count := 0
	var total int64
	for _, e := range entries {
		fi, err := e.Info() // DirEntry.Info 走 lstat，不跟随软链
		if err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			count++
			total += fi.Size()
		}
	}
	if count >= maxSpillFiles {
		return fmt.Errorf("spill 文件数已达上限 %d", maxSpillFiles)
	}
	if total+int64(incoming) > maxSpillBytes {
		return fmt.Errorf("spill 总字节已达上限 %d", maxSpillBytes)
	}
	return nil
}

// writeSpillFile 以不可预测名在受控目录内独占建文件；O_EXCL|openNoFollow
// 在 fd 级拒绝已存在文件与软链，绝不跟随预置链接改写它处文件。
func writeSpillFile(abs, name, s string) (string, error) {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name ||
		strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("非法 spill 文件名: %q", name)
	}
	path := filepath.Join(abs, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|openNoFollow, 0o600)
	if err != nil {
		return "", err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := checkSpillFile(fi); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if _, err := f.WriteString(s); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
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
