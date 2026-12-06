package agent

import (
	"errors"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// openK09DB 打开 agent 包的测试库（TestMain 已设 ARTEX_PG_DSN）；连不上跳过。
func openK09DB(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skip("no test database configured")
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Skipf("打开测试库失败: %v", err)
	}
	return d
}

// TestResolveRoleModelFallback 覆盖 K-09 解析层：未绑定回退默认主模型并如实
// 标注 Fallback=true（不静默用错模型）；绑定命中返回绑定本身 Fallback=false；
// 非法角色透传词表错误（fail-closed，不猜）；解析结果每次现查——删除绑定后
// 下一次解析即回退（不缓存过期绑定）。
func TestResolveRoleModelFallback(t *testing.T) {
	d := openK09DB(t)
	t.Cleanup(func() { _ = d.Close() })
	if _, err := d.Exec(
		`INSERT INTO llm_profiles(name,format,base_url,model) VALUES ('k09ag','openai','https://k09ag.example/v1','ag-model')
		 ON CONFLICT (name) DO UPDATE SET model=EXCLUDED.model`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM llm_profiles WHERE name='k09ag'`) })

	// 未绑定：Fallback=true + 默认主模型（defaultProfile 原样带出）。
	res, err := ResolveRoleModel(d, db.RoleMonitor, "default-main")
	if err != nil {
		t.Fatalf("未绑定解析: %v", err)
	}
	if !res.Fallback || res.Role != db.RoleMonitor || res.ProfileName != "default-main" {
		t.Fatalf("未绑定应回退默认: %+v", res)
	}

	// 绑定命中：Fallback=false，绑定字段完整（Model 快照与 profile 现值同写——
	// 生产写入口 server/role_models_api.go 快照取自 profile；db 层不替调用方编造）。
	if err := d.SetRoleModel(&db.RoleModel{Role: db.RoleMonitor, ProfileName: "k09ag", Model: "ag-model", UpdatedBy: "t"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM role_models WHERE role=$1`, db.RoleMonitor) })
	res, err = ResolveRoleModel(d, db.RoleMonitor, "default-main")
	if err != nil {
		t.Fatalf("绑定解析: %v", err)
	}
	if res.Fallback || res.ProfileName != "k09ag" || res.Model != "ag-model" {
		t.Fatalf("绑定应原样返回: %+v", res)
	}

	// 不缓存：删除绑定后下一次解析即回退（卡面：解析结果在每次调用前取）。
	if err := d.DeleteRoleModel(db.RoleMonitor); err != nil {
		t.Fatal(err)
	}
	res, err = ResolveRoleModel(d, db.RoleMonitor, "default-main")
	if err != nil || !res.Fallback {
		t.Fatalf("解绑后应回退: %+v %v", res, err)
	}

	// 非法角色：词表错误透传，调用方 fail-closed。
	if _, err := ResolveRoleModel(d, "admin", "default-main"); !errors.Is(err, db.ErrRoleModelInvalidRole) {
		t.Fatalf("非法角色应透传词表错误，得到 %v", err)
	}
}
