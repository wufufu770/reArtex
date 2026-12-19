package actionpolicy

import "testing"

// GITFLAG-1（0.18.79）测试：git 全局参数前置形态（git -C <path> / git -c k=v /
// git --git-dir=… / git --work-tree=… / git --namespace=…）下 argv[1] 是旗标，
// 既有删除腿只认 argv[1] == "<子命令>"，全部删除腿一起失效（删除直执行 bypass）。
// 前置块在全部 token 上找已有删除腿的子命令名并重基成 [git, <子命令>, <其余…>]
// 再递归判定，既有腿逐字复用。
//
// 实现性质（与 classify.go 前置块注释一一对应）：
//  1. 不会无限递归：重基后 rebased[1] 必为非旗标子命令名，不再进入前置块；
//     本文件正例会实际跑完分类（若无限递归会栈溢出使测试崩溃）。
//  2. 不早退：扫描未命中时继续落到既有腿；本文件负例与回归用例钉住既有判定不变。
//  3. 扫描起点 i := 2（argv[1] 已知是旗标）——多段全局参数用例
//     "git -C /repo -C /other rm x" 钉住从第 2 个 token 起扫描。
//  4. 精确性：条件腿按重基后的参数正常求值；无条件腿（rm / clean）在参数值恰好
//     等于子命令名时会产生已知且接受的误判（fail-closed）。

// TestGitDeleteGlobalFlagPrependPositive 钉住全局参数前置形态下的全部正例：
// 每条都必须识别为 delete，且目标提取与重基后既有腿逐字一致。
// 安全边界：漏判任一形态都会让真实删除绕过删除闸直执行。
func TestGitDeleteGlobalFlagPrependPositive(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git -C /repo clean -fd",
			targets: nil,
			why:     "全局参数 -C 前置后 clean 腿失效曾直执行；重基后必须判删除（无路径参数目标为 nil）",
		},
		{
			cmd:     "git -c k=v rm -rf x",
			targets: []string{"x"},
			why:     "全局参数 -c k=v 前置后 rm 腿失效曾直执行；重基后必须判删除并提取目标 x",
		},
		{
			cmd:     "git --git-dir=/x --work-tree=/y reset --hard",
			targets: nil,
			why:     "多段长全局参数前置后 reset --hard 腿失效曾直执行；重基后必须判删除",
		},
		{
			cmd:     "git -C /repo push --delete origin main",
			targets: []string{"origin", "main"},
			why:     "全局参数 -C 前置后 push --delete 腿失效曾直执行；重基后必须判删除并提取 origin/main",
		},
		{
			cmd:     "git -C /repo branch -D feat",
			targets: []string{"feat"},
			why:     "全局参数 -C 前置后 branch -D 腿失效曾直执行；重基后必须判删除并提取 feat",
		},
		{
			cmd:     "git --namespace=ns update-ref -d refs/x",
			targets: []string{"refs/x"},
			why:     "全局参数 --namespace= 前置后 update-ref -d 腿失效曾直执行；重基后必须判删除并提取 refs/x",
		},
		{
			cmd:     "git -C /repo tag -d v1",
			targets: []string{"v1"},
			why:     "全局参数 -C 前置后 tag -d 腿失效曾直执行；重基后必须判删除并提取 v1",
		},
		{
			cmd:     "git -C /repo stash drop",
			targets: nil,
			why:     "全局参数 -C 前置后 stash drop 腿失效曾直执行；重基后必须判删除",
		},
		{
			cmd:     "git -C /repo worktree remove wt",
			targets: []string{"wt"},
			why:     "全局参数 -C 前置后 worktree remove 腿失效曾直执行；重基后必须判删除并提取 wt",
		},
		{
			cmd:     "git -C /repo remote remove origin",
			targets: []string{"origin"},
			why:     "全局参数 -C 前置后 remote remove 腿失效曾直执行；重基后必须判删除并提取 origin",
		},
		{
			cmd:     "git -C /repo symbolic-ref -d HEAD",
			targets: []string{"HEAD"},
			why:     "全局参数 -C 前置后 symbolic-ref -d 腿失效曾直执行；重基后必须判删除并提取 HEAD",
		},
		{
			cmd:     "git -C /repo replace -d abc",
			targets: []string{"abc"},
			why:     "全局参数 -C 前置后 replace -d 腿失效曾直执行；重基后必须判删除并提取 abc",
		},
		{
			cmd:     "git -C /repo notes remove",
			targets: nil,
			why:     "全局参数 -C 前置后 notes remove 腿失效曾直执行；重基后必须判删除",
		},
		{
			cmd:     "git -C /repo submodule deinit x",
			targets: []string{"x"},
			why:     "全局参数 -C 前置后 submodule deinit 腿失效曾直执行；重基后必须判删除并提取 x",
		},
		{
			cmd:     "git -C /repo update-ref --stdin",
			targets: nil,
			why:     "全局参数 -C 前置后 update-ref --stdin 腿失效曾直执行；重基后必须判删除",
		},
		{
			cmd:     "git -C /repo remote set-head -d origin",
			targets: []string{"set-head", "origin"},
			why:     "全局参数 -C 前置后 remote set-head -d 腿失效曾直执行；重基后必须判删除（目标沿用既有 remote set-head 腿的 argvTargets(argv[2:]) 提取）",
		},
		{
			cmd:     "git -C /repo -C /other rm x",
			targets: []string{"x"},
			why:     "多段 -C 全局参数（扫描起点 i := 2 钉住，第一段路径 /repo 第二段旗标 -C 第二段路径 /other 之后才是 rm）必须判删除并提取 x",
		},
	})
}

// TestGitDeleteGlobalFlagPrependNegative 钉住全局参数前置形态的负例：
// 不含删除语义的形态必须仍回落普通 execute 且无删除目标。
// 安全边界：误判会触发 delete_pending 卡住 agent 并浪费人工审批。
func TestGitDeleteGlobalFlagPrependNegative(t *testing.T) {
	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git -C /repo status",
			why: "status 只读不删除，误判会卡住正常查询",
		},
		{
			cmd: "git -C /repo log --oneline",
			why: "log 只读不删除，误判会卡住正常查询",
		},
		{
			cmd: "git --version",
			why: "仅 --version 无子命令，len(argv)<3 不进前置块，必须保持 execute",
		},
		{
			cmd: "git -C /repo push origin main",
			why: "普通推送无删除旗标，重基后条件腿正常求值不得误判为删除",
		},
		{
			cmd: "git -C /repo branch",
			why: "无删除旗标的 branch 只列分支，不得误判为删除",
		},
		{
			cmd: "git -C /repo tag",
			why: "无删除旗标的 tag 只列标签，不得误判为删除",
		},
		{
			cmd: "git -C /repo stash list",
			why: "stash list 只列条目，不得误判为删除",
		},
		{
			cmd: "git -C /repo checkout main",
			why: "checkout 不在删除腿范围（GITDISCARD-1 另立），必须保持 execute",
		},
		{
			cmd: "git -C /repo diff --stat",
			why: "diff 只读不删除，不得误判为删除",
		},
		{
			cmd: "git -C /repo",
			why: "仅全局参数无子命令，未命中任何删除腿，必须保持 execute",
		},
	})

	// 精确性钉子：全局参数的值恰好等于条件型子命令名（push），重基后
	// ["git","push","status"] 无删除旗标 ⇒ 条件腿不命中 ⇒ 必须仍为 execute。
	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git -C push status",
			why: "全局参数的值等于条件型子命令名 push，但重基后没有删除旗标；条件腿正常求值不得误判为删除",
		},
	})
}

// TestGitDeleteGlobalFlagPrependPrecisionKnownMisclassification 钉住精确性钉子：
// 全局参数的值恰好等于无条件型子命令名 rm 时，重基会得到 ["git","rm","status"]，
// 无条件 rm 腿不看参数直接判删除并提取 status。
// 这是已知且接受的误判（fail-closed 方向：多等一次审批，不漏判真实删除）。
func TestGitDeleteGlobalFlagPrependPrecisionKnownMisclassification(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git -C rm status",
			targets: []string{"status"},
			why:     "已知且接受的误判：全局参数值等于无条件型子命令名 rm 时，无条件 rm 腿判删除并提取 status（fail-closed，多等一次审批，绝不漏判真实删除）",
		},
	})
}

// TestGitDeleteGlobalFlagPrependRegressionNoDrift 钉住既有形态零漂移：
// 无全局参数的既有删除/非删除形态与重基无关，结果必须逐字保持。
// 安全边界：新增前置块不得改变既有判定面；回归漂移会导致漏判或误判。
func TestGitDeleteGlobalFlagPrependRegressionNoDrift(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git rm x",
			targets: []string{"x"},
			why:     "既有 git rm x 必须零漂移判删除并提取 x",
		},
		{
			cmd:     "git clean -fd",
			targets: nil,
			why:     "既有 git clean -fd 必须零漂移判删除",
		},
		{
			cmd:     "git branch -D f",
			targets: []string{"f"},
			why:     "既有 git branch -D f 必须零漂移判删除并提取 f",
		},
		{
			cmd:     "git push --delete origin main",
			targets: []string{"origin", "main"},
			why:     "既有 git push --delete origin main 必须零漂移判删除并提取 origin/main",
		},
		{
			cmd:     "rm -rf x",
			targets: []string{"x"},
			why:     "非 git 的 rm -rf x 必须零漂移判删除并提取 x",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git status",
			why: "既有 git status 必须零漂移回落 execute",
		},
	})
}
