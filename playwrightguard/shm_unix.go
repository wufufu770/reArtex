//go:build linux || darwin

package playwrightguard

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// CheckShm 用 statfs 读取 /dev/shm（或注入路径）的可用/总容量。
func CheckShm(path string) (ShmInfo, error) {
	if path == "" {
		path = "/dev/shm"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return ShmInfo{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	return ShmInfo{
		Path:           path,
		AvailableBytes: uint64(st.Bavail) * uint64(st.Bsize),
		TotalBytes:     uint64(st.Blocks) * uint64(st.Bsize),
	}, nil
}

// ProcTreeRSS 汇总给定 pid 及其所有后代进程的 VmRSS（kB → bytes）。
// procRoot 可注入以便单测复现确定数值；/proc 条目读不到即跳过（不因权限抖动误杀）。
func ProcTreeRSS(procRoot string, pid int) (uint64, error) {
	if procRoot == "" {
		procRoot = "/proc"
	}
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, fmt.Errorf("读取 %s: %w", procRoot, err)
	}
	ppid := map[int]int{}
	rss := map[int]uint64{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		status, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "status"))
		if err != nil {
			continue
		}
		pp, ok := parseStatusKB(status, "PPid:")
		if ok {
			ppid[p] = int(pp)
		}
		if kb, ok := parseStatusKB(status, "VmRSS:"); ok {
			rss[p] = kb << 10
		}
	}
	if _, ok := rss[pid]; !ok {
		return 0, fmt.Errorf("%w: 进程 %d 不在 %s 中", ErrProcessGone, pid, procRoot)
	}
	seen := map[int]bool{pid: true}
	queue := []int{pid}
	var total uint64
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		total += rss[cur]
		for child, parent := range ppid {
			if parent == cur && !seen[child] {
				seen[child] = true
				queue = append(queue, child)
			}
		}
	}
	return total, nil
}

func parseStatusKB(raw []byte, key string) (uint64, bool) {
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, key) {
			continue
		}
		fields := strings.Fields(line[len(key):])
		if len(fields) == 0 {
			return 0, false
		}
		v, err := strconv.ParseUint(fields[0], 10, 64)
		return v, err == nil
	}
	return 0, false
}
