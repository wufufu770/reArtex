package server

// S3-23A 发现 1 / P1-2：登录限流内存无界与随机用户名驱逐 ARTEX 退避桶。
// 先钉断言再改实现：键为 (host, username) 双桶，每次 allowLogin 无条件裁剪
// 有界 map，且随机用户名不得驱逐已处于退避窗口的 ARTEX 桶。

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func r23bResetLoginLimiter(t *testing.T) {
	t.Helper()
	loginLimiter.mu.Lock()
	origEntries, origSweep := loginLimiter.entries, loginLimiter.lastSweep
	loginLimiter.entries = make(map[string]*loginRateEntry)
	loginLimiter.lastSweep = time.Time{}
	loginLimiter.mu.Unlock()
	t.Cleanup(func() {
		loginLimiter.mu.Lock()
		loginLimiter.entries, loginLimiter.lastSweep = origEntries, origSweep
		loginLimiter.mu.Unlock()
	})
}

func TestR23BLoginLimiterMaxKeysPrunedWithoutSweep(t *testing.T) {
	r23bResetLoginLimiter(t)
	now := time.Now()
	protected := loginRateKey("203.0.113.10:4444", "ARTEX")
	loginLimiter.mu.Lock()
	// 把 lastSweep 设成 now：2min TTL 清扫必须早退，以钉住「裁剪不能依赖清扫窗口」。
	loginLimiter.lastSweep = now
	loginLimiter.entries[protected] = &loginRateEntry{
		tokens: 0, lastRefill: now, fails: 2,
		blockedUntil: now.Add(5 * time.Minute), lastSeen: now,
	}
	for i := 0; i < loginLimiterMaxKeys-1; i++ {
		k := fmt.Sprintf("r23b-fresh-host-%d", i)
		loginLimiter.entries[k] = &loginRateEntry{
			tokens: float64(loginBucketCapacity), lastRefill: now, lastSeen: now,
		}
	}
	before := len(loginLimiter.entries)
	loginLimiter.mu.Unlock()
	if before != loginLimiterMaxKeys {
		t.Fatalf("夹具应把 map 填到上限 %d，实得 %d", loginLimiterMaxKeys, before)
	}

	const newcomer = "r23b-newcomer-host"
	allowed, _ := allowLogin(newcomer, now)
	if !allowed {
		t.Fatal("新 host 首次登录应放行")
	}
	loginLimiter.mu.Lock()
	size := len(loginLimiter.entries)
	keptNewcomer := loginLimiter.entries[newcomer] != nil
	keptProtected := loginLimiter.entries[protected] != nil
	sweepUnchanged := loginLimiter.lastSweep.Equal(now)
	loginLimiter.mu.Unlock()
	if size > loginLimiterMaxKeys {
		t.Fatalf("allowLogin 必须在清扫早退时仍裁剪到上限：len=%d limit=%d", size, loginLimiterMaxKeys)
	}
	if !keptNewcomer || !keptProtected || !sweepUnchanged {
		t.Fatalf("裁剪语义异常：newcomer=%v protected=%v sweepUnchanged=%v", keptNewcomer, keptProtected, sweepUnchanged)
	}
	if allowed, wait := allowLogin(protected, now); allowed || wait < 4*time.Minute {
		t.Fatalf("ARTEX 退避桶不得被新键驱逐：allowed=%v wait=%v", allowed, wait)
	}
}

func TestR23BRandomUsernamesBoundedAndDoNotEvictBackoff(t *testing.T) {
	s, pg := fixP0IsolatedServer(t)
	const goodPassword = "R23B-Correct-Horse-2026"
	hash, err := bcrypt.GenerateFromPassword([]byte(goodPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	prevHash, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSetting(authPassKey, string(hash)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.SetSetting(authPassKey, prevHash) })

	origCap, origRefill := loginBucketCapacity, loginRefillEvery
	origBase, origMax, origTTL := loginBackoffBase, loginBackoffMax, loginLimiterTTL
	t.Cleanup(func() {
		loginBucketCapacity, loginRefillEvery = origCap, origRefill
		loginBackoffBase, loginBackoffMax, loginLimiterTTL = origBase, origMax, origTTL
	})
	loginBucketCapacity, loginRefillEvery = 4, time.Hour
	loginBackoffBase, loginBackoffMax, loginLimiterTTL = 4*time.Second, 30*time.Second, 15*time.Minute
	r23bResetLoginLimiter(t)

	const artexRemote = "203.0.113.77:5555"
	doLogin := func(remote, xff, username, password string) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"username":%s,"password":%s}`, strconv.Quote(username), strconv.Quote(password))
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
		req.RemoteAddr = remote
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		s.authLogin(rec, req)
		return rec
	}

	// 先在 distinct host 上把 ARTEX 桶打进指数退避。
	if rec := doLogin(artexRemote, "", "ARTEX", "wrong-1"); rec.Code != 401 {
		t.Fatalf("首次失败期望 401，实得 %d", rec.Code)
	}
	if rec := doLogin(artexRemote, "", "ARTEX", "wrong-2"); rec.Code != 401 {
		t.Fatalf("二次失败期望 401，实得 %d", rec.Code)
	}
	if rec := doLogin(artexRemote, "", "ARTEX", goodPassword); rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("退避窗口内期望 429+Retry-After，实得 %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// 大量随机用户名 + 不同源 host：不得让 map 无界增长，也不得驱逐 ARTEX 退避桶。
	for i := 0; i < loginLimiterMaxKeys+40; i++ {
		remote := fmt.Sprintf("198.51.%d.%d:%d", i/250+1, i%250+1, 10000+i%100)
		rec := doLogin(remote, fmt.Sprintf("10.%d.%d.%d", i/65025, (i/255)%250, i%250), fmt.Sprintf("random-user-%d", i), "nope")
		if rec.Code != 401 {
			t.Fatalf("随机用户名第 %d 次期望 401，实得 %d %s", i, rec.Code, rec.Body.String())
		}
	}
	loginLimiter.mu.Lock()
	size := len(loginLimiter.entries)
	loginLimiter.mu.Unlock()
	if size > loginLimiterMaxKeys {
		t.Fatalf("随机用户名导致限流 map 无界增长：len=%d limit=%d", size, loginLimiterMaxKeys)
	}
	if rec := doLogin(artexRemote, "", "ARTEX", goodPassword); rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("随机用户名驱逐了 ARTEX 退避桶：实得 %d %s", rec.Code, rec.Body.String())
	}

	// P1-2：限流键为 (host, username) 双桶。同 host 换用户名互不锁死；
	// 同 host 同用户名换源端口 / 伪造 XFF（未显式信任代理）仍共享预算。
	const sharedHost = "192.0.2.99"
	for i := 0; i < loginBucketCapacity+2; i++ {
		rec := doLogin(fmt.Sprintf("%s:%d", sharedHost, 4000+i), "1.2.3.4", fmt.Sprintf("random-%d", i), "bad")
		if rec.Code != 401 {
			t.Fatalf("同 host 不同用户名第 %d 次应独立预算返回 401，实得 %d", i, rec.Code)
		}
	}
	for i := 0; i < loginBucketCapacity; i++ {
		rec := doLogin(fmt.Sprintf("%s:%d", sharedHost, 5000+i), "1.2.3.4", "shared-user", "bad")
		if rec.Code != 401 {
			t.Fatalf("同 host 同用户名第 %d 次（预算内）期望 401，实得 %d", i, rec.Code)
		}
	}
	shared := doLogin(sharedHost+":5555", "203.0.113.1, 198.51.100.2", "shared-user", "bad")
	if shared.Code != 429 || shared.Header().Get("Retry-After") == "" {
		t.Fatalf("同 host 同用户名换端口/伪造 XFF 仍应 429+Retry-After，实得 %d %s", shared.Code, shared.Body.String())
	}
	spoofed := doLogin(sharedHost+":5555", "203.0.113.1, 198.51.100.2", "ARTEX", goodPassword)
	if spoofed.Code != 200 || !strings.Contains(spoofed.Body.String(), `"token"`) {
		t.Fatalf("同 host 未被限流的 ARTEX 桶应正常签发 JWT（伪造 XFF 不影响默认键），实得 %d %s", spoofed.Code, spoofed.Body.String())
	}

	// 合法登录在全新 host 上仍正常签发 JWT。
	okRec := doLogin("192.0.2.200:1234", "", "ARTEX", goodPassword)
	if okRec.Code != 200 || !strings.Contains(okRec.Body.String(), `"token"`) {
		t.Fatalf("全新 host 合法登录应 200，实得 %d %s", okRec.Code, okRec.Body.String())
	}
}
