package tool

// W3C §3.2 发现 3 / V3：PTY 并发上限二次检查的 treeKill 后必须 cmd.Wait()，
// 回收被抢占的子进程，避免僵尸进程与 FD/进程表泄漏。

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// zombieChildren returns the PIDs of zombie child processes of this test process.
func zombieChildren(t *testing.T) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatalf("read /proc: %v", err)
	}
	me := os.Getpid()
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", e.Name(), "stat"))
		if err != nil {
			continue // process exited while scanning
		}
		s := string(data)
		closeParen := strings.LastIndexByte(s, ')')
		if closeParen < 0 {
			continue
		}
		fields := strings.Fields(s[closeParen+2:])
		if len(fields) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err == nil && ppid == me && fields[0] == "Z" {
			out = append(out, pid)
		}
	}
	return out
}

func openFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestPTYCapContentionReapsPreemptedChild(t *testing.T) {
	if !ptySupported() || runtime.GOOS != "linux" {
		t.Skip("needs Linux /proc zombie inspection and PTY support")
	}
	oldProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(oldProcs)

	m, err := NewManager("test-w3c-pty-cap")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Cleanup()

	pidFile := filepath.Join(t.TempDir(), "pids")
	if err := os.WriteFile(pidFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	command := fmt.Sprintf(`echo $$ >> %q; exec sleep 60`, pidFile)
	fdBefore := openFDCount(t)

	// 预填 maxPTYSessions-1 个哑会话，让并发 openSession 的首轮上限检查全部通过；
	// 抢到最后一个名额后的调用才会进入第二次检查（startPTY 之后）的 treeKill 路径。
	fillDummies := func() {
		m.sessMu.Lock()
		for i := len(m.sessions); i < maxPTYSessions-1; i++ {
			m.sessions[fmt.Sprintf("dummy_%d", i)] = &ptySession{
				state: "running", lastOut: time.Now(),
				notifyCh: make(chan struct{}, 1), done: make(chan struct{}),
			}
		}
		m.sessMu.Unlock()
	}
	clearWinners := func() {
		m.sessMu.Lock()
		var kill []*ptySession
		for id, s := range m.sessions {
			if !strings.HasPrefix(id, "dummy_") {
				kill = append(kill, s)
				delete(m.sessions, id)
			}
		}
		m.sessMu.Unlock()
		for _, s := range kill {
			s.kill()
		}
	}
	defer clearWinners()

	spawned := 0
	// 多次尝试以消除调度巧合：只要有一轮 startPTY 实际启动数 > 1，
	// 就证明有调用越过了首轮检查、在二次检查处被 treeKill 抢占。
	for round := 0; round < 8 && spawned <= 1; round++ {
		_ = os.WriteFile(pidFile, nil, 0o644)
		clearWinners()
		fillDummies()

		barrier := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 40; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-barrier
				_, _ = m.openSession(command, "", nil, 24, 80, "hands-free", nil)
			}()
		}
		close(barrier)
		wg.Wait()

		data, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read pidFile: %v", err)
		}
		pids := strings.Fields(string(data))
		spawned = len(pids)
	}
	if spawned <= 1 {
		t.Fatalf("未能触发并发抢占二次检查（startPTY 启动数=%d）", spawned)
	}

	// treeKill(SIGKILL) 是同步的，被抢占的子进程在 openSession 返回时已终止；
	// 若缺乏 cmd.Wait()，它们会作为本进程的子僵尸停留在进程表中。
	deadline := time.Now().Add(2 * time.Second)
	for {
		z := zombieChildren(t)
		if len(z) == 0 || time.Now().After(deadline) {
			if len(z) != 0 {
				t.Fatalf("并发抢占后残留 %d 个僵尸子进程（pid=%v，startPTY 启动数=%d）", len(z), z, spawned)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 关闭抢占胜出的那一个会话后再核对 FD，排除正常存活会话持有的 PTY。
	clearWinners()
	fdDeadline := time.Now().Add(time.Second)
	var fdAfter int
	for {
		fdAfter = openFDCount(t)
		if fdAfter <= fdBefore || time.Now().After(fdDeadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if fdAfter > fdBefore {
		t.Fatalf("并发抢占后 FD 泄漏: before=%d after=%d", fdBefore, fdAfter)
	}
}
