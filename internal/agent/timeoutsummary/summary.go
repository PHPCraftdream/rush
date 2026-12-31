// Package timeoutsummary asks the root agent of a run for a short summary
// shortly before the run's total deadline, once per run.
package timeoutsummary

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
)

const (
	askPrefix     = "TIMEOUT SUMMARY REQUEST: the run ends soon. Start nothing new. Write a short summary now: what is done, what is not done, what to check.\n\n"
	noSummary     = "The run reached its time limit and there is no final summary."
	storeRetry    = 5 * time.Second
	snapshotLimit = 2 * time.Second
)

type (
	requestKey struct{}
	clockKey   struct{}
)

// request is the one request of a run; all its attempts share it.
type request struct {
	at       time.Time
	asked    atomic.Bool
	answered atomic.Bool
}

// root is what one attempt adds: its session and how to describe open work.
type root struct {
	*request
	session string
	source  Source
}

// WithTrigger sets when the root agent is asked.
func WithTrigger(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, requestKey{}, root{request: &request{at: at}})
}

// WithRoot names the session that is asked and the source of its open work.
func WithRoot(ctx context.Context, sessionID string, source Source) context.Context {
	r, ok := ctx.Value(requestKey{}).(root)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, requestKey{}, root{request: r.request, session: sessionID, source: source})
}

// WithClock replaces the clock; for tests.
func WithClock(ctx context.Context, now func() time.Time) context.Context {
	return context.WithValue(ctx, clockKey{}, now)
}

func clock(ctx context.Context) time.Time {
	if now, ok := ctx.Value(clockKey{}).(func() time.Time); ok {
		return now()
	}
	return time.Now()
}

func rootOf(ctx context.Context, sessionID string) (root, bool) {
	r, ok := ctx.Value(requestKey{}).(root)
	return r, ok && r.session != "" && r.session == sessionID
}

func (r root) openWork(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotLimit)
	defer cancel()
	return r.source.Snapshot(ctx, r.session)
}

// Asked reports whether the request was made.
func Asked(ctx context.Context) bool {
	r, ok := ctx.Value(requestKey{}).(root)
	return ok && r.asked.Load()
}

// StepNotice returns the request for the next step of the root's active turn.
func StepNotice(ctx context.Context, sessionID string) (string, bool) {
	r, ok := rootOf(ctx, sessionID)
	if !ok || clock(ctx).Before(r.at) || !r.asked.CompareAndSwap(false, true) {
		return "", false
	}
	return askPrefix + r.openWork(ctx), true
}

// BeforeWait is called when the root waits for open work or a retry until the
// given time (zero = no limit). When the request is due it is stored as a
// notice, which the loop then answers like the notice of a finished job. It
// returns how long to wait: at most until the request is due or, if it could
// not be stored, until the next try.
func BeforeWait(ctx context.Context, sessionID string, notices *session.SessionNoticeStore, until time.Time) time.Time {
	r, ok := rootOf(ctx, sessionID)
	if !ok || notices == nil || r.asked.Load() {
		return until
	}
	next := r.at
	if now := clock(ctx); !now.Before(r.at) {
		err := notices.InsertSessionNotice(ctx, sessionID, session.NoticeKindWakeOnly, askPrefix+r.openWork(ctx), true, "")
		if err == nil {
			r.asked.Store(true) // the stored notice is the request
			return time.Now()   // do not wait, answer it
		}
		slog.Warn("The request for a final summary could not be stored; trying again", "session_id", sessionID, "err", err)
		next = now.Add(storeRetry)
	}
	if !until.IsZero() && until.Before(next) {
		return until
	}
	return next
}

// TurnDone records that a turn of the root ended with an answer; after the
// request it is the summary.
func TurnDone(ctx context.Context, sessionID string, answered bool) {
	if r, ok := rootOf(ctx, sessionID); ok && answered && r.asked.Load() {
		r.answered.Store(true)
	}
}

// AtTimeout completes the final text of a run that reached its deadline
// without the summary: an earlier answer stays, and the open work of this
// moment, or the plain statement that there is no summary, follows it.
func AtTimeout(ctx context.Context, sessionID, finalText string) string {
	r, ok := rootOf(ctx, sessionID)
	if !ok || r.answered.Load() && strings.TrimSpace(finalText) != "" {
		return finalText
	}
	text := noSummary
	if work := r.openWork(ctx); work != "" {
		text += "\n\n" + work
	}
	if strings.TrimSpace(finalText) != "" {
		text = finalText + "\n\n" + text
	}
	return text
}
