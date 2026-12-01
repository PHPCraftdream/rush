package servertest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	"github.com/PHPCraftdream/rush/internal/serve/server/hub"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

// TestMuxSplitServesPublicAndProtected proves route DISPATCH separation:
// the public mux cannot reach the protected route and vice versa, and the
// protected route requires a real principal (dispatch semantics, per
// NewAPIHandlerSplit `Scope == "none"` partition, routes.go:173-183, and
// protectAPIRoute routes.go:261-291, both read). The two returned handlers
// are NOT compared for interface equality — dispatch is what is asserted.
// Revert-check: the Scope partition is the loop body at
// rest/api/routes.go:175-179; if a protected route were accidentally added
// to the public mux, protectAPIRoute's missing-principal branch
// (routes.go:265-268) would answer 500, so the public-mux assertion below
// demands exactly 404 — a 500 must fail this test.
func TestMuxSplitServesPublicAndProtected(t *testing.T) {
	mk := func(id, scope string) api.APIRoute {
		return api.APIRoute{
			Method: http.MethodGet, Pattern: "/" + id,
			OperationID: id, Scope: scope, Handler: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) },
		}
	}
	public, protected := MuxSplit([]api.APIRoute{mk("pub", "none"), mk("prot", "read")})
	code := func(h http.Handler, path string, ctx context.Context) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
		return rec.Code
	}
	// The public mux serves the public (scope none) route without a principal.
	if got := code(public, "/api/v1/pub", context.Background()); got != http.StatusOK {
		t.Fatalf("public /api/v1/pub = %d, want 200", got)
	}
	// The public mux must NOT dispatch the protected route: it is not in
	// publicRoutes, so ServeMux answers exactly 404. Accepting anything but
	// 200 here would hide the regression where protectAPIRoute leaks into the
	// public mux and answers 500 — the assertion is deliberately exact.
	if got := code(public, "/api/v1/prot", context.Background()); got != http.StatusNotFound {
		t.Fatalf("public mux /api/v1/prot = %d, want 404 (500 means the protected route leaked into the public mux)", got)
	}
	// The protected mux must NOT dispatch the public route either.
	if got := code(protected, "/api/v1/pub", context.Background()); got == http.StatusOK {
		t.Fatal("protected mux served the public route")
	}
	// The protected route rejects a request with no principal at the handler
	// boundary (500 problem, routes.go:265-268).
	if got := code(protected, "/api/v1/prot", context.Background()); got != http.StatusInternalServerError {
		t.Fatalf("protected /api/v1/prot without principal = %d, want 500", got)
	}
	// A REAL apiauth.Principal with the required scope reaches the handler.
	ctx := apiauth.WithPrincipal(context.Background(), apiauth.Principal{Scopes: []string{"read"}})
	if got := code(protected, "/api/v1/prot", ctx); got != http.StatusOK {
		t.Fatalf("protected /api/v1/prot with read principal = %d, want 200", got)
	}
}

// TestHealthLimitedRateLimitsIndependently: burst 1 => first 200, second 429
// with Retry-After and the busy body, all without any auth chain.
func TestHealthLimitedRateLimitsIndependently(t *testing.T) {
	now := time.Unix(0, 0)
	limit := apiauth.NewRateLimiter(1, 1, func() time.Time { return now })
	public := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := HealthLimited(public, limit, func() time.Time { return now })
	first := httptest.NewRecorder()
	h.ServeHTTP(first, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first = %d, want 200", first.Code)
	}
	second := httptest.NewRecorder()
	h.ServeHTTP(second, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
	if second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" ||
		!bytes.Contains(second.Body.Bytes(), []byte("Too Many Requests")) {
		t.Fatalf("second = %d retry-after=%q body=%s", second.Code, second.Header().Get("Retry-After"), second.Body.String())
	}
}

// TestRewriteRequestIDIsStampedOnRequestAndResponse: downstream sees a
// non-empty X-Request-Id request header; the response carries tracking headers.
func TestRewriteRequestIDIsStampedOnRequestAndResponse(t *testing.T) {
	var seenReq string
	downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenReq = r.Header.Get("X-Request-Id")
		w.WriteHeader(http.StatusOK)
	})
	h := RewriteRequestID(downstream)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil))
	if seenReq == "" || rec.Header().Get("X-Request-Id") == "" {
		t.Fatalf("request id empty: request=%q response=%q", seenReq, rec.Header().Get("X-Request-Id"))
	}
}

// TestChainAuthenticatesStubToken pins the token-auth half of the chain:
// a full Chain round trip with StubVerifier, asserting the principal's
// TokenID equals the MAP VALUE's ID (not raw[5:13]). Fingerprint behavior is
// deliberately NOT asserted here — it is covered independently by
// TestFingerprintAuthStampsTLSPrincipalFromContext so that removing the
// assignment at apiauth/chain.go:464-466 cannot pass by way of Chain's own
// fingerprint calculation at chain.go:329-333.
func TestChainAuthenticatesStubToken(t *testing.T) {
	// Production bearer regex: ^rush_[0-9a-f]{8}\.[A-Za-z0-9_-]{43}$
	// (apiauth/chain.go:138, read). raw[5:13] = "deadbeef" is deliberately
	// DIFFERENT from token.ID to prove the ID used for authentication is the
	// map value's ID, not the raw-slice attribution id (chain.go:283).
	raw := "rush_deadbeef." + strings.Repeat("u", 43)
	token := &config.APIToken{ID: "tokID01"}
	verifier := StubVerifier{Tokens: map[string]config.APIToken{raw: *token}}
	cfg := apiauth.ChainConfig{
		AuthConfig: apiauth.AuthConfig{Verifier: verifier, AllowedTokenIDs: []string{"tokID01"}},
		RPS:        10, Burst: 10, MaxBody: 1 << 20,
		TickerFactory: func(time.Duration) apiauth.Ticker { return nil }, // per apiauth.ChainConfig, read
	}
	auth := ChainMiddleware(cfg)
	protected := func(sink *apiauth.Principal) http.HandlerFunc {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := apiauth.PrincipalFrom(r.Context()); ok {
				*sink = p
			}
		})
	}
	// Plain bearer request through the mounted chain (serve.go:621 shape).
	var got apiauth.Principal
	h := auth(protected(&got))
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/x", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || got.TokenID != "tokID01" {
		t.Fatalf("status=%d TokenID=%q, want 200 and TokenID=tokID01", rec.Code, got.TokenID)
	}
	if got.CertFingerprint != "" {
		t.Fatalf("plain request must carry no CertFingerprint, got %q", got.CertFingerprint)
	}
}

// TestFingerprintAuthStampsTLSPrincipalFromContext exercises the FingerprintAuth
// wrapper INDEPENDENTLY of apiauth.Chain: a preexisting principal is placed in
// the request context and a TLS request with a verified peer certificate is
// driven straight through the wrapper, so the downstream principal's
// CertFingerprint becoming non-empty can only come from FingerprintAuth's own
// assignment (apiauth/chain.go:464: `principal.CertFingerprint = fingerprint`;
// guarded by the VerifiedChains/PeerCertificates check at chain.go:461). Chain's
// own fingerprint calculation (chain.go:329-333) is not mounted in this test —
// if that chain.go:464 assignment is removed or the wrapper is reduced to a
// pass-through, the CertFingerprint stays empty and this test fails.
func TestFingerprintAuthStampsTLSPrincipalFromContext(t *testing.T) {
	cert := selfSignedCert(t)
	var got apiauth.Principal
	downstream := func(sink *apiauth.Principal) http.HandlerFunc {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := apiauth.PrincipalFrom(r.Context()); ok {
				*sink = p
			}
		})
	}
	h := FingerprintAuth(downstream(&got))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/x", nil)
	preexisting := apiauth.Principal{TokenID: "tokID01", Scopes: []string{"read"}}
	req = req.WithContext(apiauth.WithPrincipal(context.Background(), preexisting))
	req.TLS = &tls.ConnectionState{
		HandshakeComplete: true,
		PeerCertificates:  []*x509.Certificate{cert},
		VerifiedChains:    [][]*x509.Certificate{{cert}},
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got.CertFingerprint == "" {
		t.Fatal("FingerprintAuth must stamp CertFingerprint on the preexisting principal for a verified TLS request (apiauth/chain.go:464)")
	}
	if got.TokenID != "tokID01" || len(got.Scopes) != 1 || got.Scopes[0] != "read" {
		t.Fatalf("principal must be the preexisting one, got TokenID=%q Scopes=%v", got.TokenID, got.Scopes)
	}
	// Pass-through branch: without TLS the same wrapper must leave the
	// fingerprint empty — proving the guard is NOT unconditional.
	reqNoTLS := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/x", nil).
		WithContext(apiauth.WithPrincipal(context.Background(), preexisting))
	var gotNoTLS apiauth.Principal
	hNoTLS := FingerprintAuth(downstream(&gotNoTLS))
	recNoTLS := httptest.NewRecorder()
	hNoTLS.ServeHTTP(recNoTLS, reqNoTLS)
	if recNoTLS.Code != http.StatusOK {
		t.Fatalf("pass-through status = %d, want 200", recNoTLS.Code)
	}
	if gotNoTLS.CertFingerprint != "" {
		t.Fatalf("request without TLS must carry no CertFingerprint, got %q", gotNoTLS.CertFingerprint)
	}
	if gotNoTLS.TokenID != "tokID01" {
		t.Fatalf("pass-through must still deliver the preexisting principal, got TokenID=%q", gotNoTLS.TokenID)
	}
}

func selfSignedCert(t *testing.T) *x509.Certificate {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "parity"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// TestGateSubprotocolGuardRejectsBearerWithoutRushV1 pins the guard WITHOUT
// a Hub and WITHOUT relying on nil-Hub accidents: CheckOrigin rejects any
// request carrying an explicit foreign Origin (hub/gate.go:53,73-81, read —
// gorilla's Upgrader checks origin BEFORE hijacking, so the gate answers a
// deterministic 403 on the httptest recorder and a nil Hub/nil Workers is
// never reached). The valid-subprotocol request must therefore pass the
// subprotocol guard and die at the gate's origin check with 403 (NOT 400 —
// a 400 would mean the guard misfired). UIAuth must bypass the guard, and
// the unguarded `Gate` member is tested through its own exported call.
func TestGateSubprotocolGuardRejectsBearerWithoutRushV1(t *testing.T) {
	rejectForeignOrigin := func(r *http.Request) bool { return r.Header.Get("Origin") == "" }
	// Well-formed upgrade request (valid Sec-WebSocket-Key/Version so the
	// gate's handshake pre-checks pass and ONLY the origin decision lands).
	req := func(sub ...string) *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/ws", nil)
		r.Header.Set("Sec-WebSocket-Protocol", strings.Join(sub, ", "))
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==") // RFC 6455 example key
		r.Header.Set("Origin", "https://foreign.example")
		return r
	}
	h := GateWithSubprotocolGuard(hub.GateOptions{CheckOrigin: rejectForeignOrigin})
	// Bearer subprotocol without rush.v1: the guard answers 400 before the gate.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req("rush.bearer.abcdefgh"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("guard status = %d, want 400", rec.Code)
	}
	// Valid subprotocol: the guard passes it through; hub.NewGate's origin
	// check rejects the foreign Origin with 403. 400 would be a guard failure.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req("rush.bearer.abcdefgh", "rush.v1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("valid-subprotocol status = %d, want 403 from CheckOrigin (guard passed)", rec.Code)
	}
	// The exported `Gate` member itself (not only the shared guarded path).
	rec = httptest.NewRecorder()
	Gate(hub.GateOptions{CheckOrigin: rejectForeignOrigin}).ServeHTTP(rec, req("rush.v1"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Gate status = %d, want 403 from CheckOrigin", rec.Code)
	}
	// UIAuth=true bypasses the subprotocol guard entirely (serve.go:327):
	// the bearer-without-rush.v1 request must reach the gate and get 403
	// from CheckOrigin, NOT 400 from the guard.
	ui := GateWithSubprotocolGuard(hub.GateOptions{UIAuth: true, CheckOrigin: rejectForeignOrigin})
	rec = httptest.NewRecorder()
	ui.ServeHTTP(rec, req("rush.bearer.abcdefgh"))
	if rec.Code == http.StatusBadRequest {
		t.Fatal("UIAuth gate must bypass the subprotocol guard (serve.go:327)")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("UIAuth gate status = %d, want 403 from CheckOrigin", rec.Code)
	}
}
