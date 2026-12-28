// Branch 6 RAM token registry (plan 2.3a of
// docs/plans/2026-12-26-web-server-queue-plan.md). The active-control
// token exists in two forms with one authoritative source: the FULL token
// (epoch + generation id + RAM Call pointer) lives only in the owning
// executor's mailbox; the OPAQUE WIRE token carries no capability beyond
// "aim at this turn" — a stale or forged wire token can at worst fail the
// exact CAS, it never grants anything.
//
// Publication is TRANSITION-DRIVEN: the owning mailbox fires its token
// hook under mb.Mu at every state change (installation itself publishes
// the current state synchronously; then idle→owned, generation advance,
// call pointer replacement, release, hard stop) and this registry's
// Observe records the new live binding atomically — publish and pointer
// bind share one mutex hold. Issued reads are atomic too (Issued returns
// target and pointer together), so a concurrent rotation can never pair an
// old target with a newer pointer.
//
// The wire token is "scope:epoch:generation" — exactly two colons — where
// scope is the opaque pump boot id + '.' + a global instance sequence that
// rotates on every issuance. Two sessions that both snapshotted the SAME
// epoch/generation therefore receive different tokens, a token issued for
// one session never validates against another (the registry is keyed by
// session), and a re-armed call pointer rotates the scope even under an
// unchanged generation id.
//
// The registry is session-scoped and boot-scoped RAM: rebuilt empty on
// every boot, never serialized, never broadcast, never logged, never part
// of queue_hint; served ONLY inside an authorized session snapshot/reply.
// No expiry timer: staleness is detectable only by the exact CAS (plan
// 2.3a invalidation: generation advance, mailbox release, process
// shutdown, session deletion all arrive as transitions or explicit
// invalidations). The issued call pointer is held untyped (the session
// layer must not import the agent layer — check_layers.sh) and is never
// serialized.
//
// No package-level mutable state: every registry is an instance owned by
// one Wired (internal/app/queuewire), constructed with this process's boot
// id.
package queueplan

import (
	"strconv"
	"strings"
	"sync"
)

// ActiveTarget is the plan-2.3a opaque wire token: opaque boot scope +
// epoch + generation id. Wire form "scope:epoch:generation".
type ActiveTarget struct {
	BootID     string `json:"bootId"`
	Epoch      uint64 `json:"epoch"`
	Generation uint64 `json:"generation"`
}

// String renders the opaque wire form.
func (t ActiveTarget) String() string {
	return t.BootID + ":" + strconv.FormatUint(t.Epoch, 10) + ":" + strconv.FormatUint(t.Generation, 10)
}

// ParseActiveTarget parses the opaque wire form: exactly
// scope:epoch:generation with numeric epoch/generation. Anything else is
// invalid — a forged token is a typed stale/invalid answer, never a
// best-effort cancel.
func ParseActiveTarget(s string) (ActiveTarget, bool) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 || parts[0] == "" {
		return ActiveTarget{}, false
	}
	epoch, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return ActiveTarget{}, false
	}
	gen, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return ActiveTarget{}, false
	}
	return ActiveTarget{BootID: parts[0], Epoch: epoch, Generation: gen}, true
}

// TargetVerdict is the exact-token validation answer (plan 2.3a/2.3b):
// every outcome is precise and typed; there is no best-effort cancel.
type TargetVerdict int

const (
	// TargetCurrent: boot scope, epoch and generation all match the live
	// generation — the only verdict allowed to proceed to the exact CAS.
	TargetCurrent TargetVerdict = iota
	// TargetStale: a deterministically different boot scope, epoch or
	// generation (or no live generation at all) — expired{reason:
	// generation_gone}; items are KEPT, no transcript row.
	TargetStale
	// TargetInvalid: the presented token is not a parseable wire token.
	TargetInvalid
)

// ClassifyActiveTarget classifies a presented token against the live
// generation state read from the owning executor in THIS process. live
// valid = the executor currently owns a published generation (an idle
// session has none — the honest absence of plan 2.3a: interrupt with no
// live token is typed-refused, never downgraded to a durable enqueue).
func ClassifyActiveTarget(live ActiveTarget, liveValid bool, presented ActiveTarget, presentedOK bool) TargetVerdict {
	if !presentedOK {
		return TargetInvalid
	}
	if !liveValid || live != presented {
		return TargetStale
	}
	return TargetCurrent
}

// TokenRegistry is the session-scoped, boot-scoped RAM registry of the
// plan-2.3a active targets this process serves, plus the RAM call pointer
// each entry was issued against.
type TokenRegistry struct {
	mu    sync.Mutex
	boot  string
	seq   uint64
	live  map[string]ActiveTarget
	calls map[string]any
}

// NewTokenRegistry builds the registry for one process boot.
func NewTokenRegistry(bootID string) *TokenRegistry {
	return &TokenRegistry{boot: bootID, live: map[string]ActiveTarget{}, calls: map[string]any{}}
}

// BootID is this registry's boot scope prefix: tokens from any other boot
// are deterministically stale (no magic cross-process delivery).
func (r *TokenRegistry) BootID() string { return r.boot }

// Observe records a mailbox-reported token transition (plan 2.3a, fired
// under the mailbox's own lock). A live transition with a non-nil pointer
// (re)issues the session's binding atomically — the scope rotates, so any
// earlier token for the session goes stale; a non-live transition
// (release, hard stop) invalidates.
func (r *TokenRegistry) Observe(sessionID string, epoch, generation uint64, call any, live bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !live || call == nil {
		r.invalidateLocked(sessionID)
		return
	}
	// Unchanged triple + pointer: keep the issued scope, never rotate —
	// a re-fired hook must not stale the token already served.
	if existing, ok := r.live[sessionID]; ok && existing.Epoch == epoch && existing.Generation == generation && r.calls[sessionID] == call {
		return
	}
	r.seq++
	target := ActiveTarget{BootID: r.boot + "." + strconv.FormatUint(r.seq, 10), Epoch: epoch, Generation: generation}
	r.live[sessionID] = target
	r.calls[sessionID] = call
}

// Issued returns the session's issued target and its bound RAM pointer
// ATOMICALLY (one lock hold), so a concurrent rotation can never present
// an old target with a newer pointer. Only live entries exist here.
func (r *TokenRegistry) Issued(sessionID string) (ActiveTarget, any, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.live[sessionID]
	if !ok {
		return ActiveTarget{}, nil, false
	}
	return t, r.calls[sessionID], true
}

// Publish records the current wire token of one session WITHOUT a call
// binding (registry-level tests only; the bridge always uses Observe so
// publish and bind stay atomic).
func (r *TokenRegistry) Publish(sessionID string, t ActiveTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.live[sessionID] = t
	delete(r.calls, sessionID)
}

// Get returns the last issued token of one session.
func (r *TokenRegistry) Get(sessionID string) (ActiveTarget, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.live[sessionID]
	return t, ok
}

// Invalidate drops the entry and its issued pointer (session deletion).
func (r *TokenRegistry) Invalidate(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidateLocked(sessionID)
}

// InvalidateIf drops the entry only when it still holds target — the
// atomic conditional invalidation used after a CAS: if a newer generation
// published between the read and the cancel, the newer binding survives.
func (r *TokenRegistry) InvalidateIf(sessionID string, target ActiveTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if current, ok := r.live[sessionID]; ok && current == target {
		r.invalidateLocked(sessionID)
	}
}

// InvalidateAll drops every entry (wiring shutdown; per-session shutdown
// invalidation also arrives via mailbox hard-stop transitions).
func (r *TokenRegistry) InvalidateAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.live = map[string]ActiveTarget{}
	r.calls = map[string]any{}
}

func (r *TokenRegistry) invalidateLocked(sessionID string) {
	delete(r.live, sessionID)
	delete(r.calls, sessionID)
}
