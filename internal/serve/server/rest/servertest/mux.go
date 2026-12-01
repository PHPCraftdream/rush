package servertest

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

// MuxSplit is the public/protected route split the composer mounts
// (serve.go:614: public, protected := NewAPIHandlerSplit(routes); read).
func MuxSplit(routes []api.APIRoute) (public http.Handler, protected http.Handler) {
	return api.NewAPIHandlerSplit(routes) // rest/api/routes.go:173-183
}

// HealthLimited mirrors serve.go:619-630 (read): /api/v1/health is served by
// the PUBLIC handler behind its own rate limiter, independently of the chain.
func HealthLimited(public http.Handler, limit *apiauth.RateLimiter, now func() time.Time) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retry := limit.Allow("ip:"+sourceIP(r.RemoteAddr), now()); retry > 0 {
			retryResponse(w, retry)
			return
		}
		public.ServeHTTP(w, r)
	})
}

// RewriteRequestID mirrors the composer rewrite arm serve.go:632-643 (read):
// wrap the writer, stamp response headers, clone the request with the
// generated X-Request-Id, then dispatch to the mux.
func RewriteRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			idResponse := &api.APITrackingWriter{ResponseWriter: w} // composer alias bridges.go:101
			apiauth.SetAPIResponseHeaders(idResponse, r)            // apiauth/response.go:55
			idRequest := r.Clone(r.Context())
			idRequest.Header = r.Header.Clone()
			idRequest.Header.Set("X-Request-Id", idResponse.Header().Get("X-Request-Id"))
			next.ServeHTTP(idResponse, idRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- private helpers: exact copies of unexported apiauth/composer code ----

const authBusyBody = "{\"type\":\"about:blank\",\"title\":\"Too Many Requests\",\"status\":429}\n" // apiauth/chain.go:135

// sourceIP: verbatim copy of apiauth/ratelimit.go:11-15 (unexported there).
func sourceIP(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err == nil {
		return host
	}
	return remote
}

func writeProblem(w http.ResponseWriter, status int, body string) { // apiauth/chain.go:359-363
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func retryResponse(w http.ResponseWriter, d time.Duration) { // apiauth/chain.go:365-371
	if d < time.Second {
		d = time.Second
	}
	w.Header().Set("Retry-After", strconv.Itoa(int((d+time.Second-1)/time.Second)))
	writeProblem(w, 429, authBusyBody)
}
