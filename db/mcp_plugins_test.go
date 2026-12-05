package db

// K-03（0.15.229）插件注册表与工具数聚合的测试。
//
// 入口校验是卡面验收锚点（http(s):// 与 ../../etc/passwd 必须被拒）；CRUD 跑在
// 包内共享派生库上——插件名带 t.Name() 后缀并在结束时清行（同库残留纪律）。

import "testing"

func TestValidatePluginFrontendEntry(t *testing.T) {
	// 卡面验收逐字锚点：外链与穿越一律拒绝。
	bad := []string{
		"https://evil.example/x",  // 外链 https
		"http://evil.example/x",   // 外链 http
		"//evil.example/x",        // 协议相对外链
		"../../etc/passwd",        // 相对穿越
		"/plugins/a/../../etc/x",  // 站内路径夹带穿越
		`/plugins\a\b`,            // 反斜杠变体
		"/plugins/a b/index.html", // 空白
		"plugins/a/index.html",    // 未以 / 开头（非站内绝对路径）
	}
	for _, e := range bad {
		if err := ValidatePluginFrontendEntry(e); err == nil {
			t.Fatalf("非法入口被放行: %q", e)
		}
	}
	ok := []string{
		"", // 纯后端插件：无前端合法
		"/plugins/hello/index.html",
		"/p.html",
	}
	for _, e := range ok {
		if err := ValidatePluginFrontendEntry(e); err != nil {
			t.Fatalf("合法入口被拒: %q → %v", e, err)
		}
	}
}

func TestMCPPluginCRUDRoundtrip(t *testing.T) {
	d := openTestDB(t)
	name := "t-plug-" + t.Name()
	t.Cleanup(func() {
		if p, err := d.ListMCPPlugins(); err == nil {
			for _, row := range p {
				if row.Name == name {
					_ = d.DeleteMCPPlugin(row.ID)
				}
			}
		}
	})

	// 非法入口在 Save 前被硬拒（行不落库）。
	if _, err := d.SaveMCPPlugin(&MCPPlugin{Name: name, FrontendEntry: "https://evil.example/x"}); err == nil {
		t.Fatal("外链入口应被 Save 拒绝")
	}
	if _, err := d.SaveMCPPlugin(&MCPPlugin{Name: name, FrontendEntry: "../../etc/passwd"}); err == nil {
		t.Fatal("穿越入口应被 Save 拒绝")
	}

	// 合法保存 → 读回逐字段一致。
	id, err := d.SaveMCPPlugin(&MCPPlugin{Name: name, Version: "0.1.0", FrontendEntry: "/plugins/hello/index.html", Enabled: true})
	if err != nil {
		t.Fatalf("保存: %v", err)
	}
	if id <= 0 {
		t.Fatalf("保存应回正 id: %d", id)
	}
	plugins, err := d.ListMCPPlugins()
	if err != nil {
		t.Fatalf("列表: %v", err)
	}
	var row *MCPPlugin
	for _, p := range plugins {
		if p.ID == id {
			row = p
			break
		}
	}
	if row == nil {
		t.Fatal("保存后列表里找不到插件行")
	}
	if row.Name != name || row.Version != "0.1.0" || row.FrontendEntry != "/plugins/hello/index.html" || !row.Enabled {
		t.Fatalf("读回字段不符: %+v", row)
	}

	// 同名 upsert 更新（含启停翻转）+ 启用态查询（加载门前置）。
	id2, err := d.SaveMCPPlugin(&MCPPlugin{Name: name, Version: "0.2.0", FrontendEntry: "/plugins/hello/index.html", Enabled: false})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if id2 != id {
		t.Fatalf("同名 upsert 应复用行: %d != %d", id2, id)
	}
	if enabled, err := d.MCPPluginEnabled(id); err != nil || enabled {
		t.Fatalf("停用后 enabled 应为 false: %v %v", enabled, err)
	}

	// 删除 → 行消失（enabled 查不到行）。
	if err := d.DeleteMCPPlugin(id); err != nil {
		t.Fatalf("删除: %v", err)
	}
	if _, err := d.MCPPluginEnabled(id); err == nil {
		t.Fatal("删除后 enabled 查询应报无行")
	}
}

func TestMCPToolCountsTolerant(t *testing.T) {
	d := openTestDB(t)
	// 缓存表未建（42P01）→ 全零不报错；已建 → 形状正确。
	counts, err := d.MCPToolCounts()
	if err != nil {
		t.Fatalf("工具数聚合: %v", err)
	}
	if counts == nil {
		t.Fatal("应回非 nil map")
	}
	for id, n := range counts {
		if id <= 0 || n < 0 {
			t.Fatalf("聚合形状不符: %d→%d", id, n)
		}
	}
}
