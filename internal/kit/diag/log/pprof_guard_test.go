package log

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGuardPprofRequiresPasswordAndLoopbackHost(t *testing.T) {
	t.Parallel()

	handler := GuardPprof("secret", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		host, password string
		want           int
	}{
		{"localhost:6060", "secret", http.StatusOK},
		{"127.0.0.1:6060", "secret", http.StatusOK},
		{"[::1]:6060", "secret", http.StatusOK},
		{"localhost:6060", "", http.StatusUnauthorized},
		{"localhost:6060", "wrong", http.StatusUnauthorized},
		{"rebound.example:6060", "secret", http.StatusForbidden},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/cmdline", nil)
		r.Host = tc.host
		if tc.password != "" {
			r.SetBasicAuth("pprof", tc.password)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		require.Equal(t, tc.want, w.Code, "%s %q", tc.host, tc.password)
	}
}
