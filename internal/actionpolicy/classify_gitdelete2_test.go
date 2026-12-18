package actionpolicy

import (
	"reflect"
	"testing"
)

// TestGitDeleteUpdateRefStdin 钉住 git update-ref --stdin 一律判删除。
// 安全边界：--stdin 形态下是否删除取决于 stdin 内容（"delete <ref>" 行），
// argv 根本判不出是否删除，漏判会让 stdin 驱动的引用删除绕过删除闸直执行；
// 按删除处理是唯一不漏判的保守选择（fail-closed）。
func TestGitDeleteUpdateRefStdin(t *testing.T) {
	cases := []gitDeleteCase{
		{
			cmd:     "git update-ref --stdin",
			targets: nil,
			why:     "update-ref --stdin 可经 stdin 执行 delete <ref>，argv 不可判定，漏判会让引用删除绕过删除闸直执行",
		},
		{
			cmd:     "git update-ref --stdin --no-deref",
			targets: nil,
			why:     "update-ref --stdin 与 --no-deref 组合仍可经 stdin 删除引用，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git update-ref --std refs/heads/x",
			targets: []string{"refs/heads/x"},
			why:     "--std 是 --stdin 的合法唯一前缀缩写，漏判会让缩写形态经 stdin 删除引用绕过删除闸",
		},
	}
	for _, tc := range cases {
		cls, ts, err := classifyGitDeleteShell(t, tc.cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=%s；分类不应报错 err=%v", tc.cmd, tc.why, err)
		}
		if cls != ActionDelete {
			t.Fatalf("%q: 安全边界=%s；必须识别为 delete，got %s（漏判 stdin 引用删除会绕过删除闸直执行）", tc.cmd, tc.why, cls)
		}
		if !reflect.DeepEqual(ts, tc.targets) {
			t.Fatalf("%q: 安全边界=%s；目标提取必须为 %v，got=%v（目标漂移会让删除审批指向错误对象）", tc.cmd, tc.why, tc.targets, ts)
		}
	}

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git update-ref refs/heads/x 0123456789abcdef0123456789abcdef01234567",
			why: "既有断言钉住无 -d/--stdin 的 update-ref 只更新引用，误判会卡住正常引用更新",
		},
		{
			cmd: "git update-ref --no-deref refs/heads/x 0123456789abcdef0123456789abcdef01234567",
			why: "--no-deref 不是 --stdin/--delete，只更新引用不删除，误判会卡住正常引用更新",
		},
	})
}

// TestGitDeleteSymbolicRef 钉住 git symbolic-ref 的删除形态。
// 安全边界：-d/--delete 删除符号引用，漏判会让符号引用删除绕过删除闸；
// 普通 symbolic-ref 读写不得误判，否则会卡住正常符号引用操作。
func TestGitDeleteSymbolicRef(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git symbolic-ref -d refs/heads/feat",
			targets: []string{"refs/heads/feat"},
			why:     "symbolic-ref -d 删除符号引用 refs/heads/feat，漏判会让引用删除绕过删除闸直执行",
		},
		{
			cmd:     "git symbolic-ref --delete HEAD",
			targets: []string{"HEAD"},
			why:     "symbolic-ref --delete 删除符号引用 HEAD，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git symbolic-ref --del refs/heads/feat",
			targets: []string{"refs/heads/feat"},
			why:     "--del 是 --delete 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git symbolic-ref HEAD refs/heads/main",
			why: "无删除旗标的 symbolic-ref 只设置符号引用目标，误判会卡住正常引用设置",
		},
		{
			cmd: "git symbolic-ref --short HEAD",
			why: "--short 只读取并缩短符号引用，误判会卡住正常查询",
		},
	})
}

// TestGitDeleteReplace 钉住 git replace 的删除形态。
// 安全边界：-d/-D/--delete 删除 replace 引用，漏判会让删除替换对象绕过删除闸；
// 建立替换与列出现有替换不删除任何东西，必须保持非删除。
func TestGitDeleteReplace(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git replace -d 1234567",
			targets: []string{"1234567"},
			why:     "replace -d 删除对象 1234567 的 replace 引用，漏判会让引用删除绕过删除闸直执行",
		},
		{
			cmd:     "git replace -D 1234567",
			targets: []string{"1234567"},
			why:     "replace -D 强制删除 replace 引用，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git replace --delete abcdef1",
			targets: []string{"abcdef1"},
			why:     "replace --delete 删除 replace 引用，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git replace --del abcdef1",
			targets: []string{"abcdef1"},
			why:     "--del 是 --delete 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git replace 1111111 2222222",
			why: "无删除旗标的 replace 只创建替换引用，误判会卡住正常替换",
		},
		{
			cmd: "git replace -l",
			why: "-l 只列出替换引用，误判会卡住正常查询",
		},
		{
			cmd: "git replace --list",
			why: "--list 只列出替换引用，误判会卡住正常查询",
		},
	})
}

// TestGitDeleteNotes 钉住 git notes 的删除子命令。
// 安全边界：notes remove/prune 直接删除依附于对象的 notes，漏判会让 notes 删除
// 绕过删除闸；非删除 notes 子命令必须保持 execute。
func TestGitDeleteNotes(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git notes remove 1234567",
			targets: []string{"1234567"},
			why:     "notes remove 删除对象 1234567 的 notes，漏判会让 notes 删除绕过删除闸直执行",
		},
		{
			cmd:     "git notes prune",
			targets: nil,
			why:     "notes prune 清理无对象可依附的 notes，漏判会让批量 notes 删除绕过删除闸",
		},
		{
			cmd:     "git notes remove HEAD",
			targets: []string{"HEAD"},
			why:     "notes remove HEAD 删除 HEAD 对象上的 notes，漏判会让 notes 删除绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git notes",
			why: "无子命令的 notes 只列出 notes，误判会卡住正常查询",
		},
		{
			cmd: "git notes list",
			why: "notes list 只列出 notes，误判会卡住正常查询",
		},
		{
			cmd: "git notes add -m x",
			why: "notes add 只新增 notes，误判会卡住正常添加",
		},
		{
			cmd: "git notes show",
			why: "notes show 只查看 notes，误判会卡住正常查询",
		},
		{
			cmd: "git notes copy",
			why: "notes copy 只复制 notes，误判会卡住正常操作",
		},
	})
}

// TestGitDeleteSubmodule 钉住 git submodule 的删除子命令。
// 安全边界：submodule deinit 移除子模块工作区内容并卸载配置，漏判会让子模块内容
// 删除绕过删除闸；其它 submodule 子命令必须保持 execute。
func TestGitDeleteSubmodule(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git submodule deinit sub",
			targets: []string{"sub"},
			why:     "submodule deinit sub 移除子模块 sub 工作区内容，漏判会让内容删除绕过删除闸直执行",
		},
		{
			cmd:     "git submodule deinit --all",
			targets: nil,
			why:     "submodule deinit --all 移除全部子模块工作区内容，漏判会让批量内容删除绕过删除闸",
		},
		{
			cmd:     "git submodule deinit -f libs/foo",
			targets: []string{"libs/foo"},
			why:     "submodule deinit -f libs/foo 强制移除子模块工作区，漏判会让内容删除绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git submodule",
			why: "无子命令的 submodule 只列出子模块，误判会卡住正常查询",
		},
		{
			cmd: "git submodule status",
			why: "submodule status 只查询状态，误判会卡住正常查询",
		},
		{
			cmd: "git submodule update --init",
			why: "submodule update --init 只初始化和检出子模块，误判会卡住正常操作",
		},
		{
			cmd: "git submodule add https://example.com/x.git path",
			why: "submodule add 只新增子模块，误判会卡住正常操作",
		},
		{
			cmd: "git submodule sync",
			why: "submodule sync 只同步 URL 配置，误判会卡住正常操作",
		},
	})
}

// TestGitDeleteRemoteSetHead 钉住 git remote set-head 的删除形态。
// 安全边界：set-head -d/-D/--delete 删除远端 HEAD 引用，漏判会让远端 HEAD 删除
// 绕过删除闸；设置远端 HEAD 的普通形态必须保持 execute。
func TestGitDeleteRemoteSetHead(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git remote set-head origin -d",
			targets: []string{"set-head", "origin"},
			why:     "remote set-head origin -d 删除远端 origin 的 HEAD 引用，漏判会让引用删除绕过删除闸直执行",
		},
		{
			cmd:     "git remote set-head origin -D",
			targets: []string{"set-head", "origin"},
			why:     "remote set-head origin -D 删除远端 HEAD 引用，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git remote set-head origin --delete",
			targets: []string{"set-head", "origin"},
			why:     "remote set-head --delete 删除远端 HEAD 引用，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git remote set-head origin --del",
			targets: []string{"set-head", "origin"},
			why:     "--del 是 --delete 的合法唯一前缀缩写，漏判会让缩写形态绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git remote set-head origin main",
			why: "无删除旗标的 set-head 只设置远端 HEAD 指向 main，误判会卡住正常操作",
		},
		{
			cmd: "git remote set-head origin -a",
			why: "-a 自动探测并设置远端 HEAD，不删除任何引用，误判会卡住正常操作",
		},
	})
}

// TestGitDelete2PriorLegsNoDrift 钉住 0.18.74 九条腿与既有 branch 腿零漂移。
// 安全边界：0.18.75 新腿只收紧不放松，既有 branch 腿与 0.18.74 九条子命令腿的
// 正负判定与目标提取必须逐字维持，漂移会导致真实删除漏判或正常操作被误判。
func TestGitDelete2PriorLegsNoDrift(t *testing.T) {
	assertGitDeleteCases(t, []gitDeleteCase{
		{
			cmd:     "git rm old.txt",
			targets: []string{"old.txt"},
			why:     "0.18.74 rm 腿必须零漂移，漏判会让文件删除绕过删除闸直执行",
		},
		{
			cmd:     "git clean -fd",
			targets: nil,
			why:     "0.18.74 clean 腿必须零漂移，漏判会让未跟踪文件删除绕过删除闸",
		},
		{
			cmd:     "git push --delete origin feat",
			targets: []string{"origin", "feat"},
			why:     "0.18.74 push 腿必须零漂移，漏判会让远端分支删除绕过删除闸",
		},
		{
			cmd:     "git update-ref -d refs/heads/feat",
			targets: []string{"refs/heads/feat"},
			why:     "0.18.74 update-ref -d 腿必须零漂移，漏判会让引用删除绕过删除闸",
		},
		{
			cmd:     "git tag -d v1.0",
			targets: []string{"v1.0"},
			why:     "0.18.74 tag 腿必须零漂移，漏判会让标签删除绕过删除闸",
		},
		{
			cmd:     "git stash drop stash@{0}",
			targets: []string{"stash@{0}"},
			why:     "0.18.74 stash 腿必须零漂移，漏判会让暂存条目丢弃绕过删除闸",
		},
		{
			cmd:     "git worktree remove ../wt",
			targets: []string{"../wt"},
			why:     "0.18.74 worktree 腿必须零漂移，漏判会让工作树目录删除绕过删除闸",
		},
		{
			cmd:     "git remote remove origin",
			targets: []string{"origin"},
			why:     "0.18.74 remote remove 腿必须零漂移，漏判会让远端配置删除绕过删除闸",
		},
		{
			cmd:     "git reset --hard HEAD~1",
			targets: []string{"HEAD~1"},
			why:     "0.18.74 reset --hard 腿必须零漂移，漏判会让不可逆内容丢失绕过删除闸",
		},
		{
			cmd:     "git branch -D feat",
			targets: []string{"feat"},
			why:     "既有 branch 腿必须零漂移，漏判会让分支删除绕过删除闸",
		},
	})

	assertGitNonDeleteCases(t, []gitNonDeleteCase{
		{
			cmd: "git push origin main",
			why: "既有测试钉住普通 push 必须为非删除，误判会把正常推送卡进删除审批",
		},
		{
			cmd: "git update-ref refs/heads/x 0123456789abcdef0123456789abcdef01234567",
			why: "既有断言钉住无删除旗标的 update-ref 必须为非删除，误判会卡住正常引用更新",
		},
		{
			cmd: "git status",
			why: "git status 只读不删除任何东西，误判会卡住正常查询",
		},
		{
			cmd: "git branch --merged",
			why: "既有断言钉住 --merged 不删除任何分支，误判会触发 delete_pending 浪费人工审批",
		},
		{
			cmd: "git reset --soft HEAD~1",
			why: "--soft 保留工作区与索引内容，误判会卡住正常回退提交",
		},
	})
}
