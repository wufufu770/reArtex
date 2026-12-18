package server

// MK1（0.18.72）：「凭据强制加密模式」（settings 键 require_master_key=true）补齐
// 两处尚未设闸的写入入口，并钉住既有入口 ①/③ 的回归行为。
//
// 安全边界：require_master_key=true 且未配置主密钥（ARTEX_MASTER_KEY_FILE）时，
// 所有会把凭据明文写进 token_plain / api_key 过渡列的入口都必须 409/报错拒绝，
// 不得落库、不得写审计；门控默认关（未设或非 true）时必须保持旧行为；
// 主密钥配置后必须照常加密保存。

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// mk1MasterKey 写一把临时主密钥（32 字节 hex）并设 ARTEX_MASTER_KEY_FILE。
//
// ⚠️ 必须在 taskHallTestServer **之后**调用：Manager 启动时若读到主密钥会把审计链
// 迁移成 HMAC 口径，污染共享派生库里同包其它用例的无密钥链校验（见
// delete_approval_executor_test.go 的 execMasterKey 同款说明）。凭据加解密与
// 判闸都是每次调用现读 config.MasterKey()，所以「先起 Server、后设密钥」两边都成立。
func mk1MasterKey(t *testing.T) {
	t.Helper()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 37)
	}
	p := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(p, []byte(hex.EncodeToString(raw)), 0o600); err != nil {
		t.Fatalf("写主密钥文件: %v", err)
	}
	t.Setenv("ARTEX_MASTER_KEY_FILE", p)
}

// mk1SetRequireMasterKey 设置 settings 键 require_master_key，并在用例结束时恢复
// 原值：settings 是共享派生库里的全局行，不恢复会污染同包其它用例。
func mk1SetRequireMasterKey(t *testing.T, pg *db.DB, value string) {
	t.Helper()
	prev, had, err := pg.GetSetting("require_master_key")
	if err != nil {
		t.Fatalf("读取 require_master_key: %v", err)
	}
	if err := pg.SetSetting("require_master_key", value); err != nil {
		t.Fatalf("设置 require_master_key=%q: %v", value, err)
	}
	t.Cleanup(func() {
		if had {
			_ = pg.SetSetting("require_master_key", prev)
			return
		}
		_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, "require_master_key")
	})
}

// mk1UnsetRequireMasterKey 清除 settings 键 require_master_key（复现默认未设状态），
// 并在用例结束时恢复原值。
func mk1UnsetRequireMasterKey(t *testing.T, pg *db.DB) {
	t.Helper()
	prev, had, err := pg.GetSetting("require_master_key")
	if err != nil {
		t.Fatalf("读取 require_master_key: %v", err)
	}
	if _, err := pg.Exec(`DELETE FROM settings WHERE key=$1`, "require_master_key"); err != nil {
		t.Fatalf("清除 require_master_key: %v", err)
	}
	t.Cleanup(func() {
		if had {
			_ = pg.SetSetting("require_master_key", prev)
			return
		}
		_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, "require_master_key")
	})
}

// mk1SnapshotDefaultProfile 记录测试前的 default profile，并在用例结束时恢复/清理：
// legacy POST /api/llm 固定写 name=default，不还原会污染共享派生库里的激活配置。
func mk1SnapshotDefaultProfile(t *testing.T, pg *db.DB) {
	t.Helper()
	found := false
	var saved *db.LLMProfile
	profs, err := pg.ListProfiles()
	if err != nil {
		t.Fatalf("ListProfiles: %v", err)
	}
	for _, p := range profs {
		if p.Name == "default" {
			found = true
			if sp, err := pg.ProfileByID(p.ID); err == nil && sp != nil {
				saved = sp
			}
			break
		}
	}
	t.Cleanup(func() {
		if saved != nil {
			_, _ = pg.SaveProfile(saved)
			_ = pg.SetActiveProfile(saved.ID)
			return
		}
		if found {
			// 读不到原值就宁可不动，避免误删既有配置。
			return
		}
		profs, err := pg.ListProfiles()
		if err != nil {
			return
		}
		for _, p := range profs {
			if p.Name == "default" {
				_ = pg.DeleteProfile(p.ID)
			}
		}
	})
}

func TestMK1MpTokenSaveRequireMasterKey(t *testing.T) {
	t.Setenv("ARTEX_MASTER_KEY_FILE", "") // 显式无主密钥（起 Server 前，避免审计链 HMAC 迁移）
	s, pg := taskHallTestServer(t)
	task := taskHallCreateTask(t, pg, "mk1-mp-token")
	saveTool := s.toolMpTokenSave()

	callSave := func(t *testing.T, appID, label, value string) actool.Result {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"task_id": task.ID, "app_id": appID, "label": label, "value": value,
		})
		res, err := saveTool.Call(context.Background(), raw, nil)
		if err != nil {
			t.Fatalf("mp_token_save 执行返回 error: %v", err)
		}
		return res
	}
	list := func(t *testing.T, appID string) []*db.MiniprogramToken {
		t.Helper()
		ts, err := pg.ListMiniprogramTokens(task.ID, appID)
		if err != nil {
			t.Fatalf("ListMiniprogramTokens: %v", err)
		}
		return ts
	}
	auditCount := func(t *testing.T, appID, label string) int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE action='mp-token-save' AND payload::jsonb->>'app_id'=$1 AND payload::jsonb->>'label'=$2`,
			appID, label).Scan(&n); err != nil {
			t.Fatalf("查询 mp-token-save 审计行失败: %v", err)
		}
		return n
	}

	t.Run("blocked when require_master_key=true and no master key", func(t *testing.T) {
		const appID, label = "wxmk1-blocked", "mk1-blocked-label"
		mk1SetRequireMasterKey(t, pg, "true")
		res := callSave(t, appID, label, "mk1-secret-for-blocked")
		if !res.IsError {
			t.Fatalf("安全边界：require_master_key=true 且未配置主密钥时 mp_token_save 必须拒绝明文写入，实际成功: %s", res.Flatten())
		}
		if msg := res.Flatten(); !strings.Contains(msg, "require_master_key") || !strings.Contains(msg, "ARTEX_MASTER_KEY_FILE") {
			t.Fatalf("安全边界：拒绝信息必须点明 require_master_key 与 ARTEX_MASTER_KEY_FILE，实际: %q", msg)
		}
		if ts := list(t, appID); len(ts) != 0 {
			t.Fatalf("安全边界：被拒时不得落库（否则凭据已明文写入 token_plain），实际 %d 行", len(ts))
		}
		if n := auditCount(t, appID, label); n != 0 {
			t.Fatalf("安全边界：被拒时不得写审计事件，实际 %d 行", n)
		}
	})

	t.Run("default off (unset) saves as before", func(t *testing.T) {
		const appID, label = "wxmk1-default", "mk1-default-label"
		mk1UnsetRequireMasterKey(t, pg)
		res := callSave(t, appID, label, "mk1-secret-default")
		if res.IsError {
			t.Fatalf("门控默认关闭时 mp_token_save 应照旧保存，实际被拒: %s", res.Flatten())
		}
		ts := list(t, appID)
		if len(ts) != 1 {
			t.Fatalf("门控默认关闭时 token 应落库，实际 %d 行", len(ts))
		}
		t.Cleanup(func() { _ = pg.DeleteMiniprogramToken(ts[0].ID) })
		if msg := res.Flatten(); !strings.Contains(msg, "token_plain") {
			t.Fatalf("未配置主密钥时返回必须如实告知明文落 token_plain 过渡列，实际: %q", msg)
		}
		if n := auditCount(t, appID, label); n != 1 {
			t.Fatalf("保存成功应写 1 条审计事件，实际 %d 行", n)
		}
	})

	t.Run("configured master key saves when require_master_key=true", func(t *testing.T) {
		const appID, label = "wxmk1-keyed", "mk1-keyed-label"
		mk1MasterKey(t) // 必须在 Server 启动之后设置主密钥
		mk1SetRequireMasterKey(t, pg, "true")
		res := callSave(t, appID, label, "mk1-secret-keyed")
		if res.IsError {
			t.Fatalf("已配置主密钥时 mp_token_save 应照旧保存，实际被拒: %s", res.Flatten())
		}
		ts := list(t, appID)
		if len(ts) != 1 {
			t.Fatalf("已配置主密钥时 token 应落库，实际 %d 行", len(ts))
		}
		t.Cleanup(func() { _ = pg.DeleteMiniprogramToken(ts[0].ID) })
		if msg := res.Flatten(); !strings.Contains(msg, "已加密落库") {
			t.Fatalf("已配置主密钥时返回应表明已加密落库，实际: %q", msg)
		}
	})

	t.Run("description states plaintext fallback truthfully", func(t *testing.T) {
		desc := saveTool.Description()
		if !strings.Contains(desc, "token_plain") || !strings.Contains(desc, "未配置主密钥") {
			t.Fatalf("工具描述必须如实说明未配置主密钥时明文落 token_plain（事实漂移回归），实际: %q", desc)
		}
		props, _ := saveTool.InputSchema()["properties"].(map[string]any)
		valDesc := ""
		if v, ok := props["value"].(map[string]any); ok {
			valDesc, _ = v["description"].(string)
		}
		if !strings.Contains(valDesc, "token_plain") || !strings.Contains(valDesc, "未配置主密钥") {
			t.Fatalf("value 参数描述必须如实说明未配置主密钥时明文落 token_plain，实际: %q", valDesc)
		}
	})
}

func TestMK1LegacySetLLMRequireMasterKey(t *testing.T) {
	t.Setenv("ARTEX_MASTER_KEY_FILE", "") // 显式无主密钥（起 Server 前，避免审计链 HMAC 迁移）
	s, pg := taskHallTestServer(t)
	mk1SnapshotDefaultProfile(t, pg)
	h := s.Handler()
	tok := llmCheckToken(t, s)

	body := func(model, apiKey string) string {
		m := map[string]any{
			"provider": "openai", "model": model,
			"base_url": "http://127.0.0.1:9",
		}
		if apiKey != "" {
			m["api_key"] = apiKey
		}
		raw, _ := json.Marshal(m)
		return string(raw)
	}
	defaultCount := func(t *testing.T, model string) int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT COUNT(*) FROM llm_profiles WHERE name='default' AND model=$1`, model).Scan(&n); err != nil {
			t.Fatalf("查询 default profile 失败: %v", err)
		}
		return n
	}

	t.Run("blocked with api_key when require_master_key=true and no key", func(t *testing.T) {
		mk1SetRequireMasterKey(t, pg, "true")
		rec := mcpRealDo(h, tok, "POST", "/api/llm", body("mk1-model-blocked", "mk1-legacy-secret-0001"))
		if rec.Code != http.StatusConflict {
			t.Fatalf("安全边界：require_master_key=true 且未配置主密钥时 legacy POST /api/llm 必须 409（否则明文 key 落库），实际 %d %s", rec.Code, rec.Body.String())
		}
		if msg := rec.Body.String(); !strings.Contains(msg, "require_master_key") || !strings.Contains(msg, "ARTEX_MASTER_KEY_FILE") {
			t.Fatalf("安全边界：409 消息必须点明 require_master_key 与 ARTEX_MASTER_KEY_FILE，实际: %q", msg)
		}
		if n := defaultCount(t, "mk1-model-blocked"); n != 0 {
			t.Fatalf("安全边界：被拒时不得写入 default profile，实际 %d 行", n)
		}
	})

	t.Run("blank api_key is also blocked (unconditional gate: backfilled key would rewrite plaintext)", func(t *testing.T) {
		// 模拟「库里/内存已有 key，只改模型不重输 key」：setLLM 会回填 s.llmCfg.APIKey，
		// 到达 SaveProfile 时 key 恒非空——条件式判闸会漏掉并明文重写。
		s.cfgMu.Lock()
		prevKey := s.llmCfg.APIKey
		s.llmCfg.APIKey = "mk1-runtime-secret-0000"
		s.cfgMu.Unlock()
		t.Cleanup(func() {
			s.cfgMu.Lock()
			s.llmCfg.APIKey = prevKey
			s.cfgMu.Unlock()
		})
		mk1SetRequireMasterKey(t, pg, "true")
		rec := mcpRealDo(h, tok, "POST", "/api/llm", body("mk1-model-blank", ""))
		if rec.Code != http.StatusConflict {
			t.Fatalf("安全边界：setLLM 会回填非空 key 并由 SaveProfile 明文重写，所以空 api_key 请求也必须被无条件判闸 409；实际 %d %s", rec.Code, rec.Body.String())
		}
		if n := defaultCount(t, "mk1-model-blank"); n != 0 {
			t.Fatalf("安全边界：被拒时不得写入 default profile，实际 %d 行", n)
		}
	})

	t.Run("default off saves as before", func(t *testing.T) {
		mk1UnsetRequireMasterKey(t, pg)
		rec := mcpRealDo(h, tok, "POST", "/api/llm", body("mk1-model-off", "mk1-legacy-secret-0002"))
		if rec.Code != http.StatusOK {
			t.Fatalf("门控默认关闭时 legacy POST /api/llm 应照旧保存，实际 %d %s", rec.Code, rec.Body.String())
		}
		var model, plain, cipher string
		if err := pg.QueryRow(`SELECT COALESCE(model,''), COALESCE(api_key,''), COALESCE(api_key_cipher,'') FROM llm_profiles WHERE name='default'`).Scan(&model, &plain, &cipher); err != nil {
			t.Fatalf("查询 default profile: %v", err)
		}
		if model != "mk1-model-off" {
			t.Fatalf("default profile 应保存新模型，实际 model=%q", model)
		}
		if plain == "" || cipher != "" {
			t.Fatalf("门控默认关闭且无主密钥时应照旧明文落 api_key（cipher 留空），实际 plain_set=%t cipher_set=%t", plain != "", cipher != "")
		}
	})

	t.Run("configured master key saves encrypted when require_master_key=true", func(t *testing.T) {
		mk1MasterKey(t) // 必须在 Server 启动之后设置主密钥
		mk1SetRequireMasterKey(t, pg, "true")
		rec := mcpRealDo(h, tok, "POST", "/api/llm", body("mk1-model-keyed", "mk1-legacy-secret-0003"))
		if rec.Code != http.StatusOK {
			t.Fatalf("已配置主密钥时 legacy POST /api/llm 应照旧保存，实际 %d %s", rec.Code, rec.Body.String())
		}
		var model, plain, cipher string
		if err := pg.QueryRow(`SELECT COALESCE(model,''), COALESCE(api_key,''), COALESCE(api_key_cipher,'') FROM llm_profiles WHERE name='default'`).Scan(&model, &plain, &cipher); err != nil {
			t.Fatalf("查询 default profile: %v", err)
		}
		if model != "mk1-model-keyed" {
			t.Fatalf("default profile 应保存新模型，实际 model=%q", model)
		}
		if plain != "" || cipher == "" {
			t.Fatalf("已配置主密钥时应加密落 api_key_cipher 且 api_key 列留空，实际 plain_set=%t cipher_set=%t", plain != "", cipher != "")
		}
	})
}

func TestMK1ExistingGuardEntriesUnchanged(t *testing.T) {
	t.Setenv("ARTEX_MASTER_KEY_FILE", "")
	s, pg := taskHallTestServer(t)
	h := s.Handler()
	tok := llmCheckToken(t, s)
	task := taskHallCreateTask(t, pg, "mk1-regression")

	// 入口 ①：POST /api/miniprogram/tokens（无条件判闸，既有行为）。
	t.Run("entry1 blocked when require_master_key=true and no key", func(t *testing.T) {
		mk1SetRequireMasterKey(t, pg, "true")
		body := fmt.Sprintf(`{"task_id":%d,"app_id":"wxmk1-entry1-blocked","label":"reg-blocked","value":"mk1-reg-secret-1"}`, task.ID)
		rec := mcpRealDo(h, tok, "POST", "/api/miniprogram/tokens", body)
		if rec.Code != http.StatusConflict {
			t.Fatalf("安全边界：入口 ① 既有行为应保持 409，实际 %d %s", rec.Code, rec.Body.String())
		}
		ts, err := pg.ListMiniprogramTokens(task.ID, "wxmk1-entry1-blocked")
		if err != nil {
			t.Fatalf("ListMiniprogramTokens: %v", err)
		}
		if len(ts) != 0 {
			t.Fatalf("安全边界：入口 ① 被拒时不得落库，实际 %d 行", len(ts))
		}
	})

	t.Run("entry1 allowed when guard off", func(t *testing.T) {
		mk1UnsetRequireMasterKey(t, pg)
		body := fmt.Sprintf(`{"task_id":%d,"app_id":"wxmk1-entry1-ok","label":"reg-ok","value":"mk1-reg-secret-2"}`, task.ID)
		rec := mcpRealDo(h, tok, "POST", "/api/miniprogram/tokens", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("门控默认关闭时入口 ① 应照旧保存，实际 %d %s", rec.Code, rec.Body.String())
		}
		ts, err := pg.ListMiniprogramTokens(task.ID, "wxmk1-entry1-ok")
		if err != nil {
			t.Fatalf("ListMiniprogramTokens: %v", err)
		}
		if len(ts) != 1 {
			t.Fatalf("入口 ① 保存成功应有 1 行 token，实际 %d 行", len(ts))
		}
		t.Cleanup(func() { _ = pg.DeleteMiniprogramToken(ts[0].ID) })
	})

	// 入口 ③：POST /api/llm/profiles（条件式判闸：仅请求体带 api_key 时判，既有行为）。
	t.Run("entry3 blocked when api_key present under guard", func(t *testing.T) {
		mk1SetRequireMasterKey(t, pg, "true")
		body := `{"name":"mk1-reg-entry3-blocked","provider":"openai","format":"openai","base_url":"http://127.0.0.1:9","model":"m","api_key":"mk1-reg-key"}`
		rec := mcpRealDo(h, tok, "POST", "/api/llm/profiles", body)
		if rec.Code != http.StatusConflict {
			t.Fatalf("安全边界：入口 ③ 带 api_key 时应保持 409，实际 %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("entry3 conditional guard unchanged when api_key empty", func(t *testing.T) {
		mk1SetRequireMasterKey(t, pg, "true")
		name := fmt.Sprintf("mk1-reg-entry3-empty-%d", time.Now().UnixNano())
		body := fmt.Sprintf(`{"name":%q,"provider":"openai","format":"openai","base_url":"http://127.0.0.1:9","model":"m"}`, name)
		rec := mcpRealDo(h, tok, "POST", "/api/llm/profiles", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("安全边界：入口 ③ 条件式判闸在无 api_key 时不触发（既有行为，本卡不改），实际 %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.ID > 0 {
			t.Cleanup(func() { _ = pg.DeleteProfile(out.ID) })
		}
	})
}
