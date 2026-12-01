package servertest

import (
	"net/http"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
)

// ChainMiddleware is the curried auth chain (serve.go:599-603 builds auth :=
// Chain(ChainConfig{...}); mounted as auth(apiauth.FingerprintAuth(protected))
// at serve.go:621, both read).
func ChainMiddleware(cfg apiauth.ChainConfig) func(http.Handler) http.Handler {
	return apiauth.Chain(cfg) // apiauth/chain.go:140
}

// FingerprintAuth re-exports the fingerprint middleware the composer layers
// inside the chain (serve.go:621). apiauth.FingerprintAuth decorates the
// principal ONLY when r.TLS carries verified chains (apiauth/chain.go:459-472,
// read; the CertFingerprint assignment is chain.go:464-466); it is otherwise a
// pass-through — the parity test demonstrates both branches so it is
// demonstrably NOT a no-op (§5.4).
func FingerprintAuth(next http.Handler) http.Handler { return apiauth.FingerprintAuth(next) }

// StubVerifier is a bounded, SAFE fake apiauth.TokenVerifier (interface
// apiauth/chain.go:73-77, read). Accurate semantics of the production
// authenticate() (apiauth/chain.go:239-330, read):
//   - the request id used for FAILURE ATTRIBUTION is token[5:13]
//     (chain.go:283); it is NEVER equality-checked against the returned
//     token's ID;
//   - acceptance requires: VerifyAPIToken ok, and allowedID(cfg.AllowedTokenIDs,
//     t.ID) (chain.go:289) — and allowedID accepts ANY id when the list is
//     empty (chain.go:342-347);
//   - ShowAPIToken(t.ID) must succeed for a non-bootstrap principal
//     (chain.go:297-303).
//
// The stub does NOT model time: `now` is ignored, tokens never expire, and
// StillValid relies on ShowAPIToken's RevokedAt/Expires (chain.go:377-388).
// The len(raw) >= 13 guard makes the stub panic-free for short keys
// (production authenticate would slice token[5:13]; the guard is stub-local).
type StubVerifier struct{ Tokens map[string]config.APIToken }

func (s StubVerifier) VerifyAPIToken(raw string, now time.Time) (config.APIToken, bool, error) {
	if len(raw) < 13 {
		return config.APIToken{}, false, config.ErrInvalidAPIToken
	}
	t, ok := s.Tokens[raw]
	if !ok {
		return config.APIToken{}, false, config.ErrInvalidAPIToken
	}
	return t, true, nil
}
func (StubVerifier) Touch(string) {}
func (s StubVerifier) ShowAPIToken(id string) (config.APIToken, error) {
	for _, t := range s.Tokens {
		if t.ID == id {
			return t, nil
		}
	}
	return config.APIToken{}, config.ErrAPITokenNotFound
}
