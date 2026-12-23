package sod

// C-CL-1（0.18.115）：只读判定改用共享判定器；混合命令的出界路径按段过滤。
// 独立新文件，不改既有测试。

import "testing"

func TestClassifyReadOnlySearchOutsidePathExempt(t *testing.T) {
	cases := []struct {
		name string
		body string
		want ClassKind
	}{
		// 只读搜索命中出界目录：只是看一眼 ⇒ 不判 outside_write。
		{"grep搜索系统文档", `{"command": "grep -rn address /usr/share/doc"}`, ClassBenign},
		// 混合命令：写段的重定向目标保留，只读段的出界路径丢弃。
		{"混合命令只读段豁免", `{"command": "echo hi > /tmp/x; grep -rn pattern /usr/share/doc"}`, ClassBenign},
	}
	for _, tc := range cases {
		cls := Classify(2, "Bash", []byte(tc.body), nil)
		if cls.Kind != tc.want {
			t.Errorf("%s: got=%s want=%s outside=%v", tc.name, cls.Kind, tc.want, cls.OutsidePaths)
		}
	}
	// 敏感面读取保留 outside 判定（不因只读而豁免）。
	cls := Classify(2, "Bash", []byte(`{"command": "cat /etc/shadow"}`), nil)
	if cls.Kind != ClassOutsideWrite || len(cls.OutsidePaths) == 0 {
		t.Fatalf("敏感面读取必须保留 outside 判定：kind=%s outside=%v", cls.Kind, cls.OutsidePaths)
	}
	// 写段里的出界路径保留。
	cls = Classify(2, "Bash", []byte(`{"command": "cp x /var/www/html/y"}`), nil)
	if cls.Kind != ClassOutsideWrite {
		t.Fatalf("真越界写必须判 outside_write：kind=%s", cls.Kind)
	}
}
