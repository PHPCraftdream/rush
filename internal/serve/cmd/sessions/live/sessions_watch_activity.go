package sesslive

// The watch delegation-activity refresh: attach plus one 30s tick, and one
// printed line per (state, worker, wait kind) change. liveTailSession drives
// watchActivityLoop.refresh, which injects time and the activity read so the
// refresh/emit cadence is testable without I/O.

import (
	"context"
	"fmt"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	"github.com/PHPCraftdream/rush/internal/session"
)

// watchActivityRefresh is the delegation-summary cadence (attach plus 30s).
const watchActivityRefresh = 30 * time.Second

func watchActivityDue(last, now time.Time, attach bool) bool {
	return attach || last.IsZero() || now.Sub(last) >= watchActivityRefresh
}

// watchActivityLoop holds the attach/tick state and the change-only emitter.
type watchActivityLoop struct {
	attached bool
	last     time.Time
	emitter  watchActivityEmitter
}

// refresh performs one loop refresh: at most one read per 30s tick (always on
// attach) and returns the line to print, or "". read is injected for tests.
func (l *watchActivityLoop) refresh(now time.Time, read func() *sesskit.DelegationActivity) string {
	if !watchActivityDue(l.last, now, !l.attached) {
		return ""
	}
	l.last = now
	l.attached = true
	return l.emitter.line(read())
}

// watchActivityEmitter prints one line per (state, worker, wait kind) change.
type watchActivityEmitter struct{ lastKey string }

func (e *watchActivityEmitter) line(a *sesskit.DelegationActivity) string {
	if a == nil {
		return ""
	}
	key := watchActivityKey(a)
	if key == e.lastKey {
		return ""
	}
	e.lastKey = key
	return fmt.Sprintf("(worker activity — %s: %s)\n", a.State, a.Reason)
}

// watchActivityKey is (state, worker, wait kind); rendered ages are absent.
func watchActivityKey(a *sesskit.DelegationActivity) string {
	if a == nil {
		return ""
	}
	worker := ""
	if a.Worker != nil {
		worker = a.Worker.Hash
	}
	return string(a.State) + "\x00" + worker + "\x00" + a.WaitKind
}

// watchDelegationActivity reads the parent's evidence; nondelegation is nil.
func watchDelegationActivity(ctx context.Context, a *app.App, obs *sessobs.Observer, dataDir, sessionID string) *sesskit.DelegationActivity {
	if obs == nil || ctx.Err() != nil {
		return nil
	}
	act, err := a.SessionActivity(ctx, sessionID)
	if err != nil || act.Verdict.Kind != session.ActivityDelegating {
		return nil
	}
	bf := sesskit.BatchRuntimeFacts(ctx, a, dataDir, []string{sessionID})[sessionID]
	if !bf.Live && len(bf.Roots) == 0 {
		return nil
	}
	ev := sesskit.ReadDelegationEvidence(ctx, obs, []string{sessionID})[sessionID]
	workers := sesskit.DelegationLiveWorkerIDs(ev)
	kind, detail := sesskit.DelegationWaitForBatch(act.Verdict.WaitingOn, bf.AwaitingAnswer(), bf.Roots)
	out := sesskit.ReduceDelegationActivity(sesskit.DelegationActivityInput{
		Evidence:   ev,
		Now:        time.Now().Unix(),
		Alive:      sesskit.DelegationWorkerLiveness(ctx, a, workers),
		Pulse:      sesskit.DelegationWorkerPulses(dataDir, workers),
		WaitKind:   kind,
		WaitDetail: detail,
	})
	return &out
}
