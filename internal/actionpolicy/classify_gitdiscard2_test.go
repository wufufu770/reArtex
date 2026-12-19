package actionpolicy

import "testing"

// TestGitDiscard2RestoreDoubleDashPathspec 钉住 0.18.81 GITDISCARD-2：
// git 语义中 "--" 之后的全部 token 都是 pathspec，不是旗标。restore 腿的旗标
// 扫描必须在第一个 "--" 处停止，否则 git restore -- -S / git restore -- --staged
// 会被误判成纯索引形态而绕过删除闸（真实行为是用索引覆盖工作区同名文件、丢弃
// 未提交改动）。同时不能因出现 "--" 无条件判删除——git restore --staged -- x
// 仍是纯索引形态，只取消暂存、不丢工作区内容，必须继续放行。
func TestGitDiscard2RestoreDoubleDashPathspec(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git restore -- -S",
			targets: []string{"-S"},
			why:     "'--' 之后的 -S 是文件名不是 --staged，真实会用索引覆盖工作区 -S 丢弃未提交改动，误当旗标会绕过删除闸",
		},
		{
			cmd:     "git restore -- --staged",
			targets: []string{"--staged"},
			why:     "'--' 之后的 --staged 是文件名不是旗标，真实会用索引覆盖工作区 --staged 丢弃未提交改动，误当旗标会绕过删除闸",
		},
		{
			cmd:     "git restore -- --worktree",
			targets: []string{"--worktree"},
			why:     "'--' 之后的 --worktree 是文件名不是旗标，restore 默认覆盖工作区，必须判删除",
		},
		{
			cmd:     "git restore -- x",
			targets: []string{"x"},
			why:     "restore -- x 无任何旗标，默认用索引覆盖工作区 x，'-' 之后的 pathspec 形态仍必须判删除",
		},
		{
			cmd:     "git restore -- .",
			targets: []string{"."},
			why:     "restore -- . 覆盖当前目录全部工作区内容，未提交改动会不可恢复丢失，必须判删除",
		},
		{
			cmd:     "git -C /repo restore -- -S",
			targets: []string{"-S"},
			why:     "全局参数前置形态下 restore 仍命中删除腿，'-' 之后的 -S 是路径名，不得漏判绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git restore --staged -- x",
			why: "restore --staged -- x 是纯索引形态（只取消暂存，不丢工作区内容），不得误判删除",
		},
		{
			cmd: "git restore -S -- x",
			why: "restore -S -- x 是纯索引形态（-S 等价 --staged，-- 截断后无工作区旗标），不得误判删除",
		},
		{
			cmd: "git restore --staged x",
			why: "restore --staged x 只取消暂存不动工作区内容，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git restore -S x",
			why: "restore -S x 是 --staged 短旗标，只改索引不丢工作区，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git restore --staged .",
			why: "restore --staged . 只把全部改动移出暂存区，不丢工作区内容，既有判定零漂移，不得误判删除",
		},
	})
}

// TestGitDiscard2RegressionNoDrift 钉住 GITDISCARD-2 修复只收紧不放松：
// restore 其余形态与 checkout/switch/gc/prune/reflog/filter-*/rm/clean/branch/rm 二进制
// 等既有判定与 0.18.80 逐字一致，避免修复把正常开发或既有删除腿判偏。
func TestGitDiscard2RegressionNoDrift(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git restore poc.py",
			targets: []string{"poc.py"},
			why:     "默认 restore 用索引覆盖工作区 poc.py，既有判定零漂移，漏判会绕过删除闸",
		},
		{
			cmd:     "git restore --worktree x",
			targets: []string{"x"},
			why:     "--worktree 明确覆盖工作区 x，既有判定零漂移，漏判会绕过删除闸",
		},
		{
			cmd:     "git restore -W x",
			targets: []string{"x"},
			why:     "-W 是 --worktree 短旗标，覆盖工作区 x，既有判定零漂移，漏判会绕过删除闸",
		},
		{
			cmd:     "git restore -SW x",
			targets: []string{"x"},
			why:     "-SW 同时含 S 与 W，worktree 覆盖生效，既有判定零漂移，必须判删除",
		},
		{
			cmd:     "git restore --source=HEAD x",
			targets: []string{"x"},
			why:     "--source 指定源码树覆盖工作区 x，既有判定零漂移，漏判会绕过删除闸",
		},
		{
			cmd:     "git checkout -- x",
			targets: []string{"x"},
			why:     "checkout -- <path> 用索引覆盖工作区 x，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git checkout .",
			targets: []string{"."},
			why:     "checkout . 覆盖当前目录全部工作区内容，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git switch -f main",
			targets: []string{"main"},
			why:     "switch -f 强制切换并丢弃工作区改动，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git gc --prune=now",
			targets: nil,
			why:     "gc --prune=now 立即清理不可达对象，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git prune",
			targets: nil,
			why:     "prune 无条件清理不可达对象，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git reflog expire",
			targets: nil,
			why:     "reflog expire 销毁找回旧提交的恢复路径，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git filter-repo --force",
			targets: nil,
			why:     "filter-repo 重写历史并移除备份引用，既有腿不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git-filter-repo",
			targets: nil,
			why:     "独立二进制 git-filter-repo 等价历史重写，既有 case 不改，漏判会绕过删除闸",
		},
		{
			cmd:     "git rm x",
			targets: []string{"x"},
			why:     "既有 rm 腿必须零漂移，漏判会让文件删除绕过删除闸",
		},
		{
			cmd:     "git clean -fd",
			targets: nil,
			why:     "既有 clean 腿必须零漂移，漏判会让未跟踪文件删除绕过删除闸",
		},
		{
			cmd:     "git branch -D f",
			targets: []string{"f"},
			why:     "既有 branch -D 腿必须零漂移，漏判会让分支删除绕过删除闸",
		},
		{
			cmd:     "rm -rf x",
			targets: []string{"x"},
			why:     "既有 rm 二进制删除腿必须零漂移，漏判会绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git checkout main",
			why: "普通切分支不丢弃已跟踪工作区改动，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git checkout -b feature-x",
			why: "checkout -b 建并切分支不丢弃工作区，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git switch main",
			why: "普通 switch 切分支不强制丢弃改动，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git gc",
			why: "常规 gc 受 gc.pruneExpire 宽限期保护，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git reflog show",
			why: "reflog show 只读查询，既有判定零漂移，不得误判删除",
		},
		{
			cmd: "git status",
			why: "git status 只读，既有非删除边界必须零漂移，误判会卡住正常查询",
		},
	})
}
