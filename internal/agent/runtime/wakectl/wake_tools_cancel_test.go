// Tests for Scheduler.CancelLoopWakeSchedules (wake_tools.go): the loop
// cancel must move EXACTLY the active loop schedules owned by the requested
// session, leave every other row alone, be a no-op for unknown/empty
// session IDs, propagate store errors, and wake the scheduler only when it
// actually cancelled something. Deterministic: no sleeps, no run loop
// started — Notify is observed directly on the scheduler's wake channel.
// Revert-checks are noted per test.

package wakectl

import (
	"context"
	"fmt"
	"testing"
	"time"

	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// cancelFx is the cancel-loop fixture: the migrated SQLite store of the
// shared schedFx plus a scheduler that is built but never started, so every
// Notify lands in the buffered wake channel instead of driving a run loop.
type cancelFx struct {
	*schedFx
	scheduler *Scheduler
}

func newCancelFx(t *testing.T) *cancelFx {
	t.Helper()
	fx := &cancelFx{schedFx: newSchedFx(t)}
	fx.scheduler = newWakeScheduler(fx.store, "cancel-test-worker", func(_ context.Context, _ string) {})
	return fx
}

// createLoop inserts one active loop schedule owned by owner.
func (fx *cancelFx) createLoop(owner, message string) db.WakeSchedule {
	fx.t.Helper()
	row, err := fx.store.CreateSchedule(fx.ctx, sessionwake.CreateWakeScheduleParams{
		Owner: owner, Kind: sessionwake.WakeKindLoop, Message: message,
		RunAt: fx.now().Add(300 * time.Second), Every: 300 * time.Second,
	}, fx.now())
	require.NoError(fx.t, err)
	return row
}

// createOnce inserts one active once schedule owned by owner.
func (fx *cancelFx) createOnce(owner, message string) db.WakeSchedule {
	fx.t.Helper()
	row, err := fx.store.CreateSchedule(fx.ctx, sessionwake.CreateWakeScheduleParams{
		Owner: owner, Kind: sessionwake.WakeKindOnce, Message: message,
		RunAt: fx.now().Add(10 * time.Second),
	}, fx.now())
	require.NoError(fx.t, err)
	return row
}

// createLoopRunAt inserts one active loop schedule owned by owner whose
// next_run_at is runAt, so callers control the ListSchedules ordering
// (ORDER BY next_run_at ASC, id ASC).
func (fx *cancelFx) createLoopRunAt(owner, message string, runAt time.Time) db.WakeSchedule {
	fx.t.Helper()
	row, err := fx.store.CreateSchedule(fx.ctx, sessionwake.CreateWakeScheduleParams{
		Owner: owner, Kind: sessionwake.WakeKindLoop, Message: message,
		RunAt: runAt, Every: 300 * time.Second,
	}, fx.now())
	require.NoError(fx.t, err)
	return row
}

// notified reports whether the scheduler's wake channel carries a pending
// notification without blocking.
func (fx *cancelFx) notified() bool {
	select {
	case <-fx.scheduler.wakeCh:
		return true
	default:
		return false
	}
}

// state returns the current state column of a schedule row.
func (fx *cancelFx) state(id string) string {
	fx.t.Helper()
	row, err := fx.q.GetWakeSchedule(fx.ctx, id)
	require.NoError(fx.t, err)
	return row.State
}

// TestCancelLoopWakeSchedulesCountsOnlyActiveLoopsOfRequestedSession: the
// exact count is the number of ACTIVE loop rows owned by the session;
// once rows, already-cancelled loops and other sessions' loops must all
// survive untouched.
// Revert-check: TestCancelLoopWakeSchedulesCountsOnlyActiveLoopsOfRequestedSession asserts
// Scheduler.CancelLoopWakeSchedules cancels exactly the active loop rows owned
// by the requested session, leaving once rows, cancelled rows and other
// sessions' rows untouched, and notifies once it cancelled something.
func TestCancelLoopWakeSchedulesCountsOnlyActiveLoopsOfRequestedSession(t *testing.T) {
	fx := newCancelFx(t)
	loopA := fx.createLoop("sess-1", "loop A")
	loopB := fx.createLoop("sess-1", "loop B")
	once := fx.createOnce("sess-1", "one shot")
	cancelledLoop := fx.createLoop("sess-1", "already cancelled")
	require.NoError(t, fx.store.CancelSchedule(fx.ctx, "sess-1", cancelledLoop.ID, fx.now()))
	otherLoop := fx.createLoop("sess-2", "other session loop")

	n, err := fx.scheduler.CancelLoopWakeSchedules(fx.ctx, "sess-1")
	require.NoError(t, err)
	require.Equal(t, 2, n, "exactly the two active loops of sess-1 must be counted")

	require.Equal(t, "cancelled", fx.state(loopA.ID))
	require.Equal(t, "cancelled", fx.state(loopB.ID))
	require.Equal(t, "active", fx.state(once.ID), "a once schedule is not a loop schedule")
	require.Equal(t, "cancelled", fx.state(cancelledLoop.ID), "an already-cancelled loop stays cancelled")
	require.Equal(t, "active", fx.state(otherLoop.ID), "another session's loop must be preserved")
	require.True(t, fx.notified(), "cancelling at least one schedule must notify the scheduler")
}

// TestCancelLoopWakeSchedulesUnknownOrEmptySessionIsNoOp: an unknown session
// ID and an empty ID cancel nothing, return (0, nil) and must not notify.
// Revert-check: TestCancelLoopWakeSchedulesUnknownOrEmptySessionIsNoOp asserts
// Scheduler.CancelLoopWakeSchedules is a no-op (0, nil, no notify) for an
// unknown or empty session ID.
func TestCancelLoopWakeSchedulesUnknownOrEmptySessionIsNoOp(t *testing.T) {
	fx := newCancelFx(t)
	loop := fx.createLoop("sess-1", "loop")

	n, err := fx.scheduler.CancelLoopWakeSchedules(fx.ctx, "sess-unknown")
	require.NoError(t, err)
	require.Equal(t, 0, n)
	require.Equal(t, "active", fx.state(loop.ID), "an unknown session must not cancel anything")

	n, err = fx.scheduler.CancelLoopWakeSchedules(fx.ctx, "")
	require.NoError(t, err)
	require.Equal(t, 0, n)
	require.Equal(t, "active", fx.state(loop.ID), "an empty session ID must not cancel anything")
	require.False(t, fx.notified(), "a no-op cancel must not notify the scheduler")
}

// TestCancelLoopWakeSchedulesCanceledContextPropagates: a cancelled context
// surfaces as context.Canceled (database/sql checks ctx before running the
// query and returns ctx.Err() unwrapped; wakectl and the store pass the error
// through verbatim) and leaves the loop rows active.
// Revert-check: TestCancelLoopWakeSchedulesCanceledContextPropagates asserts
// Scheduler.CancelLoopWakeSchedules propagates context.Canceled unwrapped and
// leaves the loop rows active.
func TestCancelLoopWakeSchedulesCanceledContextPropagates(t *testing.T) {
	fx := newCancelFx(t)
	loop := fx.createLoop("sess-1", "loop")
	canceled, cancel := context.WithCancel(fx.ctx)
	cancel()

	n, err := fx.scheduler.CancelLoopWakeSchedules(canceled, "sess-1")
	require.ErrorIs(t, err, context.Canceled, "the store path must propagate the context error unwrapped")
	require.Equal(t, 0, n)
	require.Equal(t, "active", fx.state(loop.ID))
}

// TestCancelLoopWakeSchedulesPropagatesStoreError: a store failure (closed
// database) is propagated verbatim with a zero count. The exact error is
// database/sql's unexported errDBClosed, returned unwrapped by
// stmt.QueryContext on a closed *sql.DB and passed through untouched by the
// sqlc query, the store and CancelLoopWakeSchedules — so the stable message
// "sql: database is closed" is asserted exactly (errors.Is cannot match it:
// it is not an exported sentinel).
// Revert-check: TestCancelLoopWakeSchedulesPropagatesStoreError asserts
// Scheduler.CancelLoopWakeSchedules propagates a closed-DB store error
// verbatim with a zero count and no notify.
func TestCancelLoopWakeSchedulesPropagatesStoreError(t *testing.T) {
	fx := newCancelFx(t)
	require.NoError(t, fx.conn.Close())

	n, err := fx.scheduler.CancelLoopWakeSchedules(fx.ctx, "sess-1")
	require.EqualError(t, err, "sql: database is closed", "the closed-DB error must be propagated verbatim, not wrapped or swallowed")
	require.Equal(t, 0, n)
	require.False(t, fx.notified(), "a failed cancel must not notify the scheduler")
}

// TestCancelLoopWakeSchedulesPartialSuccessThenCancelError: when CancelSchedule
// fails on the SECOND active loop, CancelLoopWakeSchedules must return the
// partial count (1) together with the store error, leave the first row
// cancelled and the second active, and not notify the scheduler. The failure
// is injected without any seam or production edit: a no-sleep SQLite BEFORE
// UPDATE trigger limited to the second row's ID aborts the cancel UPDATE with
// a stable message. The two loops have distinct, ordered run times so
// ListSchedules (ORDER BY next_run_at ASC, id ASC) visits row one first.
// Revert-check: TestCancelLoopWakeSchedulesPartialSuccessThenCancelError asserts
// Scheduler.CancelLoopWakeSchedules returns the partial count with the store
// error, keeps the failing row active and does not notify.
func TestCancelLoopWakeSchedulesPartialSuccessThenCancelError(t *testing.T) {
	fx := newCancelFx(t)
	base := fx.now()
	first := fx.createLoopRunAt("sess-1", "loop first", base.Add(600*time.Second))
	second := fx.createLoopRunAt("sess-1", "loop second", base.Add(1200*time.Second))

	_, err := fx.conn.ExecContext(fx.ctx, fmt.Sprintf(
		`CREATE TRIGGER cancel_inject BEFORE UPDATE ON wake_schedules WHEN NEW.id = '%s' BEGIN SELECT RAISE(ABORT, 'injected cancel failure'); END`,
		second.ID))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := fx.conn.ExecContext(fx.ctx, `DROP TRIGGER IF EXISTS cancel_inject`)
		require.NoError(t, err)
	})

	n, err := fx.scheduler.CancelLoopWakeSchedules(fx.ctx, "sess-1")
	require.Error(t, err, "the injected CancelSchedule failure must propagate")
	require.Contains(t, err.Error(), "injected cancel failure", "the CancelSchedule failure must propagate verbatim through the store and CancelLoopWakeSchedules")
	require.Equal(t, 1, n, "exactly the first loop's cancellation is counted before the failure")

	require.Equal(t, "cancelled", fx.state(first.ID), "the first loop was cancelled before the failure")
	require.Equal(t, "active", fx.state(second.ID), "the failing loop must stay active")
	require.False(t, fx.notified(), "a partially failed cancel must not notify the scheduler")
	require.Equal(t, 0, fx.noticeCount("sess-1"), "no wake_fired notice may be produced by a failed cancel")
}

// Mutation: disable the upper bound via false &&.
func TestScheduleWakeLoopChecksSecondsBeforeMultiplication(t *testing.T) {
	fx := newSchedFx(t)
	scheduler := newWakeScheduler(fx.store, "loop-validation", func(_ context.Context, _ string) {})
	scheduler.now = fx.now
	maxSeconds := int64(sessionwake.MaxWakeHorizon / time.Second)

	_, err := scheduler.ScheduleWakeLoop(fx.ctx, "sess-1", 300, "minimum", nil, nil)
	require.NoError(t, err)
	view, err := scheduler.ScheduleWakeLoop(fx.ctx, "sess-1", maxSeconds, "maximum", nil, nil)
	require.NoError(t, err)
	require.Equal(t, maxSeconds, view.EverySeconds)
	before, err := fx.store.ListSchedules(fx.ctx, "sess-1")
	require.NoError(t, err)
	require.Len(t, before, 2)

	for _, seconds := range []int64{299, maxSeconds + 1, 18446744674} {
		_, err := scheduler.ScheduleWakeLoop(fx.ctx, "sess-1", seconds, "invalid", nil, nil)
		require.Error(t, err, "every_seconds=%d", seconds)
	}
	after, err := fx.store.ListSchedules(fx.ctx, "sess-1")
	require.NoError(t, err)
	require.Len(t, after, 2, "invalid seconds must not insert a schedule")
	require.Equal(t, []string{before[0].ID, before[1].ID}, []string{after[0].ID, after[1].ID})
}
