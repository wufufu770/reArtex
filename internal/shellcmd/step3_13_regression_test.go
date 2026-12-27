package shellcmd

import "testing"

// Step3 十三轮 A 分片 2 P1（A13-P1-1 / A13-P1-2，Tier-0，需 A-16）：
//   - 紧贴式重定向 word>/path 曾被 parseSegment 整 token 匹配漏掉，使
//     `cat /etc/hosts x>/etc/cron.d/pwn` 得 Redirs=[]、ReadOnly=true，
//     下游清掉 OutsidePaths 后绕过 outside_write 门；
//   - tar 只读白名单曾只拒写模式，漏掉 -I / --use-compress-program /
//     --to-command 及未知长旗，导致借外部压缩程序执行任意命令仍被判只读。
//
// 断言只收紧不放行；引号内字面 > 与常规只读 tar 形态须保持不变。
func TestStep3_13TightRedirectionNotFakeReadOnly(t *testing.T) {
	for _, cmd := range []string{
		`cat /etc/hosts x>/etc/cron.d/pwn`,
		`echo hi 2>/tmp/x`,
		`cat /etc/hosts x>>/tmp/y`,
	} {
		p := Parse(cmd)
		if !p.OK {
			t.Fatalf("应可解析: %q", cmd)
		}
		hasRedirs := false
		for _, seg := range p.Segments {
			if len(seg.Redirs) > 0 {
				hasRedirs = true
			}
		}
		if ok, _ := ReadOnly(cmd); ok {
			t.Fatalf("紧贴式写重定向不得判只读: %q", cmd)
		}
		if ok, _ := NoWriteSurface(cmd); ok {
			t.Fatalf("紧贴式写重定向不得判无写面: %q", cmd)
		}
		if !hasRedirs {
			t.Fatalf("紧贴式重定向应进入 Redirs: %q（%+v）", cmd, p.Segments)
		}
	}

	// 引号内与反斜杠转义后的 > 是字面量，不受影响。
	for _, cmd := range []string{`echo "a>b"`, `echo 'a>b'`, `echo a\>b`} {
		p := Parse(cmd)
		if !p.OK || len(p.Segments) != 1 || len(p.Segments[0].Redirs) != 0 {
			t.Fatalf("引号/转义字面不得拆成重定向: %q（%+v）", cmd, p)
		}
		if ok, why := ReadOnly(cmd); !ok {
			t.Fatalf("字面量命令应仍严格只读: %q（%s）", cmd, why)
		}
		if ok, why := NoWriteSurface(cmd); !ok {
			t.Fatalf("字面量命令应仍无写面: %q（%s）", cmd, why)
		}
	}
}

func TestStep3_13TarExternalProgramFlagsNotReadOnly(t *testing.T) {
	for _, cmd := range []string{
		`tar -I 'sh -c "echo pwn > /etc/cron.d/pwn #"' -tf a.tar`,
		`tar -I 'sh -c "echo pwn"' -tf a.tar`,
		`tar -Itf 'sh -c "echo pwn"' a.tar`,
		`tar --use-compress-program='sh -c "echo pwn"' -tf a.tar`,
		`tar --to-command='sh -c "echo pwn"' -tf a.tar`,
		`tar --to-c 'sh -c "echo pwn"' -tf a.tar`,
		`tar --unknown-flag -tf a.tar`,
	} {
		if ok, _ := ReadOnly(cmd); ok {
			t.Fatalf("tar 外部程序/未知旗标不得判只读: %q", cmd)
		}
		if ok, _ := NoWriteSurface(cmd); ok {
			t.Fatalf("tar 外部程序/未知旗标不得判无写面: %q", cmd)
		}
	}

	for _, cmd := range []string{`tar -tf a.tar`, `tar -tzf a.tar`, `tar --list --file=a.tar`} {
		if ok, why := ReadOnly(cmd); !ok {
			t.Fatalf("常规只读 tar 形态应仍严格只读: %q（%s）", cmd, why)
		}
		if ok, why := NoWriteSurface(cmd); !ok {
			t.Fatalf("常规只读 tar 形态应仍无写面: %q（%s）", cmd, why)
		}
	}
}

// A14-P0：未闭合引号/命令替换导致空 argv 段时，ReadOnly 仍须 fail-closed。
func TestStep3_14EmptyArgvSubstitutionNotReadOnly(t *testing.T) {
	for _, cmd := range []string{
		`$(rm -rf /tmp/pwn $'a\'b')`,
		"<<EOF\nrm -rf /tmp/pwn\nEOF",
	} {
		if ok, _ := ReadOnly(cmd); ok {
			t.Errorf("含替换/heredoc 的空 argv 段不得判只读: %q", cmd)
		}
	}
}
