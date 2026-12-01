package titlegen

import (
	"log/slog"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
)

// joinAfterDisarmSeam is the test-only seam; nil in production. Formerly
// the agent root package's turnTitleJoinAfterDisarmSeam var; tests install
// it via SetJoinAfterDisarmHook.
var joinAfterDisarmSeam func()

// SetJoinAfterDisarmHook installs (or, with nil, clears) the test-only seam
// that fires immediately after the joiner disarms the stream watchdog.
// Replaces the former package-level mutable var turnTitleJoinAfterDisarmSeam
// in the agent root package.
func SetJoinAfterDisarmHook(f func()) { joinAfterDisarmSeam = f }

// Joiner owns the bounded join that waits for the title-generation
// goroutine Gen.Start launched. Unlike checkpoint/peak-hours/
// UI-notify this one carries a real historical fragility, so its
// extraction preserves the exact defer-registration SITE in runTurn, not
// just its behaviour: only the deferred call's target changed (a closure
// became a method value); the `defer` statement itself stays at the
// identical point in runTurn's sequence of defers, which is what the
// ordering below depends on.
//
// Join() is a named function called from TWO places (task #525): once
// deferred, once explicit right before runTurn's own final cancel(). The
// join used to exist only as a defer, and runTurn calls cancel() EXPLICITLY
// near its end -- before any defer runs -- so on the success path titleCtx
// (derived from genCtx) was already cancelled by the time anything waited
// for it. The observed failure: a session left "Untitled Session" with
// "Error generating title with fast model; trying next err=context
// canceled" for both models. It surfaced as a ~1-in-27 flake only because
// the mock in the older test answers instantly and usually wins that race.
//
// So the success path joins BEFORE that explicit cancel, and the defer
// remains for every early return that never reaches it. sync.Once keeps a
// turn from paying the grace period twice.
//
// It stays bounded, which is what the original P1-B fix added:
// Generate's attempts are blocking agent.Stream calls with no timeout
// of their own, so a provider that ignores context cancellation never
// returns, and waiting unconditionally once held runTurn -- and with it
// Run, the session's mailbox ownership and its OS lock -- open forever on a
// turn whose work had finished.
//
// Abandoning the goroutine no longer loses the title. That used to be the
// trade (and why shortening this constant looked expensive): the title's
// context was derived from genCtx, so runTurn's cancel() -- which fires the
// instant the join gives up -- killed the in-flight request and the title
// with it. Gen.Start now derives the title's context with
// context.WithoutCancel, so the goroutine keeps running after the join
// gives up, finishes on its own budget, and still persists (and publishes)
// its result. What the grace now costs is only how long runTurn is held
// open past its own work, never whether the session ends up titled.
//
// disarm() is called FIRST inside the Once body, on every path that reaches
// it -- not just the success path -- because Join() is called both
// explicitly (success path) and via the deferred call (every early return).
// The turn's real work is finished by the time ANY caller of Join() runs;
// all that remains is this bounded wait and the eventual cancel().
// --timeout-hard-cap is absolute from turn start rather than idle-based, so
// without disarming first, the wait alone could push a turn that finished
// just inside the cap over it -- firing a stall dump for a turn that had
// already finished, and cancelling the very title being waited for. The
// goroutine still exits on genCtx and is still joined by the caller's own
// deferred `<-wd.Done` regardless of disarm.
type Joiner struct {
	wd            watchdog.StreamWatchdog
	done          chan struct{}
	overrideGrace time.Duration
	sessionID     string

	once sync.Once
}

func NewJoiner(wd watchdog.StreamWatchdog, done chan struct{}, overrideGrace time.Duration, sessionID string) *Joiner {
	return &Joiner{wd: wd, done: done, overrideGrace: overrideGrace, sessionID: sessionID}
}

func (j *Joiner) Join() {
	j.once.Do(func() {
		j.wd.Disarm()
		if joinAfterDisarmSeam != nil {
			joinAfterDisarmSeam()
		}
		if j.done == nil {
			return
		}
		grace := JoinGrace
		if j.overrideGrace > 0 {
			grace = j.overrideGrace
		}
		select {
		case <-j.done:
		case <-time.After(grace):
			// Not an error and not a loss: the goroutine keeps running on
			// its own budget and still persists/publishes the title when it
			// lands. Only THIS turn stops waiting for it.
			slog.Warn(
				"agent: title generation outlived the turn's grace — the turn is not held open for it, the title still lands on its own",
				"session_id", j.sessionID,
				"grace", grace,
			)
		}
	})
}
