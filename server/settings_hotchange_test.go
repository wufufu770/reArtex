package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 灵活#2 回归：settings 通用热改面（白名单表 + 拒绝表）。
//
// 钉住四件事：
//  1. 白名单键按声明类型写库，且写入串与读取点口径一致（布尔写 "true"/"false"）；
//  2. 拒绝表键返回 400 且**整单不落库**（改造前它们与未知键一样被静默忽略并返回
//     200，调用方会以为改成了）；
//  3. 未知键沿用既有行为（静默忽略），不因本改造打断既有客户端；
//  4. 越界/类型不符的白名单键返回 400——读取点会夹取越界值，写越界等于没生效。

// hotSettingsServer 起一个只连共享派生库的 Server，并**清干净**本文件会碰的所有键。
//
// 为什么必须清：settings 表是全局的（同一个包内各测试共用同一个派生库），上一个
// 用例写进去的值会被下一个用例读到——「拒绝路径不得落库」这类断言会被前一个用例
// 的写入污染（首次实测即如此：单独跑绿、一起跑红）。这里在用例前删一遍、Cleanup
// 再删一遍，保证每个用例从「这些键都不存在」开始。
func hotSettingsServer(t *testing.T) (*Server, func(key string) string) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	s := &Server{m: m, ctx: t.Context()}

	purge := func() {
		for key := range hotSettingAllowlist {
			if _, err := m.pg.Exec(`DELETE FROM settings WHERE key=$1`, key); err != nil {
				t.Fatalf("清理 settings 键 %s 失败: %v", key, err)
			}
		}
		for key := range hotSettingDenied {
			if _, err := m.pg.Exec(`DELETE FROM settings WHERE key=$1`, key); err != nil {
				t.Fatalf("清理 settings 键 %s 失败: %v", key, err)
			}
		}
	}
	purge()
	t.Cleanup(purge)

	read := func(key string) string {
		v, _, _ := m.pg.GetSetting(key)
		return v
	}
	return s, read
}

func putSettingsRaw(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PUT", "/api/settings", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.putSettings(rec, req)
	return rec
}

func TestHotSettingsAllowlistWrites(t *testing.T) {
	s, read := hotSettingsServer(t)

	rec := putSettingsRaw(t, s, `{"supervisor_enabled":true,"sod_review_ttl_hours":48,"stagnation_pause_rounds":30}`)
	if rec.Code != 200 {
		t.Fatalf("白名单键应 200，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	if got := read(SupervisorEnabledSettingKey); got != "true" {
		t.Errorf("supervisor_enabled 应写 \"true\"（读取点 EqualFold(value,\"true\")），得到 %q", got)
	}
	if got := read(settingSodReviewTtlHours); got != "48" {
		t.Errorf("sod_review_ttl_hours 应写 \"48\"（读取点 GetInt），得到 %q", got)
	}
	if got := read(StagnationPauseRoundsSettingKey); got != "30" {
		t.Errorf("stagnation_pause_rounds 应写 \"30\"，得到 %q", got)
	}

	// 布尔写 false 也要落 "false"（不能省键）。
	rec = putSettingsRaw(t, s, `{"supervisor_enabled":false}`)
	if rec.Code != 200 {
		t.Fatalf("关闭布尔键应 200，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	if got := read(SupervisorEnabledSettingKey); got != "false" {
		t.Errorf("supervisor_enabled=false 应写 \"false\"，得到 %q", got)
	}
}

func TestHotSettingsDeniedRejectedWithoutWriting(t *testing.T) {
	s, read := hotSettingsServer(t)

	// 同一请求里既有合法白名单键、又有拒绝表键 ⇒ 整单必须被拒，且**一个键都不落库**
	// （拒绝表先判，避免「一半生效」之后调用方以为整单成功）。
	rec := putSettingsRaw(t, s, `{"supervisor_enabled":true,"sod.merged_gate":"off"}`)
	if rec.Code != 400 {
		t.Fatalf("拒绝表键应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sod.merged_gate") {
		t.Errorf("拒绝信息应点名该键: %s", rec.Body.String())
	}
	if got := read("sod.merged_gate"); got != "" {
		t.Errorf("拒绝路径不得落库 sod.merged_gate，出现 %q", got)
	}
	if got := read(SupervisorEnabledSettingKey); got != "" {
		t.Errorf("整单被拒时同请求的白名单键也不得落库，出现 %q", got)
	}

	// 出网端口白名单同样不得经本接口写。
	rec = putSettingsRaw(t, s, `{"egress_allowed_ports":"1-65535"}`)
	if rec.Code != 400 {
		t.Fatalf("egress_allowed_ports 应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	// 认证口令哈希绝不经通用接口写。
	rec = putSettingsRaw(t, s, `{"auth.password_hash":"x"}`)
	if rec.Code != 400 {
		t.Fatalf("auth.password_hash 应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestHotSettingsUnknownKeyStillIgnored(t *testing.T) {
	s, read := hotSettingsServer(t)

	// 未知键沿用既有行为：静默忽略、200。刻意不做 DisallowUnknownFields——前端
	// Settings 类型含只读回显位（brave_key_set 等），整体回传时拒绝会打断既有客户端。
	rec := putSettingsRaw(t, s, `{"brave_key_set":true,"totally_unknown_key":"x"}`)
	if rec.Code != 200 {
		t.Fatalf("未知键应保持 200（既有行为），得到 %d（%s）", rec.Code, rec.Body.String())
	}
	if got := read("totally_unknown_key"); got != "" {
		t.Errorf("未知键不得落库，出现 %q", got)
	}
}

func TestHotSettingsBoundsAndTypeEnforced(t *testing.T) {
	s, read := hotSettingsServer(t)

	// 越界：读取点 readBoundedIntSetting 会把 >max 夹取掉 ⇒ 写越界等于没生效，必须拒。
	rec := putSettingsRaw(t, s, `{"stagnation_pause_rounds":99999}`)
	if rec.Code != 400 {
		t.Fatalf("越界整数应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	if got := read(StagnationPauseRoundsSettingKey); got != "" {
		t.Errorf("越界值不得落库，出现 %q", got)
	}
	// 下限同理。
	rec = putSettingsRaw(t, s, `{"stagnation_pause_rounds":0}`)
	if rec.Code != 400 {
		t.Fatalf("低于下限应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	// 类型不符。
	rec = putSettingsRaw(t, s, `{"supervisor_enabled":"yes"}`)
	if rec.Code != 400 {
		t.Fatalf("布尔键收到字符串应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
	rec = putSettingsRaw(t, s, `{"sod_review_ttl_hours":"48"}`)
	if rec.Code != 400 {
		t.Fatalf("整数键收到字符串应 400，得到 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestHotSettingsTablesAreDisjoint 钉住两张表不重叠、且白名单键都非空——
// 防止后来者把安全闸键同时塞进白名单与拒绝表（那样拒绝表先判会掩盖白名单意图）。
func TestHotSettingsTablesAreDisjoint(t *testing.T) {
	for key := range hotSettingAllowlist {
		if key == "" {
			t.Fatal("白名单不得含空键")
		}
		if reason, denied := hotSettingDenied[key]; denied {
			t.Errorf("键 %q 同时出现在白名单与拒绝表（%s）", key, reason)
		}
	}
	for key, reason := range hotSettingDenied {
		if key == "" {
			t.Fatal("拒绝表不得含空键")
		}
		if strings.TrimSpace(reason) == "" {
			t.Errorf("拒绝表键 %q 缺少理由", key)
		}
	}
	if len(hotSettingKeys()) == 0 {
		t.Fatal("白名单不应为空")
	}
}
