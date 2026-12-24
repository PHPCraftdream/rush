package apiauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSecureCompare exercises the constant-time token comparison, including
// the equal-length requirement of subtle.ConstantTimeCompare — mismatched
// lengths must be treated as "not equal" rather than panicking or silently
// truncating.
func TestSecureCompare(t *testing.T) {
	t.Parallel()

	require.True(t, secureCompare("abc123", "abc123"))
	require.False(t, secureCompare("abc123", "abc124"))
	require.False(t, secureCompare("short", "muchlongertoken"))
	require.False(t, secureCompare("muchlongertoken", "short"))
	require.True(t, secureCompare("", ""))
	require.False(t, secureCompare("", "nonempty"))
}

// TestAuthIsValidToken covers the three accepted credential shapes: cookie,
// Authorization: Bearer header, and ?token= query param, now routed through
// secureCompare instead of ==.
func TestAuthIsValidToken(t *testing.T) {
	t.Parallel()

	a := NewAuth()

	t.Run("cookie", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName(r), Value: a.session})
		require.True(t, a.isValid(r))
	})

	t.Run("master token as cookie rejected", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName(r), Value: a.token})
		require.False(t, a.isValid(r))
	})

	t.Run("bearer header", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws", nil)
		r.Header.Set("Authorization", "Bearer "+a.token)
		require.True(t, a.isValid(r))
	})

	t.Run("query param", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws?token="+a.token, nil)
		require.True(t, a.isValid(r))
	})

	t.Run("wrong token rejected", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws?token=nope", nil)
		require.False(t, a.isValid(r))
	})

	t.Run("no credentials rejected", func(t *testing.T) {
		t.Parallel()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws", nil)
		require.False(t, a.isValid(r))
	})
}

// Two servers on one host must not share a cookie name, and the cookie must not
// be the master token.
func TestAuthCookieIsPerPortAndNotTheToken(t *testing.T) {
	t.Parallel()

	a := NewAuth()
	issue := func(host string) *http.Cookie {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/auth", strings.NewReader(`{"token":"`+a.token+`"}`))
		r.Host = host
		w := httptest.NewRecorder()
		a.HandleAuth(w, r)
		require.Equal(t, http.StatusOK, w.Code)
		require.Len(t, w.Result().Cookies(), 1)
		return w.Result().Cookies()[0]
	}
	first, second := issue("127.0.0.1:1111"), issue("127.0.0.1:2222")
	require.NotEqual(t, first.Name, second.Name)
	require.NotEqual(t, a.token, first.Value)
}
