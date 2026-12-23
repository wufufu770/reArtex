package db

// ROLE-1（0.18.108）：profile 改名/删除与 role_models 绑定的完整性。
// 独立新文件，不改既有测试。

import (
	"fmt"
	"testing"
	"time"
)

func TestProfileRenameSyncsRoleModels(t *testing.T) {
	d, _, _ := testSetup(t)
	name := fmt.Sprintf("role-sync-%d", time.Now().UnixNano())
	p := &LLMProfile{Name: name, Format: "openai", BaseURL: "https://role-sync.example/v1", Model: "m1", APIKey: "role-sync-key-123456"}
	id, err := d.SaveProfile(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM role_models WHERE role='monitor'`)
		_ = d.DeleteProfile(id)
	})
	if err := d.SetRoleModel(&RoleModel{Role: RoleMonitor, ProfileName: name, Model: "m1"}); err != nil {
		t.Fatal(err)
	}

	p.ID = id
	p.Name = name + "-renamed"
	if _, err := d.SaveProfile(p); err != nil {
		t.Fatal(err)
	}
	rm, err := d.GetRoleModel(RoleMonitor)
	if err != nil {
		t.Fatal(err)
	}
	if rm == nil || rm.ProfileName != p.Name {
		t.Fatalf("改名后 role_models 应同步为 %q，实际 %+v", p.Name, rm)
	}

	if err := d.DeleteProfile(id); err != nil {
		t.Fatal(err)
	}
	if rm, err := d.GetRoleModel(RoleMonitor); err != nil || rm != nil {
		t.Fatalf("删除 profile 后应清空绑定，实际 %+v err=%v", rm, err)
	}
}
