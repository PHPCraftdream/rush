package sessionrun

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/run/sessiontest"
	core "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbtest"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/stretchr/testify/require"
)

// Helper: mock coordinator for testing
type mockCoordinator struct{}

func (m *mockCoordinator) Run(ctx context.Context, callData core.SessionAgentCallData) (*any, error) {
	return nil, nil
}

// stopPumpLoggingForcedShutdown registers a t.Cleanup that calls pump.Stop()
// and logs its return value plus how long the call took.
//
// Context (task #583, second attempt): setupTestSession's own t.Cleanup
// closes the underlying sql.DB unconditionally, ignoring whatever a test's
// own RunQueuePump.Stop() reports. Production does NOT do this --
// internal/app/app_lifecycle.go:32-36 checks Stop()'s bool return and
// deliberately SKIPS the DB close when Stop() reports a forced shutdown
// ("DB will NOT be closed, in-progress work may be incomplete"), because a
// forced Stop() means the 5s grace period elapsed while a worker was still
// touching the DB -- not that the worker actually stopped touching it.
//
// Every call site in this package registers its pump cleanup AFTER calling
// setupTestSession, so t.Cleanup's LIFO order already runs pump.Stop()
// before sqlDB.Close() in the ordinary case -- but if Stop() itself reports
// "forced" (true), that ordering guarantee is worthless: a worker goroutine
// may still be mid-write when this function returns and the very next
// cleanup (sqlDB.Close()) runs anyway, exactly mirroring production's
// documented reason for skipping the close in that case.
//
// This helper does not change that behavior yet -- it only makes Stop()'s
// return value observable, so repeated runs can show whether "forced" is
// ever actually reached under load before deciding whether the test harness
// needs the same skip-close policy production has.
func stopPumpLoggingForcedShutdown(t *testing.T, pump *RunQueuePump) {
	t.Helper()
	t.Cleanup(func() {
		start := time.Now()
		forced := pump.Stop()
		elapsed := time.Since(start)
		if forced {
			t.Logf("pump.Stop() FORCED shutdown after %s (a worker was still running when the 5s grace period elapsed -- sqlDB.Close() runs next and may race it)", elapsed)
		} else {
			t.Logf("pump.Stop() graceful shutdown after %s", elapsed)
		}
	})
}

// Helper: setup a test session and service
func setupTestSession(t *testing.T, title string) (*core.Session, core.Service) {
	// Use file-based database in temp dir to avoid connection pool issues with :memory:
	// Each connection to :memory: creates a separate database; when sql.Open recycles
	// a connection (e.g., after ErrBadConn from context cancellation), data is lost.
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "test.db")
	sqlDB, err := dbtest.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	// Configure connection pool for concurrent access
	sqlDB.SetMaxOpenConns(1) // SQLite only supports one writer
	sqlDB.SetMaxIdleConns(1)

	require.NoError(t, migrater.Migrate(context.Background(), sqlDB))

	// Create queries and service
	queries := db.New(sqlDB)
	svc := core.NewService(queries, sqlDB)

	// Create a session
	sess, err := svc.Create(context.Background(), title)
	require.NoError(t, err)

	return &sess, svc
}

// enqueueTwoRows enqueues durable rows A and B (FIFO -- A leases first) for
// a single fresh session and returns everything a test needs to drive and
// assert on the scenario.
func enqueueTwoRows(t *testing.T, name string, sessions core.Service, sessionID string) {
	t.Helper()
	callDataA, err := json.Marshal(map[string]any{"SessionID": sessionID, "Prompt": "row-A"})
	require.NoError(t, err)
	require.NoError(t, sessions.EnqueueRunQueueEntry(context.Background(), name+"-row-A", sessionID, callDataA))

	callDataB, err := json.Marshal(map[string]any{"SessionID": sessionID, "Prompt": "row-B"})
	require.NoError(t, err)
	require.NoError(t, sessions.EnqueueRunQueueEntry(context.Background(), name+"-row-B", sessionID, callDataB))
}

// gatedCoordinator lets a test control exactly when the background
// execution's Coordinator.Run call returns, and what it returns, so the
// admission race between the background tick and a concurrent
// DrainSessionNow call can be forced deterministically instead of hoping
// timing lines up.
type gatedCoordinator struct {
	calls      atomic.Int64
	started    chan struct{}
	release    chan error // send the desired Run() return value to unblock
	identity   string
	identities []string
}

func newGatedCoordinator() *gatedCoordinator {
	return &gatedCoordinator{
		started: make(chan struct{}, 1),
		release: make(chan error),
	}
}

func (c *gatedCoordinator) Run(ctx context.Context, callData core.SessionAgentCallData) (*any, error) {
	c.calls.Add(1)
	RecordExecutionAssistantIdentity(ctx, c.identity)
	for _, id := range c.identities {
		RecordExecutionAssistantIdentity(ctx, id)
	}
	select {
	case c.started <- struct{}{}:
	default:
	}
	select {
	case err := <-c.release:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func oneEntrySetupReported(t *testing.T, name string, gate *gatedCoordinator, tl *sessiontest.TestTimeline) (*RunQueuePump, string) {
	t.Helper()
	sessiontest.ReportPumpSetupOnFailure(t, tl)
	tl.Addf("fixture setup started")
	sess, svc := setupTestSession(t, name)
	tl.Addf("fixture ready")
	sessiontest.RegisterPumpCalls(t, "gated", &gate.calls)
	registerPumpQueueReport(t, tl, svc, name+"-idem-1")
	pump := NewRunQueuePump(RunQueuePumpConfig{
		Sessions:       svc,
		Coordinator:    gate,
		PumpInstanceID: "test-pump-" + name,
		TestTick:       func() time.Duration { return 5 * time.Millisecond },
	})

	callData, err := json.Marshal(map[string]any{"SessionID": sess.ID, "Prompt": "continue"})
	require.NoError(t, err)
	tl.Stepf(func() {
		require.NoError(t, svc.EnqueueRunQueueEntry(context.Background(), name+"-idem-1", sess.ID, callData))
	}, "enqueue")

	pump.Start()
	tl.Addf("pump started")
	stopPumpLoggingForcedShutdown(t, pump)
	sessiontest.ReportPumpOnFailure(t, tl)

	select {
	case <-gate.started:
		tl.Addf("background execution started")
	case <-time.After(5 * time.Second):
		t.Fatal("background tick never started executing — test setup is broken, proves nothing about the race under test")
	}

	return pump, sess.ID
}

// twoRowFailThenSucceedCoordinator reports a FIXED outcome for the first
// Coordinator.Run call (row A) and a clean success for every call after
// that (row B, and any further row) -- the inverse of p588's
// twoRowCoordinator, which reports busy from the second call onward. Used
// to force the "row A fails, row B succeeds" sequence deterministically
// through DrainSessionNow's own local-execution loop, without needing to
// simulate external contention.
type twoRowFailThenSucceedCoordinator struct {
	calls   int
	firstFn func() (*any, error)
}

func (c *twoRowFailThenSucceedCoordinator) Run(ctx context.Context, callData core.SessionAgentCallData) (*any, error) {
	c.calls++
	if c.calls == 1 {
		return c.firstFn()
	}
	return nil, nil
}

// sequentialGatedCoordinator is gatedCoordinator's multi-call sibling: each
// successive Coordinator.Run call parks on its OWN gate, taken from a
// pre-supplied ordered list, so a test can control exactly what EACH of
// several sequential background-tick executions returns -- not just the
// first. Used by the observed-admission variants below, where BOTH row A
// and row B are executed by the pump's own background tick (never by
// DrainSessionNow's local-lease branch), so the row-identity contract is
// exercised entirely through the wait-on-admissionEntry path for BOTH rows,
// not just one of them.
type sequentialGatedCoordinator struct {
	calls   int
	started chan struct{}
	gates   []chan error // gates[i] is call i+1's release channel
}

func newSequentialGatedCoordinator(n int) *sequentialGatedCoordinator {
	c := &sequentialGatedCoordinator{started: make(chan struct{}, n)}
	for i := 0; i < n; i++ {
		c.gates = append(c.gates, make(chan error))
	}
	return c
}

func (c *sequentialGatedCoordinator) Run(ctx context.Context, callData core.SessionAgentCallData) (*any, error) {
	idx := c.calls
	c.calls++
	select {
	case c.started <- struct{}{}:
	default:
	}
	if idx >= len(c.gates) {
		return nil, nil
	}
	select {
	case err := <-c.gates[idx]:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
