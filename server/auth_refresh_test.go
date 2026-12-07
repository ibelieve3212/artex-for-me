package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// 「用一段时间就被登出」的两个成因，各自的回归：
//  1. 7 天硬过期 + 没有续期 → 活跃会话第八天照样被踢。现在验证通过时会顺手换新。
//  2. /auth/* 的 401（改密时当前密码错）被前端当成会话失效 → 一次输错就登出。
//     后端这边只需保证它确实返回 401 + 业务文案，前端区分逻辑见 api.ts。

// signJWTWithIat 造一张 iat 可控的 token，用来模拟「几天前签发的」。
func signJWTWithIat(t *testing.T, key []byte, iat time.Time) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject:   "ARTEX",
		IssuedAt:  jwt.NewNumericDate(iat),
		ExpiresAt: jwt.NewNumericDate(iat.Add(jwtTTL)),
	}).SignedString(key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return tok
}

func TestRefreshTokenIfStale(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	s := &Server{jwtKey: key}

	t.Run("刚签发的 token 不续期", func(t *testing.T) {
		w := httptest.NewRecorder()
		claims, ok := parseJWT(signJWTWithIat(t, key, time.Now().Add(-time.Hour)), key)
		if !ok {
			t.Fatal("新 token 应当验签通过")
		}
		s.refreshTokenIfStale(w, claims)
		if got := w.Header().Get(authRefreshHeader); got != "" {
			t.Fatalf("不该续期，却下发了 %q", got)
		}
		if len(w.Result().Cookies()) != 0 {
			t.Fatal("不该续期，却写了 cookie")
		}
	})

	t.Run("超过 jwtRefreshAfter 的 token 换一张新的", func(t *testing.T) {
		w := httptest.NewRecorder()
		old := signJWTWithIat(t, key, time.Now().Add(-jwtRefreshAfter-time.Hour))
		claims, ok := parseJWT(old, key)
		if !ok {
			t.Fatal("旧 token 仍在有效期内，应当验签通过")
		}
		s.refreshTokenIfStale(w, claims)

		fresh := w.Header().Get(authRefreshHeader)
		if fresh == "" {
			t.Fatal("应当下发新 token")
		}
		if fresh == old {
			t.Fatal("应当是新签发的一张，不能原样回传")
		}
		freshClaims, ok := parseJWT(fresh, key)
		if !ok {
			t.Fatal("新 token 应当验签通过")
		}
		if age := time.Since(freshClaims.IssuedAt.Time); age > time.Minute {
			t.Fatalf("新 token 的 iat 应当是现在，实际是 %v 前", age)
		}
		// 新 token 的过期时间要跟着往后推，否则续期等于没续。
		if !freshClaims.ExpiresAt.Time.After(claims.ExpiresAt.Time) {
			t.Fatalf("新 token 的 exp(%v) 应当晚于旧 token(%v)",
				freshClaims.ExpiresAt.Time, claims.ExpiresAt.Time)
		}
		ck := w.Result().Cookies()
		if len(ck) != 1 || ck[0].Name != "artex_token" || ck[0].Value != fresh {
			t.Fatalf("cookie 应与响应头一致，实际 %v", ck)
		}
	})

	t.Run("无效 token 不被续期", func(t *testing.T) {
		w := httptest.NewRecorder()
		s.refreshTokenIfStale(w, nil)
		if w.Header().Get(authRefreshHeader) != "" {
			t.Fatal("nil claims 不该续期")
		}
	})
}

// 续期只在验签通过之后发生：过期 token 必须 401，绝不能靠续期被放行。
func TestRequireAuthRejectsExpiredToken(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	s := &Server{jwtKey: key}
	h := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
	}))

	expired := signJWTWithIat(t, key, time.Now().Add(-jwtTTL-time.Hour))
	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+expired)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("过期 token 应得 401，实际 %d", w.Code)
	}
	if w.Header().Get(authRefreshHeader) != "" {
		t.Fatal("过期 token 不得被续期")
	}
}

// 有效但较老的 token 走真实中间件时应当在响应头里拿到新 token，同时请求照常放行。
func TestRequireAuthRefreshesStaleToken(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	s := &Server{jwtKey: key}
	h := s.requireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(200)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/tasks", nil)
	req.Header.Set("Authorization", "Bearer "+signJWTWithIat(t, key, time.Now().Add(-2*jwtRefreshAfter)))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("有效 token 应放行，实际 %d", w.Code)
	}
	if w.Header().Get(authRefreshHeader) == "" {
		t.Fatal("老 token 应触发续期")
	}
}
