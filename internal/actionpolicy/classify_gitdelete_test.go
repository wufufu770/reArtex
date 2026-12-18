package actionpolicy

import (
	"encoding/json"
	"reflect"
	"testing"
)

func classifyGitDeleteShell(t *testing.T, cmd string) (ActionClass, []string, error) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatalf("构造 shell 载荷失败 %q: %v", cmd, err)
	}
	return ClassifyAction(ToolMeta{Name: "bash", Effect: EffectExecute}, payload)
}

type gitDeleteCase struct {
	cmd     string
	targets []string
	why     string
}

func assertGitDeleteCases(t *testing.T, cases []gitDeleteCase) {
	t.Helper()
	for _, tc := range cases {
		cls, ts, err := classifyGitDeleteShell(t, tc.cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=%s；分类不应报错 err=%v", tc.cmd, tc.why, err)
		}
		if cls != ActionDelete {
			t.Fatalf("%q: 安全边界=%s；必须识别为 delete，got %s（漏判真实删除会绕过删除闸直执行）", tc.cmd, tc.why, cls)
		}
		if !reflect.DeepEqual(ts, tc.targets) {
			t.Fatalf("%q: 安全边界=%s；目标提取必须为 %v，got=%v（目标漂移会让删除审批指向错误对象）", tc.cmd, tc.why, tc.targets, ts)
		}
	}
}

type gitNonDeleteCase struct {
	cmd string
	why string
}

func assertGitNonDeleteCases(t *testing.T, cases []gitNonDeleteCase) {
	t.Helper()
	for _, tc := range cases {
		cls, ts, err := classifyGitDeleteShell(t, tc.cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=%s；分类不应报错 err=%v", tc.cmd, tc.why, err)
		}
		if cls == ActionDelete {
			t.Fatalf("%q: 安全边界=%s；不得误判为 delete（误判会触发 delete_pending 卡住 agent 并浪费人工审批），got %s", tc.cmd, tc.why, cls)
		}
		if cls != ActionExec || ts != nil {
			t.Fatalf("%q: 安全边界=%s；应回落普通 execute 且无删除目标，got cls=%s ts=%v", tc.cmd, tc.why, cls, ts)
		}
	}
}

// TestGitDeleteRmAndCleanUnconditional 钉住 git rm / git clean 无条件判删除。
// 安全边界：rm 从工作区与索引移除文件（--cached 只移除索引仍是删除跟踪状态）；
// clean 真删未跟踪文件，是否需 -f 取决于 clean.requireForce 配置（可被设为 false）。
// 遗漏任一形态都会让真实删除绕过删除闸直执行；演练形态按删除处理更保守。
func TestGitDeleteRmAndCleanUnconditional(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git rm old.txt",
			targets: []string{"old.txt"},
			why:     "git rm 从工作区与索引删除 old.txt，漏判会让文件删除绕过删除闸直执行",
		},
		{
			cmd:     "git rm -r --cached dir",
			targets: []string{"dir"},
			why:     "--cached 只从索引移除 dir 仍是删除跟踪状态，漏判会让取消跟踪绕过删除闸",
		},
		{
			cmd:     "git rm -n tracked.go",
			targets: []string{"tracked.go"},
			why:     "-n 演练形态按删除处理更保守，避免同形态换旗标后漏判真实删除",
		},
		{
			cmd:     "git clean -fd",
			targets: nil,
			why:     "git clean -fd 真删未跟踪文件（无路径参数），漏判会让批量未跟踪文件删除绕过删除闸直执行",
		},
		{
			cmd:     "git clean -fdx artifacts/",
			targets: []string{"artifacts/"},
			why:     "git clean -fdx artifacts/ 真删 artifacts/ 下的未跟踪文件，漏判会绕过删除闸",
		},
		{
			cmd:     "git clean -n",
			targets: nil,
			why:     "-n 演练形态按删除处理更保守，避免配置/旗标变化后漏判真实删除",
		},
	})
}

// TestGitDeletePush 钉住 git push 的删除形态与硬约束负例。
// 安全边界：-d/--delete、--prune/--mirror、以及空源 refspec（:branch）会删除远端 ref，
// 漏判会让远端分支/标签删除绕过删除闸；普通推送必须仍为非删除，误判会卡住正常推送。
func TestGitDeletePush(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git push --delete origin feat",
			targets: []string{"origin", "feat"},
			why:     "--delete 删除远端分支 feat，漏判会让远端删除绕过删除闸直执行",
		},
		{
			cmd:     "git push -d origin feat",
			targets: []string{"origin", "feat"},
			why:     "-d 等价于 --delete，漏判会让远端分支删除绕过删除闸",
		},
		{
			cmd:     "git push --del origin feat",
			targets: []string{"origin", "feat"},
			why:     "--del 是 --delete 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
		{
			cmd:     "git push origin :feat",
			targets: []string{"origin", ":feat"},
			why:     "空源 refspec :feat 删除远端分支，漏判会让远端删除绕过删除闸直执行",
		},
		{
			cmd:     "git push origin :refs/heads/x",
			targets: []string{"origin", ":refs/heads/x"},
			why:     "空源 refspec :refs/heads/x 删除远端 ref，漏判会让远端删除绕过删除闸",
		},
		{
			cmd:     "git push --prune origin",
			targets: []string{"origin"},
			why:     "--prune 删除远端已不存在的跟踪 ref，漏判会让批量远端删除绕过删除闸",
		},
		{
			cmd:     "git push --mirror origin",
			targets: []string{"origin"},
			why:     "--mirror 强制同步并删除远端多余 ref，漏判会让批量远端删除绕过删除闸",
		},
		{
			cmd:     "git push --pru origin",
			targets: []string{"origin"},
			why:     "--pru 是 --prune 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git push",
			why: "无参数 push 不删除任何远端 ref，误判会触发 delete_pending 浪费人工审批",
		},
		{
			cmd: "git push origin main",
			why: "既有测试钉住普通 push 必须为非删除，误判会把正常推送卡进删除审批",
		},
		{
			cmd: "git push -f origin main",
			why: "-f 是强制推送但不删除远端 ref，误判会卡住正常强制推送",
		},
		{
			cmd: "git push --force origin main",
			why: "--force 是强制推送但不删除远端 ref，误判会卡住正常强制推送",
		},
		{
			cmd: "git push origin HEAD:refs/heads/x",
			why: "非空源 refspec（HEAD:...）更新远端 ref 而非删除，误判会卡住正常推送",
		},
		{
			cmd: "git push --set-upstream origin feat",
			why: "--set-upstream 只设置上游跟踪不删除 ref，误判会卡住正常推送",
		},
	})
}

// TestGitDeleteUpdateRefAndTag 钉住 git update-ref / git tag 的删除形态。
// 安全边界：update-ref -d/--delete 与 tag -d/-D/--delete 直接删除引用/标签，
// 漏判会让引用删除绕过删除闸；非删除更新与创建/列标签必须仍为非删除。
func TestGitDeleteUpdateRefAndTag(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git update-ref -d refs/heads/feat",
			targets: []string{"refs/heads/feat"},
			why:     "update-ref -d 直接删除引用 refs/heads/feat，漏判会让引用删除绕过删除闸直执行",
		},
		{
			cmd:     "git update-ref --delete refs/heads/feat",
			targets: []string{"refs/heads/feat"},
			why:     "update-ref --delete 直接删除引用，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git update-ref --del refs/heads/feat",
			targets: []string{"refs/heads/feat"},
			why:     "--del 是 --delete 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
		{
			cmd:     "git tag -d v1.0",
			targets: []string{"v1.0"},
			why:     "tag -d 删除标签 v1.0，漏判会让标签删除绕过删除闸直执行",
		},
		{
			cmd:     "git tag -D v1.0",
			targets: []string{"v1.0"},
			why:     "tag -D 强制删除标签 v1.0，漏判会让标签删除绕过删除闸",
		},
		{
			cmd:     "git tag --delete v1.0",
			targets: []string{"v1.0"},
			why:     "tag --delete 删除标签 v1.0，漏判会让标签删除绕过删除闸",
		},
		{
			cmd:     "git tag --del v1.0",
			targets: []string{"v1.0"},
			why:     "--del 是 --delete 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git update-ref refs/heads/x 0123456789abcdef0123456789abcdef01234567",
			why: "无 -d 的 update-ref 只更新引用而非删除，误判会卡住正常引用更新",
		},
		{
			cmd: "git tag v1.0",
			why: "无删除旗标的 tag 只创建标签，误判会卡住正常打标签",
		},
		{
			cmd: "git tag -a v1.0 -m x",
			why: "带注释创建标签不删除任何东西，误判会卡住正常打标签",
		},
		{
			cmd: "git tag -l",
			why: "-l 只列出标签不删除任何东西，误判会卡住查询标签",
		},
	})
}

// TestGitDeleteStashWorktreeRemote 钉住 git stash / worktree / remote 的子命令删除形态。
// 安全边界：drop/clear/pop、remove/prune 与 remote remove/rm/prune 都会真实丢弃或删除
// 本地内容/配置/远端跟踪分支，漏判会让这些删除绕过删除闸；非删除子命令必须保持 execute。
func TestGitDeleteStashWorktreeRemote(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git stash drop stash@{0}",
			targets: []string{"stash@{0}"},
			why:     "stash drop 丢弃 stash@{0} 条目，漏判会让已暂存内容丢失绕过删除闸",
		},
		{
			cmd:     "git stash clear",
			targets: nil,
			why:     "stash clear 清空全部 stash 条目，漏判会让批量暂存内容丢失绕过删除闸",
		},
		{
			cmd:     "git stash pop",
			targets: nil,
			why:     "stash pop 应用并丢弃该 stash 条目，漏判会让条目丢弃绕过删除闸",
		},
		{
			cmd:     "git worktree remove ../wt",
			targets: []string{"../wt"},
			why:     "worktree remove 删除工作树目录 ../wt，漏判会让目录删除绕过删除闸直执行",
		},
		{
			cmd:     "git worktree prune",
			targets: nil,
			why:     "worktree prune 清理失效工作树元数据，漏判会让元数据删除绕过删除闸",
		},
		{
			cmd:     "git remote remove origin",
			targets: []string{"origin"},
			why:     "remote remove 删除远端配置 origin，漏判会让远端配置删除绕过删除闸",
		},
		{
			cmd:     "git remote rm origin",
			targets: []string{"origin"},
			why:     "remote rm 是 remove 的别名，漏判会让远端配置删除绕过删除闸",
		},
		{
			cmd:     "git remote prune origin",
			targets: []string{"origin"},
			why:     "remote prune 删除失效远端跟踪分支，漏判会让批量引用删除绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git stash",
			why: "无子命令的 stash 不丢弃已有条目，误判会卡住正常暂存",
		},
		{
			cmd: "git stash list",
			why: "stash list 只列出条目，误判会卡住正常查询",
		},
		{
			cmd: "git stash show",
			why: "stash show 只查看差异，误判会卡住正常查询",
		},
		{
			cmd: "git stash apply",
			why: "stash apply 不丢弃条目，误判会卡住正常应用暂存",
		},
		{
			cmd: "git stash save x",
			why: "stash save 只保存暂存，误判会卡住正常暂存",
		},
		{
			cmd: "git stash push x",
			why: "stash push 只保存暂存，误判会卡住正常暂存",
		},
		{
			cmd: "git stash branch b",
			why: "stash branch 基于暂存建分支（不删分支），误判会卡住正常操作",
		},
		{
			cmd: "git worktree list",
			why: "worktree list 只列出工作树，误判会卡住正常查询",
		},
		{
			cmd: "git worktree add ../x",
			why: "worktree add 只新增工作树，误判会卡住正常操作",
		},
		{
			cmd: "git remote",
			why: "无子命令的 remote 只列出远端，误判会卡住正常查询",
		},
		{
			cmd: "git remote -v",
			why: "remote -v 只列出远端及 URL，误判会卡住正常查询",
		},
		{
			cmd: "git remote add o url",
			why: "remote add 只新增远端配置，误判会卡住正常操作",
		},
	})
}

// TestGitDeleteResetHard 钉住 git reset --hard 及其缩写删除形态。
// 安全边界：reset --hard 销毁未提交的工作区与索引内容，漏判会让不可逆内容丢失绕过
// 删除闸；soft/mixed/默认重置与无参数 reset 不销毁工作区内容，必须保持非删除。
func TestGitDeleteResetHard(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git reset --hard HEAD~1",
			targets: []string{"HEAD~1"},
			why:     "reset --hard HEAD~1 销毁未提交工作区与索引内容，漏判会让不可逆内容丢失绕过删除闸",
		},
		{
			cmd:     "git reset --hard",
			targets: nil,
			why:     "无目标 reset --hard 同样销毁未提交工作区与索引内容，漏判会让内容丢失绕过删除闸",
		},
		{
			cmd:     "git reset --har HEAD",
			targets: []string{"HEAD"},
			why:     "--har 是 --hard 的合法唯一前缀缩写，漏判会让缩写形态触发不可逆内容丢失而不进审批",
		},
		{
			cmd:     "git reset --ha",
			targets: nil,
			why:     "--ha 是 --hard 的合法唯一前缀缩写，漏判会让缩写形态触发不可逆内容丢失而不进审批",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git reset",
			why: "无参数 reset 不销毁工作区内容，误判会卡住正常重置",
		},
		{
			cmd: "git reset --soft HEAD~1",
			why: "--soft 保留工作区与索引内容，误判会卡住正常回退提交",
		},
		{
			cmd: "git reset --mixed HEAD~1",
			why: "--mixed 保留工作区内容，误判会卡住正常取消暂存",
		},
		{
			cmd: "git reset HEAD~1",
			why: "默认 mixed 重置保留工作区内容，误判会卡住正常取消暂存",
		},
	})
}

// TestGitDeleteExistingBranchLegAndBoundaryNoDrift 钉住既有 branch 腿与边界形态零漂移。
// 安全边界：新增子命令腿只收紧不放松，既有 branch 的 -D/--merged 判定与 git status、
// git push origin main 等既有非删除边界必须逐字维持，漂移会导致漏判或误判。
func TestGitDeleteExistingBranchLegAndBoundaryNoDrift(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git branch -D feat",
			targets: []string{"feat"},
			why:     "既有 branch 短旗标删除腿必须零漂移，漏判会让分支删除绕过删除闸",
		},
		{
			cmd:     "git branch --delete feat",
			targets: []string{"feat"},
			why:     "既有 branch 长旗标删除腿必须零漂移，漏判会让分支删除绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git branch --merged",
			why: "既有断言钉住 --merged 不删除任何分支，误判会触发 delete_pending 浪费人工审批",
		},
		{
			cmd: "git branch -m old new",
			why: "既有断言钉住 -m 是重命名不是删除，误判会卡住正常重命名",
		},
		{
			cmd: "git status",
			why: "git status 只读不删除任何东西，误判会卡住正常查询",
		},
		{
			cmd: "git push origin main",
			why: "既有测试钉住普通 push 必须为非删除，误判会把正常推送卡进删除审批",
		},
	})
}
