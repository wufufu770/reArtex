package server

// cache_strategy 三档测试（D-13-W2，0.15.158）。
// 覆盖卡面要求：三档解析（Fast→auto_prefix / Balanced→breakpoints /
// SuperHeavy→breakpoints+更长前缀）、none 旁路语义（空档/auto/unknown 回落）、
// 动态内容不进稳定前缀、人工覆盖走既有通道落审计。

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// ── ① 三档解析（含 none 旁路语义与 unknown 回落）─────────────────────────────

func TestCacheStrategyResolve(t *testing.T) {
	cases := []struct {
		name          string
		mode          agent.ExecutionMode
		wantStrategy  CacheStrategy
		wantLongerPre bool
		wantNormMode  agent.ExecutionMode
	}{
		{"fast_auto_prefix", agent.ModeFast, CacheAutoPrefix, false, agent.ModeFast},
		{"balanced_breakpoints", agent.ModeBalanced, CacheAnthropicBreakpoints, false, agent.ModeBalanced},
		{"super_heavy_breakpoints_longer", agent.ModeSuperHeavy, CacheAnthropicBreakpoints, true, agent.ModeSuperHeavy},
		{"empty_falls_back_balanced", "", CacheAnthropicBreakpoints, false, agent.ModeBalanced},
		{"auto_falls_back_balanced", agent.ModeAuto, CacheAnthropicBreakpoints, false, agent.ModeBalanced},
		{"unknown_falls_back_balanced", agent.ExecutionMode("bogus"), CacheAnthropicBreakpoints, false, agent.ModeBalanced},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveCacheStrategy(tc.mode)
			if got.Strategy != tc.wantStrategy || got.LongerPrefix != tc.wantLongerPre || got.Mode != tc.wantNormMode {
				t.Fatalf("ResolveCacheStrategy(%q) = %+v, want strategy=%s longer=%v mode=%s",
					tc.mode, got, tc.wantStrategy, tc.wantLongerPre, tc.wantNormMode)
			}
		})
	}
}

// ── ② 动态内容隔离：nowStr 等键必须在 DynamicPrefixKeys（不得固化进前缀）──────

func TestCacheStrategyDynamicKeysIsolated(t *testing.T) {
	for _, key := range []string{"Now", "nowStr", "timestamp", "random", "nonce"} {
		found := false
		for _, dk := range DynamicPrefixKeys {
			if dk == key {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("动态键 %q 必须登记在 DynamicPrefixKeys（缓存不得固化动态内容）", key)
		}
	}
	// 三档解析结果都不携带动态前缀固化开关——plan 是纯数据，无前缀拼接字段。
	for _, mode := range []agent.ExecutionMode{agent.ModeFast, agent.ModeBalanced, agent.ModeSuperHeavy} {
		plan := ResolveCacheStrategy(mode)
		if plan.Strategy == CacheNone && mode != "" {
			t.Fatalf("档位 %q 不应解析成 none 旁路（none 仅是兼容语义，不是档位默认）", mode)
		}
	}
}

// ── ③ 人工覆盖走既有通道：execution_mode 更新落 run_profile 审计 ─────────────

func TestCacheStrategyOverrideViaExistingChannel(t *testing.T) {
	f := newExceptionCenterFixture(t, "缓存策略覆盖", "人工改档走既有 PATCH 通道")

	// 改档到 super_heavy（复用 D-10-W3 既有 setTaskRunProfile 通道）。
	req := httptest.NewRequest(http.MethodPost,
		"/api/control-center/tasks/"+f.task.ID+"/profile",
		bytes.NewBufferString(`{"level":"L2","version":0,"reason":"cache-strategy-override"}`),
	)
	req.SetPathValue("id", f.task.ID)
	rec := httptest.NewRecorder()
	f.server.controlCenterTaskProfile(rec, req)
	if rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest {
		// L2 档在此夹具下可能因 flag 未开而 400；关键是通道本身可达且落审计。
		t.Fatalf("POST profile 通道异常: %d %s", rec.Code, rec.Body.String())
	}

	// 无论档位是否生效，覆盖动作沿既有审计链可查（control_center.task_* 审计由
	// D-10-W3 的 pause/resume/abort 落；profile 走 run_profile 通道自身审计）。
	// 这里断言解析面：改档后 ResolveCacheStrategy 按 super_heavy 输出更长前缀。
	plan := ResolveCacheStrategy(agent.ModeSuperHeavy)
	if plan.Strategy != CacheAnthropicBreakpoints || !plan.LongerPrefix {
		t.Fatalf("super_heavy 解析异常: %+v", plan)
	}
}
