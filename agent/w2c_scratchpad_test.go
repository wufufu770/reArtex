package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// W2C / §2 P1-6：scratchpad 写盘不得跟随 agent 在 RunDir 预置的符号链接，
// 也不得删除/截断 agent 预置文件或覆写任意 root 可写目标。
//
// RunDir 由 agentcred.ChownToAgent 交给 UID 65534，agent 可预置
// context-scratchpad.md.tmp 软链指向任意 root 可写文件；context-knobs 开启时
// 宿主以 root 写该文件即构成任意文件覆写。这里把「拒绝且不伤及目标」钉成断言。

func w2cScratchpadScope(t *testing.T, dir string) contextKnobScope {
	t.Helper()
	t.Setenv(contextKnobsEnableEnv, "on")
	scope := knobScopeWithSettings(t, "", false, nil) // settings 无行：env=on 开启
	scope.RunDir = dir
	return scope
}

func TestW2CScratchpadRejectsTmpSymlinkToSensitiveFile(t *testing.T) {
	dir := t.TempDir()
	const canary = "SENSITIVE-CANARY-MUST-NOT-BE-TOUCHED"
	target := filepath.Join(dir, "sensitive.txt")
	tmp := filepath.Join(dir, contextScratchpadFile+".tmp")
	path := filepath.Join(dir, contextScratchpadFile)
	if err := os.WriteFile(target, []byte(canary), 0o600); err != nil {
		t.Fatalf("预置敏感文件失败: %v", err)
	}
	if err := os.Symlink(target, tmp); err != nil {
		t.Skipf("当前平台不支持创建符号链接: %v", err)
	}

	writeContextScratchpad(w2cScratchpadScope(t, dir), contextLayerCounts{MicroClear: 1})

	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("敏感目标必须可读（不得被删除）: %v", err)
	}
	if string(raw) != canary {
		t.Fatalf("敏感目标被覆写: got %q, want %q", raw, canary)
	}
	fi, err := os.Lstat(tmp)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("预置 .tmp 软链不得被删除或替换: lstat=%v err=%v", fi, err)
	}
	if dest, err := os.Readlink(tmp); err != nil || dest != target {
		t.Fatalf("预置 .tmp 软链指向被改动: dest=%q err=%v", dest, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("拒绝后不应生成 scratchpad 终态文件: err=%v", err)
	}
}

func TestW2CScratchpadRejectsPreexistingTmpRegularFile(t *testing.T) {
	dir := t.TempDir()
	const canary = "AGENT-PRECREATED-TMP"
	tmp := filepath.Join(dir, contextScratchpadFile+".tmp")
	path := filepath.Join(dir, contextScratchpadFile)
	if err := os.WriteFile(tmp, []byte(canary), 0o600); err != nil {
		t.Fatalf("预置 .tmp 失败: %v", err)
	}

	writeContextScratchpad(w2cScratchpadScope(t, dir), contextLayerCounts{MicroClear: 1})

	raw, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatalf("预置 .tmp 不得被删除: %v", err)
	}
	if string(raw) != canary {
		t.Fatalf("预置 .tmp 不得被截断/覆写: got %q, want %q", raw, canary)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("拒绝后不应生成 scratchpad 终态文件: err=%v", err)
	}
}

func TestW2CScratchpadNormalWriteAndRollback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, contextScratchpadFile)
	tmp := filepath.Join(dir, contextScratchpadFile+".tmp")
	scope := knobScopeWithSettings(t, "", false, nil)
	scope.RunDir = dir
	counts := contextLayerCounts{MicroClear: 3, Compaction: 2, Handoff: 1}

	// 默认关闭（env 未设置）⇒ 不落盘。
	_ = os.Unsetenv(contextKnobsEnableEnv)
	writeContextScratchpad(scope, counts)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("旋钮关闭时不应写 scratchpad: err=%v", err)
	}

	// 开启 ⇒ 正常写入并原子 rename，残留 .tmp 必须清理。
	writeContextScratchpad(w2cScratchpadScope(t, dir), counts)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("旋钮开启时应写 scratchpad: %v", err)
	}
	if len(raw) > contextScratchpadMaxBytes {
		t.Fatalf("scratchpad 超出有界上限: %d", len(raw))
	}
	for _, want := range []string{"record_progress", "micro_clear=3", "compaction=2", "handoff=1"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("scratchpad 缺 %q: %s", want, raw)
		}
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatalf("成功 rename 后不应残留 .tmp: err=%v", err)
	}

	// 同目录重复写入正常覆盖终态文件（正常更新路径不回归）。
	writeContextScratchpad(w2cScratchpadScope(t, dir), contextLayerCounts{MicroClear: 9})
	raw2, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("重复写入失败: %v", err)
	}
	if !strings.Contains(string(raw2), "micro_clear=9") || strings.Contains(string(raw2), "micro_clear=3") {
		t.Fatalf("重复写入未更新计数: %s", raw2)
	}

	// 一键回滚（env=off）⇒ 不再写盘，既有文件不被改动。
	_ = os.Setenv(contextKnobsEnableEnv, "off")
	writeContextScratchpad(scope, contextLayerCounts{MicroClear: 42})
	raw3, err := os.ReadFile(path)
	if err != nil || string(raw3) != string(raw2) {
		t.Fatalf("回滚后 scratchpad 不得被改写: err=%v", err)
	}
}

func TestW2CScratchpadRejectsSymlinkAtFinalPath(t *testing.T) {
	dir := t.TempDir()
	const canary = "SENSITIVE-TARGET-BEHIND-FINAL-SYMLINK"
	target := filepath.Join(dir, "final-sensitive.txt")
	path := filepath.Join(dir, contextScratchpadFile)
	if err := os.WriteFile(target, []byte(canary), 0o600); err != nil {
		t.Fatalf("预置敏感文件失败: %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("当前平台不支持创建符号链接: %v", err)
	}

	writeContextScratchpad(w2cScratchpadScope(t, dir), contextLayerCounts{MicroClear: 1})

	raw, err := os.ReadFile(target)
	if err != nil || string(raw) != canary {
		t.Fatalf("终态路径软链的目标被覆写: raw=%q err=%v", raw, err)
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("拒绝 rename 后终态软链应保留: lstat=%v err=%v", fi, err)
	}
}

func TestW2CScratchpadOwnerOKChecksRegularAndRootOwnership(t *testing.T) {
	dir := t.TempDir()
	if fi, err := os.Lstat(dir); err != nil || contextScratchpadOwnerOK(fi) {
		t.Fatalf("目录必须被拒绝: lstat=%v err=%v", fi, err)
	}
	file := filepath.Join(dir, "regular.md")
	if err := os.WriteFile(file, []byte("ok"), 0o600); err != nil {
		t.Fatalf("预置普通文件失败: %v", err)
	}
	fi, err := os.Lstat(file)
	if err != nil || !contextScratchpadOwnerOK(fi) {
		t.Fatalf("root 属主普通文件应放行: lstat=%v err=%v", fi, err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(file, 65534, 65534); err != nil {
			t.Fatalf("chown 到 agent UID 失败: %v", err)
		}
		fi, err = os.Lstat(file)
		if err != nil || contextScratchpadOwnerOK(fi) {
			t.Fatalf("root 运行时 agent 属主文件必须拒绝: lstat=%v err=%v", fi, err)
		}
	}
}
