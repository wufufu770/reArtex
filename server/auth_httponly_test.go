package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// 红断言：登录与初始化设置密码下发 HttpOnly + SameSite=Strict 的 artex_token cookie，
// 注销清除该 cookie（P2-8）；脚本不再能从前端读到 JWT。
func TestAuthLoginSetsHttpOnlyCookie(t *testing.T) {
	s, pg := taskHallTestServer(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("httponly-pass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	prev, had, err := pg.GetSetting(authPassKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = pg.SetSetting(authPassKey, prev)
		} else {
			_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, authPassKey)
		}
	})
	if err := pg.SetSetting(authPassKey, string(hash)); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"ARTEX","password":"httponly-pass"}`))
	s.authLogin(rec, req)
	if rec.Code != 200 {
		t.Fatalf("登录应 200: %d %s", rec.Code, rec.Body.String())
	}
	var found *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "artex_token" {
			found = c
		}
	}
	if found == nil || !found.HttpOnly || found.SameSite != http.SameSiteStrictMode || found.Path != "/" || found.Value == "" {
		t.Fatalf("登录必须下发 HttpOnly+SameSite=Strict 会话 cookie: %+v", found)
	}
	out := httptest.NewRecorder()
	s.authLogout(out, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil))
	for _, c := range out.Result().Cookies() {
		if c.Name == "artex_token" && (c.MaxAge >= 0 || c.Value != "") {
			t.Fatalf("注销必须清除 HttpOnly cookie: %+v", c)
		}
	}
}
