package shellcmd

// C-RO-1（0.18.113）：只读判定器的 golden 表。

import "testing"

func TestReadOnlyGolden(t *testing.T) {
	positive := []string{
		`grep -rn "rm -rf" .`,
		`grep -rn address /usr/share/doc`,
		`cat notes.md | grep -i hidden`,
		`ls -la /var/log/middleware`,
		`cd /home/analyst/reArtex && grep -rn performance . | head`,
		`find /tmp -name '*.log' -print`,
		`sed -n '1,20p' file`,
		`awk '{print $1}' file`,
		`git log --oneline -- src`,
		`git -C /repo diff --stat`,
		`git config --get user.name`,
		`tar -tf a.tar`,
		`unzip -l a.zip`,
		`jq . x.json`,
		`cat x 2>/dev/null`,
		`echo hi > /dev/null`,
		`FOO=1 cat x`,
		`sudo cat x`,
		`env FOO=1 grep x f`,
		`timeout 5 cat x`,
		`sort a.txt | uniq`,
		`grep "a;b" f`,
	}
	for _, cmd := range positive {
		if ok, why := ReadOnly(cmd); !ok {
			t.Errorf("应判只读: %q（%s）", cmd, why)
		}
	}

	negative := []string{
		`rm -rf /tmp/x`,
		`cd /tmp && rm -rf x`,
		`echo $(rm -rf /tmp/x)`,
		"echo `rm -rf x`",
		`cat x | bash`,
		`grep x f | xargs rm`,
		`find . -name x -exec rm {} \;`,
		`find . -delete`,
		`sed -i 's/a/b/' f`,
		`sed 's/x/y/e' f`,
		`awk '{system("rm x")}' f`,
		`awk '{print > "out"}' f`,
		`git checkout -- f`,
		`git branch -D x`,
		`git -c alias.x='!rm -rf /' x`,
		`tar -xf a.tar`,
		`unzip a.zip`,
		`bash -c 'rm x'`,
		`python3 -c 'import os; os.remove("x")'`,
		`cat x > out`,
		`cat x >> out`,
		`tee out`,
		`sort -o out in`,
		`uniq in out`,
		`xxd -r in out`,
		`curl -o f http://x`,
	}
	for _, cmd := range negative {
		if ok, _ := ReadOnly(cmd); ok {
			t.Errorf("不得判只读: %q", cmd)
		}
	}
}

func TestNoWriteSurface(t *testing.T) {
	// 未知头但无写指示符：NoWriteSurface 放行，ReadOnly 拒绝。
	cmd := `customtool --list .`
	if ok, _ := NoWriteSurface(cmd); !ok {
		t.Fatalf("未知头无写指示符应放行: %q", cmd)
	}
	if ok, _ := ReadOnly(cmd); ok {
		t.Fatalf("严格只读不得放行未知命令: %q", cmd)
	}
	// 有写指示符：两层都拒绝。
	for _, bad := range []string{`customtool rm x`, `customtool > out`, `customtool | tee x`} {
		if ok, _ := NoWriteSurface(bad); ok {
			t.Fatalf("写面不得放行: %q", bad)
		}
	}
}
