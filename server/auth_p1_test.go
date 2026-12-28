package server

// P1-2：登录限流按 host 单桶可在反代/同 NAT 下锁死唯一管理员 ARTEX。
// 先钉断言再改实现：限流键必须是 (host, username) 双桶、退避封顶 ≤30s、
// X-Forwarded-For 仅在显式 ARTEX_TRUSTED_PROXY 时采信最右一跳。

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

const p12GoodPassword = "P12-Correct-Horse-2026"

func p12AuthFixture(t *testing.T) (*Server, func(remote, xff, username, password string) *httptest.ResponseRecorder) {
	t.Helper()
	t.Setenv("ARTEX_TRUSTED_PROXY", "")
	s, pg := fixP0IsolatedServer(t)
	hash, err := bcrypt.GenerateFromPassword([]byte(p12GoodPassword), bcrypt.MinCost)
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
	loginBucketCapacity, loginRefillEvery = 5, 20*time.Second
	// 短退避便于同进程连续打满令牌桶而不被时间窗卡住；退避封顶断言另用生产默认值。
	loginBackoffBase, loginBackoffMax, loginLimiterTTL = time.Nanosecond, 30*time.Second, 15*time.Minute
	r23bResetLoginLimiter(t)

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
	return s, doLogin
}

func assertP12RetryAfterWithinCap(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != 429 {
		t.Fatalf("期望 429，实得 %d %s", rec.Code, rec.Body.String())
	}
	secs, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || secs < 1 || secs > 30 {
		t.Fatalf("429 的 Retry-After 必须在 [1,30] 秒内，实得 %q (err=%v)", rec.Header().Get("Retry-After"), err)
	}
}

func TestP12SameHostDifferentUsernamesDoNotLockAdmin(t *testing.T) {
	s, doLogin := p12AuthFixture(t)

	// 键必须含用户名：同 host 换用户名不同桶，同 host 同用户名换端口同桶。
	if loginRateKey("203.0.113.88:4000", "ARTEX") == loginRateKey("203.0.113.88:4001", "random-user") {
		t.Fatal("限流键必须按 (host, username) 双桶区分不同用户名")
	}
	if loginRateKey("203.0.113.88:4000", "ARTEX") != loginRateKey("203.0.113.88:5000", "ARTEX") {
		t.Fatal("同 host 同用户名换源端口仍应归同一桶")
	}

	// 反代/同 NAT 场景：同一 host 连续打 7 次 ARTEX 错密码。
	const natHost = "203.0.113.88"
	for i := 0; i < 7; i++ {
		rec := doLogin(fmt.Sprintf("%s:%d", natHost, 4000+i), "1.2.3.4", "ARTEX", "wrong-password")
		if i < loginBucketCapacity {
			if rec.Code != 401 {
				t.Fatalf("ARTEX 第 %d 次错密码期望 401，实得 %d %s", i+1, rec.Code, rec.Body.String())
			}
			continue
		}
		assertP12RetryAfterWithinCap(t, rec)
	}
	assertP12RetryAfterWithinCap(t, doLogin(natHost+":4100", "", "ARTEX", p12GoodPassword))

	// ARTEX 桶被限流时，同 host 的其他用户名绝不能被连带锁死。
	if rec := doLogin(natHost+":4101", "", "someone-else", "wrong"); rec.Code != 401 {
		t.Fatalf("同 host 不同用户名不得被 ARTEX 桶连坐：期望 401，实得 %d %s", rec.Code, rec.Body.String())
	}

	// 反向：同 host 上把任意用户名的预算打光，ARTEX 合法登录必须照常签发 JWT。
	const adminHost = "192.0.2.50"
	for i := 0; i < loginBucketCapacity; i++ {
		if rec := doLogin(fmt.Sprintf("%s:%d", adminHost, 5000+i), "", "guest", "wrong"); rec.Code != 401 {
			t.Fatalf("guest 第 %d 次期望 401，实得 %d", i+1, rec.Code)
		}
	}
	assertP12RetryAfterWithinCap(t, doLogin(adminHost+":5099", "", "guest", "wrong"))
	ok := doLogin(adminHost+":5100", "", "ARTEX", p12GoodPassword)
	if ok.Code != 200 || !strings.Contains(ok.Body.String(), `"token"`) {
		t.Fatalf("同 host 其他用户耗尽预算不得锁死 ARTEX 合法登录：期望 200，实得 %d %s", ok.Code, ok.Body.String())
	}
	_ = s
}

func TestP12RandomUsernamesOnSharedHostDoNotEvictARTEXBackoff(t *testing.T) {
	_, doLogin := p12AuthFixture(t)
	origBase := loginBackoffBase
	t.Cleanup(func() { loginBackoffBase = origBase })
	loginBackoffBase = 2 * time.Second

	const sharedHost = "203.0.113.99"
	if rec := doLogin(sharedHost+":4444", "", "ARTEX", "wrong-1"); rec.Code != 401 {
		t.Fatalf("ARTEX 首次失败期望 401，实得 %d", rec.Code)
	}
	if rec := doLogin(sharedHost+":4445", "", "ARTEX", "wrong-2"); rec.Code != 401 {
		t.Fatalf("ARTEX 二次失败期望 401，实得 %d", rec.Code)
	}
	assertP12RetryAfterWithinCap(t, doLogin(sharedHost+":4446", "", "ARTEX", p12GoodPassword))

	// 同一 host 上以大量随机用户名攻击：不得共享 ARTEX 桶，也不得驱逐其退避桶。
	for i := 0; i < 12; i++ {
		rec := doLogin(fmt.Sprintf("%s:%d", sharedHost, 5000+i), "", fmt.Sprintf("rand-%d", i), "nope")
		if rec.Code != 401 {
			t.Fatalf("同 host 随机用户名第 %d 次应独立预算返回 401，实得 %d %s", i, rec.Code, rec.Body.String())
		}
	}
	now := time.Now()
	for i := 12; i < loginLimiterMaxKeys+40; i++ {
		allowLogin(loginRateKey(sharedHost, fmt.Sprintf("rand-%d", i)), now)
	}
	loginLimiter.mu.Lock()
	size := len(loginLimiter.entries)
	loginLimiter.mu.Unlock()
	if size > loginLimiterMaxKeys {
		t.Fatalf("随机用户名导致限流 map 无界增长：len=%d limit=%d", size, loginLimiterMaxKeys)
	}
	assertP12RetryAfterWithinCap(t, doLogin(sharedHost+":4447", "", "ARTEX", p12GoodPassword))
}

func TestP12LoginBackoffCappedAt30Seconds(t *testing.T) {
	t.Setenv("ARTEX_TRUSTED_PROXY", "")
	r23bResetLoginLimiter(t)
	if loginBackoffMax > 30*time.Second {
		t.Fatalf("生产默认退避封顶必须 ≤30s，实得 %v", loginBackoffMax)
	}

	// 用生产默认退避参数连续累积失败，钉住每级退避都 ≤30s。
	key := loginRateKey("203.0.113.100:1", "ARTEX")
	now := time.Now()
	for i := 0; i < 20; i++ {
		recordLoginFailure(key, now)
		loginLimiter.mu.Lock()
		e := loginLimiter.entries[key]
		loginLimiter.mu.Unlock()
		if i == 0 {
			if !e.blockedUntil.IsZero() {
				t.Fatalf("首次失败不应立刻退避，实得 %v", e.blockedUntil.Sub(now))
			}
			continue
		}
		wait := e.blockedUntil.Sub(now)
		if wait <= 0 || wait > 30*time.Second {
			t.Fatalf("第 %d 次失败后退避必须落在 (0,30s]，实得 %v", i+1, wait)
		}
		if i == 6 && wait <= 16*time.Second {
			t.Fatalf("第 7 次失败后应接近 30s 封顶，实得 %v", wait)
		}
	}

	// HTTP 面同样不能出现超 30s 的 Retry-After。
	_, doLogin := p12AuthFixture(t)
	for i := 0; i < 7; i++ {
		rec := doLogin("203.0.113.101:5555", "", "ARTEX", "wrong")
		if i < loginBucketCapacity && rec.Code != 401 {
			t.Fatalf("第 %d 次期望 401，实得 %d", i+1, rec.Code)
		}
		if i >= loginBucketCapacity {
			assertP12RetryAfterWithinCap(t, rec)
		}
	}
}

func TestP12TrustedProxyXFFRightmostHop(t *testing.T) {
	_, doLogin := p12AuthFixture(t)
	const remote = "198.51.100.10:4000"

	// 默认 fail-closed：不信任 XFF，同 RemoteAddr 不同 XFF 共享同一桶。
	for i := 0; i < loginBucketCapacity; i++ {
		xff := fmt.Sprintf("9.9.9.9, 203.0.113.%d", 10+i)
		if rec := doLogin(remote, xff, "untrusted-user", "wrong"); rec.Code != 401 {
			t.Fatalf("默认不信任 XFF 时第 %d 次期望 401，实得 %d", i+1, rec.Code)
		}
	}
	assertP12RetryAfterWithinCap(t, doLogin(remote, "8.8.8.8, 203.0.113.99", "untrusted-user", "wrong"))

	// 显式 ARTEX_TRUSTED_PROXY 才采信最右一跳，最左伪造不影响归桶。
	t.Setenv("ARTEX_TRUSTED_PROXY", "1")
	for i := 0; i < loginBucketCapacity; i++ {
		if rec := doLogin(remote, fmt.Sprintf("1.1.1.%d, 203.0.113.30", i+1), "ARTEX", "wrong"); rec.Code != 401 {
			t.Fatalf("可信代理右跳 .30 第 %d 次期望 401，实得 %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	assertP12RetryAfterWithinCap(t, doLogin(remote, "203.0.113.200, 203.0.113.30", "ARTEX", p12GoodPassword))
	ok := doLogin(remote, "2.2.2.2, 203.0.113.40", "ARTEX", p12GoodPassword)
	if ok.Code != 200 || !strings.Contains(ok.Body.String(), `"token"`) {
		t.Fatalf("可信代理下不同最右跳应独立归桶并正常登录，实得 %d %s", ok.Code, ok.Body.String())
	}

	// 非法 XFF fail-closed 回落到 RemoteAddr host，不予采信。
	const directRemote = "198.51.100.11:4000"
	for i := 0; i < loginBucketCapacity; i++ {
		if rec := doLogin(directRemote, "not-an-ip", "ARTEX", "wrong"); rec.Code != 401 {
			t.Fatalf("非法 XFF 回落第 %d 次期望 401，实得 %d", i+1, rec.Code)
		}
	}
	assertP12RetryAfterWithinCap(t, doLogin("198.51.100.11:4001", "", "ARTEX", p12GoodPassword))
}
