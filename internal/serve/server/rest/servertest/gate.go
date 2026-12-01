package servertest

import (
	"net/http"
	"strings"

	"github.com/PHPCraftdream/rush/internal/serve/server/hub"
)

// newGate is the single construction path both exported members use, so the
// guard test exercises the same gate the unguarded member returns
// (hub.NewGate; serve.go:315-324 read).
func newGate(opts hub.GateOptions) http.Handler { return hub.NewGate(opts) }

// Gate mounts hub.NewGate with the composer's option surface.
func Gate(opts hub.GateOptions) http.Handler { return newGate(opts) }

// GateWithSubprotocolGuard reproduces serve.go:326-339 (read): ONLY when the
// gate is not UI-auth-wrapped (`if !s.uiAuth`, serve.go:327), a request whose
// Sec-WebSocket-Protocol carries a rush.bearer.* token but does NOT offer
// "rush.v1" is rejected 400. The check is on Sec-WebSocket-Protocol, NOT on
// Authorization. With opts.UIAuth true the guard is bypassed entirely.
func GateWithSubprotocolGuard(opts hub.GateOptions) http.Handler {
	if opts.UIAuth {
		return newGate(opts)
	}
	gate := newGate(opts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hasBearerSubprotocol(r) && !offeredSubprotocol(r, "rush.v1") {
			writeProblem(w, http.StatusBadRequest,
				"{\"type\":\"about:blank\",\"title\":\"Bad Request\",\"status\":400}\n")
			return
		}
		gate.ServeHTTP(w, r)
	})
}

// hasBearerSubprotocol / offeredSubprotocol: verbatim copies of
// apiauth/chain.go:435-444 and :446-454 (unexported there; composer copies
// bridges.go:544-560, read this session).
func hasBearerSubprotocol(r *http.Request) bool {
	for _, value := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, item := range strings.Split(value, ",") {
			if strings.HasPrefix(strings.TrimSpace(item), "rush.bearer.") {
				return true
			}
		}
	}
	return false
}

func offeredSubprotocol(r *http.Request, protocol string) bool {
	for _, value := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, item := range strings.Split(value, ",") {
			if strings.TrimSpace(item) == protocol {
				return true
			}
		}
	}
	return false
}
