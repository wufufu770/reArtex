// K-11 审计结果持久化面测试：Save/List 往返、JSONB 原样、按 appid 过滤与限量。
package db

import (
	"encoding/json"
	"testing"
)

func TestMiniprogramAuditSaveList(t *testing.T) {
	d := openTestDB(t)

	result := json.RawMessage(`{"app_id":"wxAudit1","endpoints":["https://a.example.com"],"secret_hints":[{"file":"app.js","line":3,"kind":"api_key","fingerprint":"deadbeef00112233"}]}`)
	id, err := d.SaveMiniprogramAudit("wxAudit1", result)
	if err != nil {
		t.Fatalf("落库失败: %v", err)
	}
	if id <= 0 {
		t.Fatalf("id 应为正: %d", id)
	}
	if _, err := d.SaveMiniprogramAudit("wxAudit1", json.RawMessage(`{"app_id":"wxAudit1","endpoints":[]}`)); err != nil {
		t.Fatal(err)
	}
	// 其他 appid 不串。
	if _, err := d.SaveMiniprogramAudit("wxAudit2", json.RawMessage(`{"app_id":"wxAudit2"}`)); err != nil {
		t.Fatal(err)
	}
	audits, err := d.ListMiniprogramAudits("wxAudit1", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 2 {
		t.Fatalf("wxAudit1 应有 2 行, got %d", len(audits))
	}
	if audits[0].CreatedAt.Before(audits[1].CreatedAt) {
		t.Fatalf("列表应新→旧")
	}
	// JSONB 原样往返（密钥线索结构 = 指纹+位置，无明文字段）。
	var back map[string]any
	if err := json.Unmarshal(audits[0].Result, &back); err != nil {
		t.Fatalf("JSONB 反序列化失败: %v", err)
	}
	if back["app_id"] != "wxAudit1" {
		t.Fatalf("结果往返不符: %v", back)
	}
	// 限量面。
	limited, err := d.ListMiniprogramAudits("wxAudit1", 1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("限量应生效: %v %d", err, len(limited))
	}
}
