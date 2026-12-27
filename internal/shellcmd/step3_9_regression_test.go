package shellcmd

import "testing"

// Step3 九轮 A 分片 P1（A9-P1，Tier-0，需 A-16）：NoWriteSurface 的 readonlyArgv
// 快路径曾在 :317-319 提前 continue，绕过 :329-331 的 redirsHarmless，使
// `>&/tmp/pwn` 一类真实文件重定向被判无写面（出界路径被丢弃、SD-6 误满足）。
// 回归断言只收紧不放宽；无害 fd 复制仍维持原口径。
func TestStep3_9NoWriteSurfaceRedirBeforeReadonlyArgv(t *testing.T) {
	for _, cmd := range []string{
		`cat /etc/hosts >&/tmp/pwn`,
		`sort a >&/tmp/pwn`,
		`git log >&/tmp/pwn`,
	} {
		ok, why := NoWriteSurface(cmd)
		if ok {
			t.Fatalf("NoWriteSurface 不得放行 >& 写文件: %q", cmd)
		}
		if why != "redirect_to_file" {
			t.Fatalf("%q 拒绝原因应为 redirect_to_file，实得 %q", cmd, why)
		}
	}
}

func TestStep3_9NoWriteSurfaceHarmlessFdDup(t *testing.T) {
	// 仅 fd 复制/关闭与 /dev/null 无害：修 P1 不得把 >&2 / 2>&1 一并误拒。
	for _, cmd := range []string{
		`cat /etc/hosts 2>&1`,
		`cat /etc/hosts >&2`,
		`cat /etc/hosts >&-`,
		`sort a 2>&1`,
		`git log >&2`,
		`cat /etc/hosts >/dev/null`,
	} {
		if ok, why := NoWriteSurface(cmd); !ok {
			t.Fatalf("无害 fd 复制/丢弃不应被误拒: %q（%s）", cmd, why)
		}
		if ok, why := ReadOnly(cmd); !ok {
			t.Fatalf("无害 fd 复制/丢弃应仍严格只读: %q（%s）", cmd, why)
		}
	}
}
