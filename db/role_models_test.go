package db

import (
	"errors"
	"testing"
)

// TestRoleModelsCRUDAndValidation 覆盖 K-09 持久化面：默认全未绑定（回退是
// 解析层语义，表里无行）、绑定/改绑/解绑闭环、非法角色与不存在 profile 的
// 闸门拒绝（卡面验收：'admin' 写入被拒）、列表按词表序输出。
func TestRoleModelsCRUDAndValidation(t *testing.T) {
	d := openTestDB(t)

	// 未绑定：Get 返回 (nil, nil)——不是错误，是回退态。
	m, err := d.GetRoleModel(RoleReview)
	if err != nil {
		t.Fatalf("GetRoleModel 未绑定: %v", err)
	}
	if m != nil {
		t.Fatalf("未绑定的角色应返回 nil，得到 %+v", m)
	}
	if list, err := d.ListRoleModels(); err != nil || len(list) != 0 {
		t.Fatalf("初始 ListRoleModels=(%d,%v)，应为 (0,nil)", len(list), err)
	}

	// 绑定需要 profile 存在：先造两个 llm_profiles（名字唯一约束注意清理）。
	if _, err := d.Exec(
		`INSERT INTO llm_profiles(name,format,base_url,model) VALUES ('k09-main','openai','https://k09.example/v1','main-model')
		 ON CONFLICT (name) DO UPDATE SET model=EXCLUDED.model`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM llm_profiles WHERE name IN ('k09-main','k09-second')`) })
	if _, err := d.Exec(
		`INSERT INTO llm_profiles(name,format,base_url,model) VALUES ('k09-second','openai','https://k09b.example/v1','second-model')
		 ON CONFLICT (name) DO UPDATE SET model=EXCLUDED.model`); err != nil {
		t.Fatal(err)
	}

	// 闸门①：非法角色（admin 不在六值里）写入被拒——卡面验收原文。
	if err := d.SetRoleModel(&RoleModel{Role: "admin", ProfileName: "k09-main"}); !errors.Is(err, ErrRoleModelInvalidRole) {
		t.Fatalf("非法角色 admin 写入应被拒，得到 %v", err)
	}
	if err := d.SetRoleModel(&RoleModel{Role: RoleMonitor, ProfileName: "不存在的配置"}); !errors.Is(err, ErrRoleModelProfileMissing) {
		t.Fatalf("绑定不存在的 profile 应被拒，得到 %v", err)
	}
	// 词表校验对读写删三面一致。
	if _, err := d.GetRoleModel("admin"); !errors.Is(err, ErrRoleModelInvalidRole) {
		t.Fatalf("非法角色读取应被拒，得到 %v", err)
	}
	if err := d.DeleteRoleModel("admin"); !errors.Is(err, ErrRoleModelInvalidRole) {
		t.Fatalf("非法角色删除应被拒，得到 %v", err)
	}
	if err := d.SetRoleModel(&RoleModel{Role: RoleReview, ProfileName: ""}); err == nil {
		t.Fatal("空 profile_name 应被拒（解绑走 Delete）")
	}

	// 绑定 → 读回一致 → 改绑覆盖（Upsert 不留旧行）→ 解绑 → 回到未绑定。
	if err := d.SetRoleModel(&RoleModel{Role: RoleReview, ProfileName: "k09-main", UpdatedBy: "test"}); err != nil {
		t.Fatalf("SetRoleModel: %v", err)
	}
	m, err = d.GetRoleModel(RoleReview)
	if err != nil || m == nil {
		t.Fatalf("绑定后 GetRoleModel=(%+v,%v)", m, err)
	}
	if m.ProfileName != "k09-main" || m.UpdatedBy != "test" {
		t.Fatalf("绑定读回不一致: %+v", m)
	}
	if err := d.SetRoleModel(&RoleModel{Role: RoleReview, ProfileName: "k09-second", UpdatedBy: "rebind"}); err != nil {
		t.Fatalf("改绑: %v", err)
	}
	m, _ = d.GetRoleModel(RoleReview)
	if m.ProfileName != "k09-second" || m.UpdatedBy != "rebind" {
		t.Fatalf("改绑未覆盖: %+v", m)
	}
	list, err := d.ListRoleModels()
	if err != nil || len(list) != 1 || list[0].Role != RoleReview {
		t.Fatalf("ListRoleModels=(%+v,%v)，应恰一行 review", list, err)
	}
	if err := d.DeleteRoleModel(RoleReview); err != nil {
		t.Fatalf("DeleteRoleModel: %v", err)
	}
	if m, err := d.GetRoleModel(RoleReview); err != nil || m != nil {
		t.Fatalf("解绑后 GetRoleModel=(%+v,%v)，应为 (nil,nil)", m, err)
	}
	// 幂等：解绑不存在的绑定不算错误。
	if err := d.DeleteRoleModel(RoleReview); err != nil {
		t.Fatalf("重复解绑应幂等，得到 %v", err)
	}
}

// TestRoleModelsListOrdersByVocabulary 覆盖列表面：多角色并存时按卡面词表序
// 输出（main,gate,review,supervise,command,monitor），不随物理行序漂移；
// 词表外的行如实报错不静默丢弃。
func TestRoleModelsListOrdersByVocabulary(t *testing.T) {
	d := openTestDB(t)
	if _, err := d.Exec(
		`INSERT INTO llm_profiles(name,format,base_url,model) VALUES ('k09p','openai','https://k09p.example/v1','p-model')
		 ON CONFLICT (name) DO UPDATE SET model=EXCLUDED.model`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM llm_profiles WHERE name='k09p'`) })
	for _, role := range []string{RoleMonitor, RoleMain, RoleCommand} { // 故意乱序插入
		if err := d.SetRoleModel(&RoleModel{Role: role, ProfileName: "k09p", UpdatedBy: "order-test"}); err != nil {
			t.Fatalf("绑定 %s: %v", role, err)
		}
		t.Cleanup(func() { d.Exec(`DELETE FROM role_models WHERE role=$1`, role) })
	}
	list, err := d.ListRoleModels()
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{RoleMain, RoleCommand, RoleMonitor}
	if len(list) != len(wantOrder) {
		t.Fatalf("应恰 %d 行，得到 %d", len(wantOrder), len(list))
	}
	for i, w := range wantOrder {
		if list[i].Role != w {
			t.Fatalf("第 %d 行应 %s，得到 %s（词表序被破坏）", i, w, list[i].Role)
		}
	}
	// 词表外的行（'admin'）：库侧 CHECK 约束兜底拒绝（防御纵深——闸门被绕过时
	// 还有库闸）。若 CHECK 被人为移除，ListRoleModels 的词表校验必须报错不静默。
	if _, rawErr := d.Exec(`INSERT INTO role_models(role,profile_name) VALUES ('admin','k09p')`); rawErr != nil {
		t.Logf("库侧 CHECK 拒绝了词表外的行（兜底闸有效）: %v", rawErr)
	} else {
		t.Cleanup(func() { d.Exec(`DELETE FROM role_models WHERE role='admin'`) })
		if _, err := d.ListRoleModels(); !errors.Is(err, ErrRoleModelInvalidRole) {
			t.Fatalf("词表外的行应报错不静默，得到 %v", err)
		}
	}
}
