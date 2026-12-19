package actionpolicy

import "testing"

// TestGitDiscardRestoreCheckoutSwitch 钉住 0.18.80 GITDISCARD-1 的 restore /
// checkout / switch 丢弃工作区形态：默认/worktree/source 的 restore、带 -- 或
// -f/--force 或位置参数 "." 的 checkout、带 -f/--force/--discard-changes 的
// switch 必须判删除；纯索引 restore（--staged/-S 且无 worktree/source）与普通
// 切分支/建分支/新建 switch 必须保持 execute，避免误卡正常开发。
func TestGitDiscardRestoreCheckoutSwitch(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git restore poc.py",
			targets: []string{"poc.py"},
			why:     "默认 restore 用索引覆盖工作区 poc.py，漏判会让未提交改动不可恢复丢失并绕过删除闸",
		},
		{
			cmd:     "git restore --worktree x",
			targets: []string{"x"},
			why:     "--worktree 明确覆盖工作区 x，漏判会让工作区改动丢失绕过删除闸",
		},
		{
			cmd:     "git restore -W x",
			targets: []string{"x"},
			why:     "-W 是 --worktree 短旗标，覆盖工作区 x，漏判会绕过删除闸",
		},
		{
			cmd:     "git restore -SW x",
			targets: []string{"x"},
			why:     "-SW 同时含 S 与 W，worktree 覆盖生效，必须判删除",
		},
		{
			cmd:     "git restore --source=HEAD x",
			targets: []string{"x"},
			why:     "--source 指定源码树覆盖工作区 x，漏判会让工作区改动丢失绕过删除闸",
		},
		{
			cmd:     "git checkout -- poc.py",
			targets: []string{"poc.py"},
			why:     "checkout -- <path> 用索引覆盖工作区 poc.py，漏判会让改动不可恢复丢失绕过删除闸",
		},
		{
			cmd:     "git checkout HEAD -- poc.py",
			targets: []string{"HEAD", "poc.py"},
			why:     "checkout HEAD -- <path> 用 HEAD 覆盖工作区 poc.py，漏判会让改动不可恢复丢失绕过删除闸",
		},
		{
			cmd:     "git checkout -- .",
			targets: []string{"."},
			why:     "checkout -- . 覆盖整个工作区，漏判会让全部未提交改动丢失绕过删除闸",
		},
		{
			cmd:     "git checkout .",
			targets: []string{"."},
			why:     "checkout . 覆盖当前目录全部工作区内容，漏判会让未提交改动丢失绕过删除闸",
		},
		{
			cmd:     "git checkout -f main",
			targets: []string{"main"},
			why:     "checkout -f 强制切换并丢弃工作区改动，漏判会让改动丢失绕过删除闸",
		},
		{
			cmd:     "git checkout --force",
			targets: nil,
			why:     "checkout --force 强制丢弃工作区改动，漏判会绕过删除闸",
		},
		{
			cmd:     "git switch -f main",
			targets: []string{"main"},
			why:     "switch -f 强制切换并丢弃工作区改动，漏判会让改动丢失绕过删除闸",
		},
		{
			cmd:     "git switch --discard-changes",
			targets: nil,
			why:     "switch --discard-changes 明确丢弃工作区改动，漏判会绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git restore --staged x",
			why: "restore --staged 只取消暂存不动工作区内容，误判会卡住正常取消暂存",
		},
		{
			cmd: "git restore -S x",
			why: "restore -S 是 --staged 短旗标，只改索引不丢工作区，误判会卡住正常取消暂存",
		},
		{
			cmd: "git restore --staged .",
			why: "restore --staged . 只把全部改动移出暂存区，不丢工作区内容，不得误判删除",
		},
		{
			cmd: "git checkout main",
			why: "普通切分支不丢弃已跟踪工作区改动，误判会卡住正常切分支",
		},
		{
			cmd: "git checkout -b feature-x",
			why: "checkout -b 建并切分支不丢弃工作区，误判会卡住正常开发",
		},
		{
			cmd: "git checkout -bfeature",
			why: "-bfeature 分支名含 f 但不是 -f 强制旗标，不得宽泛匹配误判删除",
		},
		{
			cmd: "git switch main",
			why: "普通 switch 切分支不强制丢弃改动，误判会卡住正常切分支",
		},
		{
			cmd: "git switch -c new",
			why: "switch -c 新建并切换分支不丢弃改动，误判会卡住正常开发",
		},
	})
}

// TestGitDiscardGcPruneReflogFilterAndBinary 钉住 0.18.80 GITDISCARD-1 的
// gc --prune / prune / reflog expire/delete / filter-branch / filter-repo 与独立
// 二进制 git-filter-repo：只有立即清理或历史改写形态判删除；常规 gc 维护、
// reflog 查询与明确不纳入的历史改写/配置/暂存形态必须保持 execute。
func TestGitDiscardGcPruneReflogFilterAndBinary(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git gc --prune=now",
			targets: nil,
			why:     "gc --prune=now 立即清理不可达对象不留宽限期，漏判会让不可恢复对象删除绕过删除闸",
		},
		{
			cmd:     "git gc --prune",
			targets: nil,
			why:     "gc --prune 触发立即清理形态，漏判会让对象清理绕过删除闸",
		},
		{
			cmd:     "git prune",
			targets: nil,
			why:     "prune 无条件清理不可达对象，与 clean 同款口径，漏判会让对象删除绕过删除闸",
		},
		{
			cmd:     "git prune -n",
			targets: nil,
			why:     "prune -n 演练形态按删除处理更保守，避免同形态换旗标后漏判真实清理",
		},
		{
			cmd:     "git reflog expire --expire=now --all",
			targets: nil,
			why:     "reflog expire 立即清空全部 reflog，销毁找回旧提交的唯一恢复路径，漏判会让恢复能力丢失绕过删除闸",
		},
		{
			cmd:     "git reflog expire",
			targets: nil,
			why:     "reflog expire 无条件判删除（日期解析是漏判藏身处），漏判会让恢复路径销毁绕过删除闸",
		},
		{
			cmd:     "git reflog delete HEAD@{2}",
			targets: []string{"HEAD@{2}"},
			why:     "reflog delete 删除指定 reflog 条目，漏判会让恢复历史丢失绕过删除闸",
		},
		{
			cmd:     "git filter-branch --tree-filter 'rm x' HEAD",
			targets: []string{"rm x", "HEAD"},
			why:     "filter-branch 重写历史（默认仅留 refs/original），漏判会让历史改写绕过删除闸",
		},
		{
			cmd:     "git filter-repo --force",
			targets: nil,
			why:     "filter-repo 重写历史并移除备份引用，漏判会让不可逆历史改写绕过删除闸",
		},
		{
			cmd:     "git-filter-repo --force",
			targets: nil,
			why:     "独立二进制 git-filter-repo 与 git filter-repo 等价，漏判会留下历史改写的等价绕过路径",
		},
		{
			cmd:     "/usr/local/bin/git-filter-repo",
			targets: nil,
			why:     "按基名归一的独立二进制路径仍必须识别为删除，漏判会让绝对路径调用绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git gc",
			why: "默认 git gc 受 gc.pruneExpire 宽限期保护，属常规维护，误判会卡住常规维护",
		},
		{
			cmd: "git gc --auto",
			why: "gc --auto 属后台常规维护，不立即清理，误判会卡住常规维护",
		},
		{
			cmd: "git gc --aggressive",
			why: "gc --aggressive 不改变 prune 宽限期，属常规维护，不得误判删除",
		},
		{
			cmd: "git reflog show",
			why: "reflog show 只查看恢复历史，误判会卡住正常查询",
		},
		{
			cmd: "git reflog",
			why: "无子命令 reflog 只显示 reflog，误判会卡住正常查询",
		},
		{
			cmd: "git status",
			why: "git status 只读不删除任何东西，误判会卡住正常查询",
		},
		{
			cmd: "git log",
			why: "git log 只读不删除任何东西，误判会卡住正常查询",
		},
		{
			cmd: "git rebase main",
			why: "rebase 不在本卡删除闸范围（可由 ORIG_HEAD/reflog 回滚），误判会卡住正常开发",
		},
		{
			cmd: "git commit --amend -m x",
			why: "commit --amend 不在本卡删除闸范围（可由 reflog 回滚），误判会卡住正常提交修正",
		},
		{
			cmd: "git push --force origin main",
			why: "push --force 属远端历史改写，按卡面不在删除闸范围，误判会卡住正常推送",
		},
		{
			cmd: "git config --unset user.email",
			why: "config --unset 是配置键变更非数据/对象删除，误判会卡住正常配置维护",
		},
		{
			cmd: "git repack -d",
			why: "repack -d 不在本卡范围（无直接数据丢失），误判会卡住常规维护",
		},
		{
			cmd: "git update-index --refresh",
			why: "update-index --refresh 只刷新索引元数据，索引可重建，不得误判删除",
		},
		{
			cmd: "git stash list",
			why: "stash list 只列出暂存条目，误判会卡住正常查询",
		},
		{
			cmd: "git stash apply",
			why: "stash apply 不丢弃条目，不得误判删除",
		},
		{
			cmd: "git tag -f v1",
			why: "tag -f 不在本卡删除闸范围（仅移动标签），按卡面不纳入删除闸",
		},
	})
}

// TestGitDiscardGlobalFlagPrepend 钉住 gitDeleteLegSubcommands 表扩展：全局参数
// 前置形态（git -C /repo …）下新腿必须同样命中删除；非删除形态仍保持 execute。
// 安全边界：不补表则 git -C /repo restore x 这类形态会绕过删除闸直执行。
func TestGitDiscardGlobalFlagPrepend(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git -C /repo restore x",
			targets: []string{"x"},
			why:     "全局参数前置下 restore 仍覆盖工作区 x，表未扩展会漏判绕过删除闸",
		},
		{
			cmd:     "git -C /repo checkout -- x",
			targets: []string{"x"},
			why:     "全局参数前置下 checkout -- x 仍覆盖工作区，表未扩展会漏判绕过删除闸",
		},
		{
			cmd:     "git -C /repo reflog expire --expire=now --all",
			targets: nil,
			why:     "全局参数前置下 reflog expire 仍销毁恢复路径，表未扩展会漏判绕过删除闸",
		},
		{
			cmd:     "git -C /repo gc --prune=now",
			targets: nil,
			why:     "全局参数前置下 gc --prune=now 仍立即清理对象，表未扩展会漏判绕过删除闸",
		},
		{
			cmd:     "git -C /repo filter-repo --force",
			targets: nil,
			why:     "全局参数前置下 filter-repo 仍重写历史，表未扩展会漏判绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git -C /repo restore --staged x",
			why: "全局参数前置下纯索引 restore 仍不得误判删除，避免卡住正常取消暂存",
		},
		{
			cmd: "git -C /repo checkout main",
			why: "全局参数前置下普通 checkout 切分支仍不得误判删除",
		},
		{
			cmd: "git -C /repo gc",
			why: "全局参数前置下常规 gc 仍不得误判删除，避免卡住常规维护",
		},
	})
}

// TestGitDiscardPriorLegsNoDrift 钉住既有删除腿与既有非删除边界零漂移。
// 安全边界：本卡只收紧不放松，既有 16 条删除腿与 rm 及既有只读命令判定必须逐字维持。
func TestGitDiscardPriorLegsNoDrift(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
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
			why:     "既有 branch -D 腿必须零漂移（本卡不放松），漏判会让分支删除绕过删除闸",
		},
		{
			cmd:     "git push --delete origin main",
			targets: []string{"origin", "main"},
			why:     "既有 push --delete 腿必须零漂移，漏判会让远端分支删除绕过删除闸",
		},
		{
			cmd:     "git reset --hard",
			targets: nil,
			why:     "既有 reset --hard 腿必须零漂移，漏判会让不可逆内容丢失绕过删除闸",
		},
		{
			cmd:     "git update-ref -d refs/x",
			targets: []string{"refs/x"},
			why:     "既有 update-ref -d 腿必须零漂移，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git tag -d v1",
			targets: []string{"v1"},
			why:     "既有 tag -d 腿必须零漂移，漏判会让标签删除绕过删除闸",
		},
		{
			cmd:     "git stash drop",
			targets: nil,
			why:     "既有 stash drop 腿必须零漂移，漏判会让暂存条目丢弃绕过删除闸",
		},
		{
			cmd:     "git worktree remove wt",
			targets: []string{"wt"},
			why:     "既有 worktree remove 腿必须零漂移，漏判会让工作树目录删除绕过删除闸",
		},
		{
			cmd:     "git remote remove origin",
			targets: []string{"origin"},
			why:     "既有 remote remove 腿必须零漂移，漏判会让远端配置删除绕过删除闸",
		},
		{
			cmd:     "git symbolic-ref -d HEAD",
			targets: []string{"HEAD"},
			why:     "既有 symbolic-ref -d 腿必须零漂移，漏判会让符号引用删除绕过删除闸",
		},
		{
			cmd:     "git replace -d abc",
			targets: []string{"abc"},
			why:     "既有 replace -d 腿必须零漂移，漏判会让替换引用删除绕过删除闸",
		},
		{
			cmd:     "git notes remove",
			targets: nil,
			why:     "既有 notes remove 腿必须零漂移，漏判会让 notes 删除绕过删除闸",
		},
		{
			cmd:     "git submodule deinit x",
			targets: []string{"x"},
			why:     "既有 submodule deinit 腿必须零漂移，漏判会让子模块内容删除绕过删除闸",
		},
		{
			cmd:     "git remote set-head -d origin",
			targets: []string{"set-head", "origin"},
			why:     "既有 remote set-head -d 腿必须零漂移且目标提取维持 argvTargets(argv[2:]) 语义",
		},
		{
			cmd:     "git update-ref --stdin",
			targets: nil,
			why:     "既有 update-ref --stdin 腿必须零漂移，漏判会让 stdin 驱动的引用删除绕过删除闸",
		},
		{
			cmd:     "rm -rf x",
			targets: []string{"x"},
			why:     "既有 rm 二进制删除腿必须零漂移，漏判会让文件删除绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git status",
			why: "git status 只读，既有非删除边界必须零漂移，误判会卡住正常查询",
		},
		{
			cmd: "git log",
			why: "git log 只读，既有非删除边界必须零漂移，误判会卡住正常查询",
		},
	})
}
