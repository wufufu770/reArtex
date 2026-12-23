package pathguard

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Autumn-27/artex/internal/shellcmd"
)

// 入参路径片段的提取与判定。
//
// 为什么要有这一层：短路表是对工具入参 JSON 的【字符串预筛】，挡不住经 shell
// 展开后才现形的路径（`cat $(realpath ../../../jwt.key)`）。本文件把入参里的
// 「路径样片段」挑出来，按工具工作目录解析成真实路径，再走秘密清单判定。
//
// 提取策略：逐个字符串值 → 去掉 URL 形态（scheme://…，其中的 / 不是文件路径）
// → 按 shell 分隔符切成 token → 每个 token 再切出「以 / 或 ../ 或 ~/ 开头」的
// 后缀作为候选路径。之所以按后缀切，是因为 shell 变量与命令替换会把路径
// 粘在别的东西前面（`$HOME/../../jwt.key`、`$(realpath ../../../jwt.key)`）。
var urlLikeRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'` + "`" + `]+`)

// tokenSplitter 是切 token 时要断开的字符：空白与 shell 元字符。
//
// 含 $ 是有意的：变量前缀（$HOME/…）与命令替换（$(…）都要在 $ 处断开，
// 断开后剩下的路径片段才能被单独识别。
const tokenSplitter = " \t\r\n\"'`;|&<>(){}[],$"

// pathStart 判断 token 从该位置起是否像一个路径起点。
func pathStart(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	if s[i] == '/' || s[i] == '~' {
		return true
	}
	// "." 或 ".." 开头（最多两个点，后面必须是 / 或就是结尾）
	if s[i] == '.' {
		j := i
		for j < len(s) && s[j] == '.' {
			j++
		}
		return j-i <= 2 && (j == len(s) || s[j] == '/')
	}
	return false
}

// pathCandidates 从一个 token 里切出所有路径样候选（按出现顺序）。
func pathCandidates(tok string) []string {
	var out []string
	for i := 0; i < len(tok); i++ {
		if !pathStart(tok, i) {
			continue
		}
		cand := strings.TrimRight(tok[i:], ".,;:!?)]}'\"")
		if cand == "" {
			continue
		}
		out = append(out, cand)
	}
	return out
}

// stringValues 递归取出 JSON 里的所有字符串值。
func stringValues(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case []any:
		for _, e := range t {
			stringValues(e, out)
		}
	case map[string]any:
		for _, e := range t {
			stringValues(e, out)
		}
	}
}

// joinWithBase 把候选路径按工作目录展开成可判定的绝对/相对路径。
//
// 相对路径必须相对工具的工作目录解释：入参里的 `../../../jwt.key` 里的 .. 层数
// 就是按工作目录算的（工作目录 = <data>/sessions/<key>，三层 .. 才回到 /app）。
func joinWithBase(p, base string) string {
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	if !filepath.IsAbs(p) && base != "" {
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

// CheckInputPaths 判定工具入参里是否携带指向平台秘密的路径。
//
// workingDir 是工具进程的工作目录（norma 的 permission.Context.WorkingDir）；
// 为空时按进程 CWD 处理。
//
// 两段判定：
//  1. 字符串层：把候选路径按工作目录展开并 Clean 后，直接比对秘密清单。
//     命中即拒 —— 这一段不碰文件系统，所以大内容块上也不产生 syscall。
//  2. 真实路径层：统一走 resolveReal（A-11），抓「软链指向密钥」「父目录是软链」
//     「悬空符号链接」这几种字符串层看不出来的形态；不存在路径按最深已存在
//     父目录解析后判定，不再「不存在就跳过」。
func CheckInputPaths(toolName string, input []byte, workingDir string) error {
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return nil // 解析不了交给工具自己报错，不因格式问题误伤
	}
	var strs []string
	stringValues(v, &strs)

	seen := make(map[string]bool)
	judge := func(cand, base string) error {
		key := cand + "\x00" + base
		if seen[key] {
			return nil
		}
		seen[key] = true
		return checkCandidate(toolName, cand, base)
	}
	for _, s := range strs {
		s = urlLikeRe.ReplaceAllString(s, " ")
		// A1（0.18.4）：命令串里的 cd/pushd 与变量赋值会改变路径候选的落点，
		// 裸名与相对路径不能只按 workingDir 解析。赋值表先展开成一个额外扫描源，
		// 每个扫描源各自算自己的 cd 目标（`cd $p` 展开后才知道是哪）。
		vars := shellVars(s)
		sources := []string{s}
		if len(vars) > 0 {
			if expanded := expandVars(s, vars); expanded != s {
				sources = append(sources, expanded)
			}
		}
		for _, src := range sources {
			cdDirs := shellBases(src, workingDir)
			hasVarRef := strings.ContainsAny(src, "$`")
			bases := append([]string{workingDir}, cdDirs...)
			for _, tok := range roleFilteredTokens(src) {
				for _, cand := range tokenCandidates(tok) {
					for _, base := range bases {
						if err := judge(cand, base); err != nil {
							return err
						}
					}
					// 被 $ / ` 切断出来的绝对后缀：前缀不可静态确定（$PWD、$(pwd)、
					// 未赋值的变量），按各基目录再拼一次。
					if hasVarRef && strings.HasPrefix(cand, "/") {
						rel := strings.TrimPrefix(cand, "/")
						for _, base := range bases {
							if err := judge(filepath.Join(base, rel), ""); err != nil {
								return err
							}
						}
					}
				}
			}
		}
	}
	return nil
}

// roleFilteredTokens 把命令串切成 token，并按 argv 角色剔除「搜索模式/脚本/
// 程序位」（C-PG-1，0.18.118）：读秘密正是要拦的，所以不做只读豁免；只剔除
// 不会被当作文件路径消费的参数位。解析失败退回整串切分（宁多判）。
func roleFilteredTokens(s string) []string {
	split := func(v string) []string {
		return strings.FieldsFunc(v, func(r rune) bool { return strings.ContainsRune(tokenSplitter, r) })
	}
	p := shellcmd.Parse(s)
	if !p.OK {
		return split(s)
	}
	var out []string
	for _, seg := range p.Segments {
		skip := make([]bool, len(seg.Argv))
		skipRoleArgs(seg.Argv, skip)
		for i, arg := range seg.Argv {
			if skip[i] {
				continue
			}
			out = append(out, split(arg)...)
		}
	}
	return out
}

// skipRoleArgs 标记不会被当作文件路径消费的参数位：grep 家族的首个模式位、
// sed 脚本位、awk 程序位、find 的模式参数值。未知命令不跳过（宁多判）。
func skipRoleArgs(argv []string, skip []bool) {
	if len(argv) == 0 {
		return
	}
	switch argv[0] {
	case "grep", "egrep", "fgrep", "rg", "sed", "awk":
		for i := 1; i < len(argv); i++ {
			if strings.HasPrefix(argv[i], "-") {
				continue
			}
			skip[i] = true
			return
		}
	case "find":
		for i := 1; i < len(argv); i++ {
			switch argv[i] {
			case "-name", "-iname", "-path", "-ipath", "-regex", "-iregex", "-lname", "-ilname", "-wholename":
				if i+1 < len(argv) {
					skip[i+1] = true
					i++
				}
			}
		}
	}
}

// checkCandidate 对单个候选按给定基目录做「字符串层 + 真实路径层」两段判定
// （A-11 口径；0.18.4 起供 workingDir 与各 cd 目标复用，报错文案不变）。
func checkCandidate(toolName, cand, base string) error {
	cleaned := joinWithBase(cand, base)
	if err := denyReason(cleaned); err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q: %w", toolName, cand, err)
	}
	real, err := resolveReal(cand, base)
	if err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q: %w", toolName, cand, err)
	}
	if err := denyReason(real); err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q（真实路径 %s）: %w", toolName, cand, real, err)
	}
	return nil
}

// tokenCandidates 给出单个 token 的全部路径候选。
//
// 有路径起点（/ ~/ ../ ..）的 token 按后缀切出候选（见 pathCandidates）；
// 完全没有路径起点的裸 token 整体作为一个候选（A-11）：`cd /app && cat jwt.key`
// 里的 jwt.key 单独成 token，此前整段被漏掉。裸候选收紧上限——它本质是文件名，
// 超长 token 是压缩文本之类的杂物，不值得为它逐层爬文件系统。
func tokenCandidates(tok string) []string {
	cands := pathCandidates(tok)
	bare := strings.TrimRight(tok, ".,;:!?)]}'\"")
	// 0.18.4：含 / 但无路径起点的 token（`data/traffic/_ca/x.pem`）此前只取「从
	// 第一个 / 起的后缀」，前缀段被丢掉——整段相对路径也必须是一个候选，否则
	// 按子目录相对路径读秘密仍然漏判。
	if bare != "" && len(bare) <= 96 && strings.ContainsRune(bare, '/') && !pathStart(bare, 0) {
		cands = append(cands, bare)
	}
	if len(cands) > 0 {
		return cands
	}
	if bare == "" || len(bare) > 96 || strings.ContainsRune(bare, '/') {
		return nil
	}
	return []string{bare}
}
