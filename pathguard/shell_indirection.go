package pathguard

import (
	"os"
	"regexp"
	"strings"

	"github.com/Autumn-27/artex/internal/shellcmd"
)

// shell 间接层（0.18.4，A1）：命令串里的 cd/pushd 与变量赋值会改变路径候选的
// 真实落点，裸文件名与相对路径不能只按 workingDir 解析。
//
// 三个此前放行的形态（workingDir = <data>/sessions/<key>，秘密 = /app/jwt.key）：
//
//	cd /app && cat jwt.key        裸名相对 cd 目标，不是 workingDir
//	p=/app; cat $p/jwt.key        $p 展开后才是真路径
//	cd /app && cat $PWD/jwt.key   前缀不可静态确定，被 $ 切断后只剩 /jwt.key
//
// 判定口径是「宁可多判不可漏判」：命令串里出现过的每一个 cd/pushd 目标都当作
// 候选基目录；赋值表展开成额外的整串扫描源；含 $ 或 ` 时，被切断出来的绝对后缀
// 候选再按各基目录拼一次。命令串里没有间接层时，判定与 0.18.3 逐字一致。

var (
	// cdTargetRe 抓 `cd <dir>` / `pushd <dir>` 的目标（可带一对引号）。
	cdTargetRe = regexp.MustCompile(`(?:^|[\s;&|()])(?:cd|pushd)\s+("[^"]*"|'[^']*'|[^\s;&|()]+)`)
	// cdBareRe 抓不带参数的 `cd`（回落到家目录）。
	cdBareRe = regexp.MustCompile(`(?:^|[\s;&|()])cd\s*(?:$|[;&|)])`)
	// assignRe 抓 `NAME=value` / `export NAME=value`（value 可带一对引号）。
	assignRe = regexp.MustCompile(`(?:^|[\s;&|()])(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)=("[^"]*"|'[^']*'|[^\s;&|()]*)`)
	// varRefRe 抓 $NAME 与 ${NAME}。
	varRefRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
)

// unquote 剥掉参数两端的一对同类引号。
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

// shellBases 返回命令串里出现过的 cd/pushd 目标目录，按 workingDir 归一成可判定
// 的路径（去重、保持出现顺序）。不带参数的 cd 回落到家目录。
//
// C-PG-1（0.18.118）：按段判定——只有 head 是 cd/pushd 的真实命令段才算基目录；
// 引号/搜索模式里的 "cd /x" 不再被当成 cd（旧正则不区分语境）。解析失败时退回
// 旧正则行为（宁多判）。
func shellBases(s, workingDir string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(dir string) {
		dir = strings.TrimSpace(unquote(dir))
		if dir == "" {
			return
		}
		abs := joinWithBase(dir, workingDir)
		if seen[abs] {
			return
		}
		seen[abs] = true
		out = append(out, abs)
	}
	p := shellcmd.Parse(s)
	if p.OK {
		for _, seg := range p.Segments {
			if len(seg.Argv) == 0 {
				continue
			}
			switch seg.Argv[0] {
			case "cd", "pushd":
				if len(seg.Argv) >= 2 {
					add(seg.Argv[1])
				} else {
					if home, err := os.UserHomeDir(); err == nil {
						add(home)
					}
				}
			}
		}
		return out
	}
	for _, m := range cdTargetRe.FindAllStringSubmatch(s, -1) {
		add(m[1])
	}
	if cdBareRe.MatchString(s) {
		if home, err := os.UserHomeDir(); err == nil {
			add(home)
		}
	}
	return out
}

// shellVars 返回命令串里的赋值表（NAME=value / export NAME=value）。
func shellVars(s string) map[string]string {
	vars := map[string]string{}
	for _, m := range assignRe.FindAllStringSubmatch(s, -1) {
		vars[m[1]] = unquote(m[2])
	}
	return vars
}

// expandVars 把已知的 $NAME / ${NAME} 替换成赋值值；未知变量原样保留（它的落点
// 由调用方按「被 $ 切断的绝对后缀再拼各基目录」兜底）。
func expandVars(s string, vars map[string]string) string {
	if len(vars) == 0 {
		return s
	}
	return varRefRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := varRefRe.FindStringSubmatch(m)
		name := sub[1]
		if name == "" {
			name = sub[2]
		}
		if v, ok := vars[name]; ok {
			return v
		}
		return m
	})
}
