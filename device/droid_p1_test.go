package device

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// installFakeADB 在临时 PATH 中放一个最小 adb 桩：pull 时把明文 pcap
// 以 0644 落盘（模拟 adb 以 root 运行 + umask 022），用于钉死 P1-10 权限收紧。
func installFakeADB(t *testing.T, payload string, failFirstPull bool) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 权限与 sh 桩")
	}
	bin := t.TempDir()
	flag := filepath.Join(bin, "first-pull-failed")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$3" = "pull" ]; then
  if [ %t = true ] && [ ! -f "%s" ]; then
    touch "%s"
    echo "simulated transient pull failure" >&2
    exit 1
  fi
  printf '%%s' '%s' > "$5"
  chmod 0644 "$5"
fi
exit 0
`, failFirstPull, flag, flag, payload)
	if err := os.WriteFile(filepath.Join(bin, "adb"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

// P1-10：pcap 是明文设备流量，目录 0700、文件 0600；同机 UID 65534
// 不得遍历/读取。覆盖正常 pull 与「先失败后重试」两条落盘路径。
func TestStopCapturePrivatePermissions(t *testing.T) {
	const payload = "PCAP-PLAINTEXT-CREDENTIALS"
	const cid = "0123456789abcdef0123456789abcdef"
	for _, retry := range []bool{false, true} {
		name := "direct"
		if retry {
			name = "retry"
		}
		t.Run(name, func(t *testing.T) {
			installFakeADB(t, payload, retry)
			dir := filepath.Join(t.TempDir(), "device_captures")
			b := &DroidBridge{CaptureDir: dir}
			got, err := b.StopCapture(context.Background(), "SERIAL1", cid)
			if err != nil {
				t.Fatalf("StopCapture: %v", err)
			}
			want := filepath.Join(dir, cid+".pcap")
			if got != want {
				t.Fatalf("local path = %q, want %q", got, want)
			}
			dirInfo, err := os.Lstat(dir)
			if err != nil {
				t.Fatalf("Lstat dir: %v", err)
			}
			if !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
				t.Fatalf("capture dir must be 0700, got %v", dirInfo.Mode())
			}
			fi, err := os.Lstat(got)
			if err != nil {
				t.Fatalf("Lstat pcap: %v", err)
			}
			if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
				t.Fatalf("pcap file must be regular 0600, got %v", fi.Mode())
			}
			body, err := os.ReadFile(got)
			if err != nil || string(body) != payload {
				t.Fatalf("pcap body = %q, err=%v", body, err)
			}
		})
	}
}

// P1-10：存量 0755 device_captures 目录（旧版本遗留）也必须在 pull 时收紧到 0700。
func TestStopCaptureTightensLegacyCaptureDir(t *testing.T) {
	const cid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	installFakeADB(t, "LEGACY-DIR-PCAP", false)
	dir := filepath.Join(t.TempDir(), "device_captures")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b := &DroidBridge{CaptureDir: dir}
	got, err := b.StopCapture(context.Background(), "SERIAL1", cid)
	if err != nil {
		t.Fatalf("StopCapture: %v", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("legacy capture dir must be tightened to 0700, got mode=%v err=%v", fi.Mode(), err)
	}
	pf, err := os.Lstat(got)
	if err != nil || pf.Mode().Perm() != 0o600 {
		t.Fatalf("pcap file must be 0600, got mode=%v err=%v", pf.Mode(), err)
	}
}

// P1-10：即使 pull 全部失败，也不得留下 0644 的半截 pcap 文件。
func TestStopCaptureFailureLeavesNoWorldReadableResidue(t *testing.T) {
	const cid = "fedcba9876543210fedcba9876543210"
	bin := installFakeADB(t, "", false)
	script := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "adb"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "device_captures")
	b := &DroidBridge{CaptureDir: dir}
	if _, err := b.StopCapture(context.Background(), "SERIAL1", cid); err == nil {
		t.Fatal("expected pull failure")
	}
	path := filepath.Join(dir, cid+".pcap")
	if fi, err := os.Lstat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("failed pull left a group/world-accessible file: %v", fi.Mode())
	}
}
