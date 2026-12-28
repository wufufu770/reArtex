package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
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

// P1-9：本地溢出落盘不得世界可读、不得使用可预测文件名。目录 0700、
// 文件 0600、文件名 crypto/rand 前缀（不再含 unix 秒 + 自增序号）。
func TestSpillOutputHardenedPermissionsAndRandomName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cmd-output")
	body := strings.Repeat("s", 9000)
	seen := map[string]bool{}
	nameRe := regexp.MustCompile(`^output-[0-9a-f]{32}\.txt$`)
	for i := 0; i < 4; i++ {
		ref, err := spillOutput(dir, body)
		if err != nil {
			t.Fatalf("spillOutput: %v", err)
		}
		if !filepath.IsAbs(ref) || filepath.Dir(ref) != dir {
			t.Fatalf("spill pointer must be absolute under OutputDir, got %q", ref)
		}
		name := filepath.Base(ref)
		if !nameRe.MatchString(name) {
			t.Fatalf("spill name must be crypto-random 128bit hex, got %q", name)
		}
		if seen[name] {
			t.Fatalf("spill name collision: %q", name)
		}
		seen[name] = true
		got, err := os.ReadFile(ref)
		if err != nil || string(got) != body {
			t.Fatalf("spill body mismatch: err=%v len=%d", err, len(got))
		}
		if runtime.GOOS != "windows" {
			fi, err := os.Lstat(ref)
			if err != nil {
				t.Fatalf("Lstat spill file: %v", err)
			}
			if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
				t.Fatalf("spill file must be regular 0600, got mode=%v", fi.Mode())
			}
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("Lstat spill dir: %v", err)
		}
		if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("spill dir must be 0700, got mode=%v", fi.Mode())
		}
	}
}

// P1-9：agent 可在 cmd-output 预置可预测文件名的软链；旧实现 os.WriteFile
// 跟随软链覆盖其它目录的同属主文件。这里把所有可预测候选名都预置成软链，
// 断言溢出写不跟随、不改写 victim，并定向验证 writeSpillFile 的 O_EXCL|O_NOFOLLOW。
func TestSpillOutputRefusesSymlinkWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 软链语义")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "cmd-output")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(root, "victim.txt")
	if err := os.WriteFile(victim, []byte("DO-NOT-OVERWRITE"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 旧口径 output-<unix>-<seq>.txt 的全部可预测候选名。
	now := time.Now().Unix()
	for ts := now - 3; ts <= now+3; ts++ {
		for seq := int64(1); seq <= 20; seq++ {
			name := fmt.Sprintf("output-%d-%d.txt", ts, seq)
			if err := os.Symlink(victim, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	out := Capture(&ToolContext{OutputDir: dir, MaxOutputChars: 200}, strings.Repeat("Q", 9000))
	if !strings.Contains(out, "<persisted-output>") {
		t.Fatalf("oversized output should still spill via a random name: %q", out[:min(len(out), 200)])
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "DO-NOT-OVERWRITE" {
		t.Fatalf("victim overwritten through symlink: content=%q err=%v", got, err)
	}

	// 定向钉死 fd 级拒绝：即便拿到目标名，O_EXCL|O_NOFOLLOW 也必须拒写软链。
	link := filepath.Join(dir, "forced-link.txt")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if _, err := writeSpillFile(dir, "forced-link.txt", "payload"); err == nil {
		t.Fatal("writeSpillFile must refuse an existing symlink")
	}
	got, err = os.ReadFile(victim)
	if err != nil || string(got) != "DO-NOT-OVERWRITE" {
		t.Fatalf("victim overwritten via forced symlink: content=%q err=%v", got, err)
	}
}

// P1-9：目录被软链替换或属主不属于本进程/平台 agent 身份时必须拒绝，
// 不能把 root 写盘托付给不可信目录。
func TestSpillOutputRefusesSymlinkDirAndForeignOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 属主与软链语义")
	}
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "cmd-output")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := spillOutput(link, strings.Repeat("x", 9000)); err == nil {
		t.Fatal("spillOutput must refuse a symlinked OutputDir")
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		t.Fatalf("symlink target must stay untouched: entries=%v err=%v", entries, err)
	}

	// 真实目录但属主为第三方 UID（仅 root 可构造）同样拒绝。
	if os.Geteuid() == 0 {
		foreign := filepath.Join(root, "foreign")
		if err := os.MkdirAll(foreign, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(foreign, 1234, 1234); err != nil {
			t.Skipf("chown 不可用: %v", err)
		}
		if _, err := spillOutput(foreign, strings.Repeat("x", 9000)); err == nil {
			t.Fatal("spillOutput must refuse a directory owned by a foreign uid")
		}
	}
}

// P1-9：溢出文件数与总字节必须有上界，超限即回落有界截断而非无限落盘。
func TestSpillOutputEnforcesFileCountAndByteBudget(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cmd-output")
	for i := 0; i < maxSpillFiles; i++ {
		if _, err := spillOutput(dir, "small spill body"); err != nil {
			t.Fatalf("spill %d/%d unexpectedly refused: %v", i+1, maxSpillFiles, err)
		}
	}
	if _, err := spillOutput(dir, "one too many"); err == nil {
		t.Fatalf("spill must refuse beyond %d files", maxSpillFiles)
	}
	// Capture 在文件数预算耗尽时应回落有界截断，仍保留截断标记且不返回路径。
	out := Capture(&ToolContext{OutputDir: dir, MaxOutputChars: 200}, strings.Repeat("B", 9000))
	if !strings.Contains(out, "characters truncated]") || strings.Contains(out, "<persisted-output>") {
		t.Fatalf("file budget exhaustion should fall back to bounded truncation, got len=%d", len(out))
	}
	// 独立目录单独钉死总字节上限（避免被文件数上限掩盖）。
	byteDir := filepath.Join(t.TempDir(), "cmd-output")
	big := strings.Repeat("B", maxSpillBytes+1)
	if _, err := spillOutput(byteDir, big); err == nil {
		t.Fatalf("spill must refuse bodies exceeding the byte budget (%d)", maxSpillBytes)
	}
	if _, err := spillOutput(byteDir, strings.Repeat("B", maxSpillBytes)); err != nil {
		t.Fatalf("spill within the byte budget should succeed: %v", err)
	}
}
