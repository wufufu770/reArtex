package server

// JUDGE-CONFIRM-STALE-2：判官写入口清掉陈旧 allow 确认位；读 ask 规则失败 fail-closed。

import (
	"testing"
)

func TestJudgeConfigClearsStaleAllowConfirmation(t *testing.T) {
	pg, _, h, tok := askTimeoutConfigServer(t)
	t.Cleanup(snapshotSettingKeys(t, pg, judgeSettingsKeys))

	// 模拟「历史 allow 确认位残留 + 当前无任何 allow 档」的脏状态。
	if err := pg.SetSetting(askTimeoutAllowConfirmedSetting, "1"); err != nil {
		t.Fatal(err)
	}
	code, out := askTimeoutConfigDo(t, h, tok, "PUT", map[string]any{
		"enabled": false, "profile_id": 0, "prompt": "",
		"timeout_seconds": 15, "fail_action": "deny",
		"ask_timeout_seconds": 60, "ask_timeout_action": "deny",
	})
	if code != 200 {
		t.Fatalf("判官写入期望 200，实际 %d: %v", code, out)
	}
	if pg.GetBool(askTimeoutAllowConfirmedSetting, false) {
		t.Fatal("判官禁用且无 allow 档时必须清掉陈旧确认位")
	}
}
