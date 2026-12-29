package server

import (
	"crypto/rand"
	"fmt"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	jwtKeyFilename = "jwt.key"
	authPassKey    = "auth.password_hash"
	jwtTTL         = 7 * 24 * time.Hour
	keyChars       = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	// 下限与 setup 页的前端校验一致——校验只放在前端等于没放，直接打 API 就能
	// 绕过。上限是 bcrypt 的硬限制：超过 72 字节 GenerateFromPassword 会返回
	// ErrPasswordTooLong，提前挡掉好过让用户收到一句含义不明的「密码加密失败」。
	minPasswordRunes = 8
	maxPasswordBytes = 72
)

// errDataSourceUnavailable 是密码相关读操作失败时统一的回复。这些 handler 绝不能
// 把"读不到"当成"没有设置"：authInit 曾因此在数据库报错时放行，让未认证请求覆盖
// 掉已有的管理员密码。
const errDataSourceUnavailable = "数据源暂时不可用，请稍后重试"

// 登录限流参数（包级变量便于测试用短窗口确定性触发；生产默认保守）。
var (
	loginBucketCapacity = 5
	loginRefillEvery    = 20 * time.Second
	loginBackoffBase    = 1 * time.Second
	loginBackoffMax     = 30 * time.Second // P1-2：退避封顶 ≤30s，避免误锁唯一管理员过久
	loginLimiterTTL     = 15 * time.Minute
)

const (
	loginLimiterMaxKeys    = 4096            // 有界键数，防伪造 RemoteAddr 打爆内存
	loginLimiterSweepEvery = 2 * time.Minute // TTL 清扫周期
	loginBackoffMaxShift   = 6               // 指数退避最大位移
)

type loginRateEntry struct {
	tokens       float64
	lastRefill   time.Time
	fails        int
	blockedUntil time.Time
	lastSeen     time.Time
}

// loginLimiter 是进程内按 (host, username) 双桶的登录限流账本（有界 map +
// TTL 清扫 + 每次访问无条件 maxKeys 裁剪）。P1-2：同 host 不同用户名互不锁死，
// 同 host 同用户名换源端口仍共享预算；4096 键硬上界与退避桶保护仍在。
// 默认不信任 X-Forwarded-For（可伪造），仅显式 ARTEX_TRUSTED_PROXY 时采信
// 最右一跳，fail-closed。
var loginLimiter = struct {
	mu        sync.Mutex
	entries   map[string]*loginRateEntry
	lastSweep time.Time
}{entries: make(map[string]*loginRateEntry)}

// loginHostFromAddr 去掉端口与 IPv6 方括号，只保留主机部分。
func loginHostFromAddr(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

// trustedProxyEnabled 仅在运维显式设置 ARTEX_TRUSTED_PROXY 为严格真值时才采信
// X-Forwarded-For；默认关闭（fail-closed），非法拼写（如 flase）同样关闭并告警，
// 伪造 XFF 无法影响归桶。
func trustedProxyEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ARTEX_TRUSTED_PROXY")))
	switch v {
	case "", "0", "false", "no", "off", "disabled":
		return false
	case "1", "true", "yes", "on", "enabled":
		return true
	default:
		log.Printf("[auth] ARTEX_TRUSTED_PROXY=%q 不是合法布尔值，按关闭处理（fail-closed）", v)
		return false
	}
}

// trustedProxyCIDRs 解析可选的可信反代 CIDR 白名单（ARTEX_TRUSTED_PROXY_CIDR，
// 逗号分隔）。解析失败一律返回错误并按关闭处理，不允许伪造 XFF 绕过源限流。
func trustedProxyCIDRs() ([]*net.IPNet, error) {
	raw := strings.TrimSpace(os.Getenv("ARTEX_TRUSTED_PROXY_CIDR"))
	if raw == "" {
		return nil, nil
	}
	var out []*net.IPNet
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if !strings.Contains(p, "/") {
			ip := net.ParseIP(p)
			if ip == nil {
				return nil, fmt.Errorf("非法可信代理地址 %q", p)
			}
			if ip.To4() != nil {
				p += "/32"
			} else {
				p += "/128"
			}
		}
		_, cidr, err := net.ParseCIDR(p)
		if err != nil {
			return nil, fmt.Errorf("非法可信代理 CIDR %q: %w", p, err)
		}
		out = append(out, cidr)
	}
	return out, nil
}

// remoteAddrTrustedProxy 判断内核给出的对端 IP 是否属于可信反代集合；
// 未配置 CIDR 白名单时保持旧行为（由部署网络层保证直连不可达）。
func remoteAddrTrustedProxy(remoteAddr string) bool {
	cidrs, err := trustedProxyCIDRs()
	if err != nil {
		log.Printf("[auth] 可信代理 CIDR 配置无效: %v（按不采信 XFF 处理）", err)
		return false
	}
	if len(cidrs) == 0 {
		return true
	}
	ip := net.ParseIP(loginHostFromAddr(remoteAddr))
	if ip == nil {
		return false
	}
	for _, cidr := range cidrs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// loginXFFHost 取 X-Forwarded-For 最右一跳（可信反代追加的真实对端 IP；
// 最左跳客户端可任意伪造）。值必须是合法 IP，否则返回 "" 由调用方回落到
// RemoteAddr，保持 fail-closed。
func loginXFFHost(r *http.Request) string {
	vals := r.Header.Values("X-Forwarded-For")
	if len(vals) == 0 {
		return ""
	}
	parts := strings.Split(strings.Join(vals, ","), ",")
	last := strings.TrimSpace(parts[len(parts)-1])
	if host, _, err := net.SplitHostPort(last); err == nil {
		last = host
	}
	last = strings.TrimSuffix(strings.TrimPrefix(last, "["), "]")
	if net.ParseIP(last) == nil {
		return ""
	}
	return last
}

// loginKeyUsername 截断键中的用户名，防 4KiB 请求体构造超长键打爆有界 map。
// 截断标记避免与恰好同样长度的未截断用户名碰撞；ARTEX 仅 5 字节，永不被截断。
func loginKeyUsername(username string) string {
	const maxKeyUsernameBytes = 128
	if len(username) > maxKeyUsernameBytes {
		return username[:maxKeyUsernameBytes] + "\x01"
	}
	return username
}

// loginRateKey 按 (host, username) 双桶归桶：同 host 不同用户名互不锁死；
// 同 host 同用户名换源端口仍共享预算。host 不含 NUL，NUL 分隔保证键唯一。
func loginRateKey(remoteAddr, username string) string {
	return loginHostFromAddr(remoteAddr) + "\x00" + loginKeyUsername(username)
}

// loginRateKeyFromRequest 核定请求的实际限流键。只有显式 ARTEX_TRUSTED_PROXY
// 时才采信 XFF 最右一跳，否则只用内核给出的 RemoteAddr 主机部分。
func loginRateKeyFromRequest(r *http.Request, username string) string {
	host := loginHostFromAddr(r.RemoteAddr)
	if trustedProxyEnabled() && remoteAddrTrustedProxy(r.RemoteAddr) {
		if xffHost := loginXFFHost(r); xffHost != "" {
			host = xffHost
		}
	}
	return host + "\x00" + loginKeyUsername(username)
}

// loginLimiterSweepLocked 按 2min 周期清扫过期桶（到期且已不在退避窗口）。
func loginLimiterSweepLocked(now time.Time, keepKey string) {
	if !loginLimiter.lastSweep.IsZero() && now.Sub(loginLimiter.lastSweep) < loginLimiterSweepEvery {
		return
	}
	loginLimiter.lastSweep = now
	for k, e := range loginLimiter.entries {
		if k != keepKey && !now.Before(e.blockedUntil) && now.Sub(e.lastSeen) > loginLimiterTTL {
			delete(loginLimiter.entries, k)
		}
	}
}

// loginLimiterPruneLocked 每次持锁访问都无条件执行，不受 loginLimiterSweepEvery
// 早退影响：先清掉已过期的桶，再在达到 maxKeys 时优先淘汰最老的非退避（非活跃）
// 桶，保证 map 长度始终有界且现有退避窗口尽量不被驱逐。
func loginLimiterPruneLocked(now time.Time, keepKey string) {
	for k, e := range loginLimiter.entries {
		if k != keepKey && !now.Before(e.blockedUntil) && now.Sub(e.lastSeen) > loginLimiterTTL {
			delete(loginLimiter.entries, k)
		}
	}
	for len(loginLimiter.entries) >= loginLimiterMaxKeys {
		var victimKey string
		var victim *loginRateEntry
		for k, e := range loginLimiter.entries {
			if k == keepKey {
				continue
			}
			if victim == nil {
				victimKey, victim = k, e
				continue
			}
			vBlocked := now.Before(victim.blockedUntil)
			eBlocked := now.Before(e.blockedUntil)
			if eBlocked != vBlocked {
				if !eBlocked { // 优先淘汰非退避桶
					victimKey, victim = k, e
				}
				continue
			}
			if e.lastSeen.Before(victim.lastSeen) {
				victimKey, victim = k, e
			}
		}
		if victim == nil {
			return
		}
		delete(loginLimiter.entries, victimKey)
	}
}

// allowLogin 返回是否放行及需等待时间（令牌桶 + 失败退避窗口）。
func allowLogin(key string, now time.Time) (bool, time.Duration) {
	loginLimiter.mu.Lock()
	defer loginLimiter.mu.Unlock()
	loginLimiterSweepLocked(now, key)
	loginLimiterPruneLocked(now, key)
	e := loginLimiter.entries[key]
	if e == nil {
		e = &loginRateEntry{tokens: float64(loginBucketCapacity), lastRefill: now}
		loginLimiter.entries[key] = e
	}
	e.lastSeen = now
	if now.Before(e.blockedUntil) {
		return false, e.blockedUntil.Sub(now)
	}
	if now.After(e.lastRefill) {
		e.tokens += now.Sub(e.lastRefill).Seconds() / loginRefillEvery.Seconds()
		if e.tokens > float64(loginBucketCapacity) {
			e.tokens = float64(loginBucketCapacity)
		}
	}
	e.lastRefill = now
	if e.tokens < 1 {
		need := (1 - e.tokens) * loginRefillEvery.Seconds()
		wait := time.Duration(math.Ceil(need)) * time.Second
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	e.tokens--
	return true, 0
}

func recordLoginFailure(key string, now time.Time) {
	loginLimiter.mu.Lock()
	defer loginLimiter.mu.Unlock()
	loginLimiterPruneLocked(now, key)
	e := loginLimiter.entries[key]
	if e == nil {
		e = &loginRateEntry{tokens: float64(loginBucketCapacity), lastRefill: now}
		loginLimiter.entries[key] = e
	}
	e.lastSeen = now
	e.fails++
	if e.fails < 2 {
		return // 首次输错只扣令牌，不立刻退避，避免误伤合法重试
	}
	shift := e.fails - 2
	if shift > loginBackoffMaxShift {
		shift = loginBackoffMaxShift
	}
	backoff := loginBackoffBase << shift
	if backoff <= 0 || backoff > loginBackoffMax {
		backoff = loginBackoffMax
	}
	if until := now.Add(backoff); until.After(e.blockedUntil) {
		e.blockedUntil = until
	}
}

func recordLoginSuccess(key string) {
	loginLimiter.mu.Lock()
	defer loginLimiter.mu.Unlock()
	if e := loginLimiter.entries[key]; e != nil {
		e.fails = 0
		e.blockedUntil = time.Time{}
		e.lastSeen = time.Now()
	}
}

// validatePassword 返回空串表示通过，否则返回可直接展示给用户的中文原因。
func validatePassword(pw string) string {
	if utf8.RuneCountInString(pw) < minPasswordRunes {
		return fmt.Sprintf("密码长度至少 %d 位", minPasswordRunes)
	}
	if len(pw) > maxPasswordBytes {
		return fmt.Sprintf("密码长度不能超过 %d 字节", maxPasswordBytes)
	}
	return ""
}

// loadOrCreateJWTKey reads the 32-byte signing key from keyDir/jwt.key. keyDir is
// the project base dir (next to the executable), NOT the browsable workspace root
// (dataDir) — the signing key must never be listable/downloadable via the file
// manager. Legacy installs kept it at dataDir/jwt.key; if present there and not yet
// at the new location, it is migrated (key preserved, so sessions stay valid) and
// the old file removed so it disappears from the workspace. On first run a random
// key is generated and persisted.
func loadOrCreateJWTKey(keyDir, dataDir string) ([]byte, error) {
	path := filepath.Join(keyDir, jwtKeyFilename)
	// one-time migration out of the old in-workspace location.
	if legacy := filepath.Join(dataDir, jwtKeyFilename); legacy != path {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			if data, rerr := os.ReadFile(legacy); rerr == nil {
				if werr := os.WriteFile(path, data, 0o600); werr == nil {
					_ = os.Remove(legacy)
					log.Printf("[auth] JWT key 已从 %s 迁移到 %s（移出可浏览工作区）", legacy, path)
				}
			}
		}
	}
	if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) >= 32 {
		return []byte(strings.TrimSpace(string(data))), nil
	}
	buf := make([]byte, 32)
	for i := range buf {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(keyChars))))
		if err != nil {
			return nil, fmt.Errorf("generate jwt key: %w", err)
		}
		buf[i] = keyChars[n.Int64()]
	}
	if err := os.WriteFile(path, buf, 0600); err != nil {
		return nil, fmt.Errorf("write jwt key: %w", err)
	}
	log.Printf("[auth] 新 JWT key 已写入 %s", path)
	return buf, nil
}

// signJWT issues a 7-day HS256 token for user ARTEX.
func signJWT(key []byte) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "ARTEX",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(jwtTTL)),
		IssuedAt:  jwt.NewNumericDate(time.Now()),
	}).SignedString(key)
}

// verifyJWT returns true when tokenStr is a valid, non-expired HS256 token.
func verifyJWT(tokenStr string, key []byte) bool {
	t, err := jwt.Parse(tokenStr, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method")
		}
		return key, nil
	})
	return err == nil && t.Valid
}

// extractToken reads the JWT from Authorization: Bearer header or artex_token
// cookie (SSE 同源 EventSource 自动携带该 cookie，web/src/lib/auth.ts 写入)。
// P2-14：移除 ?token= 查询参数载体——query 里的 JWT 会落访问日志、Referer 与
// 浏览器历史；/api/kb/* 的 X-KB-Token 服务令牌面由 requireAuth 单独处理。
func extractToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	if c, err := r.Cookie("artex_token"); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

// requireAuth wraps h with JWT validation.
// /api/auth/* and /api/health are exempt.
func (s *Server) requireAuth(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/auth/") || p == "/api/health" {
			h.ServeHTTP(w, r)
			return
		}
		// I-03（0.15.213）KB 最小服务令牌面：/api/kb/* 额外接受 X-KB-Token
		//（数据目录 0600 文件，不进进程 env）。令牌面只开查重检索与草稿提交，
		// 审批/驳回/列表在 handler 内再用 kbHumanOnly 挡回服务令牌（仅人工 JWT）。
		// worker/task 调用者 token 既不是 JWT 也不持 KB 令牌 ⇒ 这里 401。
		if strings.HasPrefix(p, "/api/kb/") && s.kbTokenMatch(r) {
			h.ServeHTTP(w, r)
			return
		}
		tok := extractToken(r)
		if tok == "" {
			writeErr(w, 401, "未授权")
			return
		}
		if !verifyJWT(tok, s.jwtKey) {
			writeErr(w, 401, "token 无效或已过期")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// GET /api/auth/status — reports whether the admin password has been initialised.
// 读失败必须回 503 而不是 initialized:false：前端在 initialized:false 时会把用户
// 送到 /setup 去设置密码（login/page.tsx），把数据库故障包装成 200 等于把用户往
// 覆盖已有密码的路上推。
func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	hash, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	writeJSON(w, 200, map[string]any{"initialized": hash != ""})
}

// POST /api/auth/init — sets the password for the first time; rejected if already set.
func (s *Server) authInit(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	existing, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if existing != "" {
		writeErr(w, 403, "密码已设置")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	// 0.18.7（A12）：未认证端点收紧到 4 KiB——大 body 打内存的正是这两条。
	if err := decodeMax(r, &req, maxAuthBodyBytes); err != nil || req.Password == "" {
		writeErr(w, 400, "密码不能为空")
		return
	}
	if msg := validatePassword(req.Password); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "密码加密失败")
		return
	}
	// 用 INSERT ... ON CONFLICT DO NOTHING 而不是 upsert：上面那次 GetSetting 只是
	// 快速失败路径，真正"仅首次可设"的保证落在主键约束上。bcrypt 要跑几十毫秒，
	// 这期间别的请求完全可能先把密码设好，而读检查本身也可能因故障而失效。
	inserted, err := pg.InsertSettingIfAbsent(authPassKey, string(hash))
	if err != nil {
		// 未认证端点：底层错误可能含表名/约束/连接信息，只落服务端日志。
		log.Printf("[auth] init 保存密码失败: %v", err)
		writeErr(w, 500, "保存失败")
		return
	}
	if !inserted {
		writeErr(w, 403, "密码已设置")
		return
	}
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		writeErr(w, 500, "token 生成失败")
		return
	}
	setAuthSessionCookie(w, r, tok)
	writeJSON(w, 200, map[string]any{"token": tok})
}

// setAuthSessionCookie 下发 HttpOnly + Secure（https）+ SameSite=Strict 会话 cookie
//（P2-8），浏览器侧不再需要把 JWT 放进 localStorage 或脚本可读 cookie。
func setAuthSessionCookie(w http.ResponseWriter, r *http.Request, tok string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "artex_token",
		Value:    tok,
		Path:     "/",
		MaxAge:   7 * 24 * 60 * 60,
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
	})
}

// authLogout 清除 HttpOnly 会话 cookie（前端退出调用）。
func (s *Server) authLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "artex_token",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/auth/change-password — changes the admin password. Requires a valid
// token (this route is under /api/auth/* which requireAuth exempts, so the token
// is validated here) AND the current password.
func (s *Server) authChangePassword(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	if !verifyJWT(extractToken(r), s.jwtKey) {
		writeErr(w, 401, "未授权")
		return
	}
	var req struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	// 与 authInit / authLogin 同口径：口令接口只需 4KiB，不用 8MiB 通用 decode。
	if err := decodeMax(r, &req, maxAuthBodyBytes); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	if req.NewPassword == "" {
		writeErr(w, 400, "新密码不能为空")
		return
	}
	if msg := validatePassword(req.NewPassword); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	hash, ok, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if !ok || hash == "" {
		writeErr(w, 403, "密码未初始化，请先设置密码")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.OldPassword)); err != nil {
		writeErr(w, 401, "当前密码错误")
		return
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeErr(w, 500, "密码加密失败")
		return
	}
	if err := pg.SetSetting(authPassKey, string(newHash)); err != nil {
		log.Printf("[auth] change-password 保存密码失败: %v", err)
		writeErr(w, 500, "保存失败")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// POST /api/auth/login — validates username/password and returns a JWT.
func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	// 0.18.7（A12）：登录同样未认证，收紧到 4 KiB。
	if err := decodeMax(r, &req, maxAuthBodyBytes); err != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	// P2-6 / S3-23A / P1-2：未认证登录每次一次 bcrypt，先按 (host, username) 双桶
	// 做令牌桶/失败退避（封顶 ≤30s），超限直接 429，不再进入 bcrypt；有界 map +
	// TTL 清扫 + 无条件 maxKeys 裁剪防内存泄漏与退避桶驱逐；放行后再判用户名。
	key := loginRateKeyFromRequest(r, req.Username)
	if allowed, wait := allowLogin(key, time.Now()); !allowed {
		secs := int(math.Ceil(wait.Seconds()))
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		log.Printf("[auth][audit] 登录被限流（(host,username) 令牌桶/失败指数退避）remote=%q user=%q retry_after=%ds",
			r.RemoteAddr, req.Username, secs)
		writeErr(w, 429, "登录尝试过于频繁，请稍后重试")
		return
	}
	if req.Username != "ARTEX" {
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	hash, ok, err := pg.GetSetting(authPassKey)
	if err != nil {
		writeErr(w, 503, errDataSourceUnavailable)
		return
	}
	if !ok || hash == "" {
		writeErr(w, 403, "密码未初始化，请先设置密码")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)); err != nil {
		recordLoginFailure(key, time.Now())
		writeErr(w, 401, "用户名或密码错误")
		return
	}
	recordLoginSuccess(key)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		writeErr(w, 500, "token 生成失败")
		return
	}
	setAuthSessionCookie(w, r, tok)
	writeJSON(w, 200, map[string]any{"token": tok})
}
