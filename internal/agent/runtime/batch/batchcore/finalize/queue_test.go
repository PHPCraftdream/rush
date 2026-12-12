package finalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/gate"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// queueFakeDriver is a fake agentcall.SessionAgent: only the methods the queue
// component drives are implemented; every unexpected embedded-interface call
// panics with a nil-pointer failure that surfaces as a test failure.
type queueFakeDriver struct {
	agentcall.SessionAgent
	shuttingDown      bool
	reserveOK         bool
	reserveCalls      atomic.Int64
	releaseCalls      atomic.Int64
	runs              atomic.Int64
	shuttingDownCalls atomic.Int64
	holdCancel        context.CancelFunc
	holdCtx           context.Context
	onRun             func(ctx context.Context, call agentcall.SessionAgentCall) (*fantasy.AgentResult, error)
}

func (d *queueFakeDriver) ShuttingDown() bool {
	d.shuttingDownCalls.Add(1)
	return d.shuttingDown
}

func (d *queueFakeDriver) ReserveExclusive(ctx context.Context, sessionID string) (context.Context, uint64, context.CancelFunc, bool) {
	d.reserveCalls.Add(1)
	hold, cancel := context.WithCancel(ctx)
	d.holdCtx, d.holdCancel = hold, cancel
	return hold, 7, cancel, d.reserveOK
}

func (d *queueFakeDriver) ReleaseExclusive(sessionID string, epoch uint64, cancel context.CancelFunc) {
	d.releaseCalls.Add(1)
}

func (d *queueFakeDriver) Run(ctx context.Context, call agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
	d.runs.Add(1)
	if d.onRun != nil {
		return d.onRun(ctx, call)
	}
	return nil, &agentcall.ErrCallAlreadyAttempted{Err: context.Canceled}
}

// queueFakeHost is a fake QueueComponentHost recording every port call and
// failing (via require inside the test) on unexpected usage.
type queueFakeHost struct {
	sessions       session.Service
	current        agentcall.SessionAgent
	subAgents      *toolwrap.Registry
	readyWait      atomic.Int64
	reservedOwn    atomic.Int64
	sessionsCalls  atomic.Int64
	currentCalls   atomic.Int64
	subAgentsCalls atomic.Int64
	withOwner      func(ctx context.Context, sessionID string, epoch uint64, cancel context.CancelFunc, onHandoff func()) context.Context
}

func (h *queueFakeHost) SessionsService() session.Service {
	h.sessionsCalls.Add(1)
	return h.sessions
}

func (h *queueFakeHost) CurrentAgent() agentcall.SessionAgent {
	h.currentCalls.Add(1)
	if h.current == nil {
		panic("queueFakeHost: unexpected CurrentAgent call")
	}
	return h.current
}

func (h *queueFakeHost) SubAgentDrivers() *toolwrap.Registry {
	h.subAgentsCalls.Add(1)
	return h.subAgents
}

func (h *queueFakeHost) ReadyWait() error {
	h.readyWait.Add(1)
	return nil
}

func (h *queueFakeHost) RebuildSessionAgentCall() func(context.Context, string, session.SessionAgentCallData) (agentcall.SessionAgentCall, error) {
	panic("queueFakeHost: unexpected RebuildSessionAgentCall call")
}

func (h *queueFakeHost) RunSessionAgentCall() func(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
	panic("queueFakeHost: unexpected RunSessionAgentCall call")
}

func (h *queueFakeHost) WithReservedOwnership(ctx context.Context, sessionID string, epoch uint64, cancel context.CancelFunc, onHandoff func()) context.Context {
	h.reservedOwn.Add(1)
	if h.withOwner != nil {
		return h.withOwner(ctx, sessionID, epoch, cancel, onHandoff)
	}
	return ctx
}

// queueFinalizationFixture mirrors the agent-root driver fixture at the
// smallest shape the queue component can consume: one sqlite store, one
// service, one bound parent authority.
type queueFinalizationFixture struct {
	conn     *sql.DB
	dataDir  string
	api      session.AgentFinalizationService
	sessions session.Service

	identity session.AgentFinalizationIdentity
	snapshot session.AgentFinalizationContext
	boundCtx context.Context
}

func newQueueFinalizationFixture(t *testing.T) *queueFinalizationFixture {
	t.Helper()
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	queries := db.New(conn)
	_, err = queries.CreateSession(ctx, db.CreateSessionParams{ID: "owner", Title: "owner"})
	require.NoError(t, err)
	svc := session.NewService(queries, conn)
	api := svc.(session.AgentFinalizationService)
	identity := session.AgentFinalizationIdentity{SessionID: "owner", LogicalCallID: "logical", Generation: 1}
	authority, err := api.BindAgentFinalization(ctx, identity)
	require.NoError(t, err)
	bound, err := session.WithAgentFinalizationContext(ctx, authority)
	require.NoError(t, err)
	snapshot := session.CaptureAgentFinalizationContext(bound)
	return &queueFinalizationFixture{conn: conn, dataDir: dataDir, api: api, sessions: svc, identity: identity, snapshot: snapshot, boundCtx: bound}
}

// queueLeasedRow enqueues the fixture call data as a finalization queue row,
// leases it and returns the run context carrying the lease proof.
func queueLeasedRow(t *testing.T, fixture *queueFinalizationFixture, rowID string) (session.SessionAgentCallData, context.Context) {
	t.Helper()
	data := session.SessionAgentCallData{
		SessionID: fixture.identity.SessionID, LogicalCallID: fixture.identity.LogicalCallID,
		Prompt: "final", FinalizationRequirement: fixture.snapshot.Requirement(),
	}
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	require.NoError(t, fixture.sessions.EnqueueRunQueueEntry(fixture.boundCtx, rowID, fixture.identity.SessionID, raw))
	entry, err := fixture.sessions.LeaseRunQueueEntry(fixture.boundCtx, fixture.identity.SessionID, "pump", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, entry)
	runCtx := session.WithFinalizationQueueLease(fixture.boundCtx, entry)
	return data, runCtx
}

func queuePassThroughRebuild(_ context.Context, rowID string, data session.SessionAgentCallData) (agentcall.SessionAgentCall, error) {
	return agentcall.SessionAgentCall{SessionID: data.SessionID, LogicalCallID: data.LogicalCallID, Prompt: data.Prompt}, nil
}

func queueRefuseRebuild(context.Context, string, session.SessionAgentCallData) (agentcall.SessionAgentCall, error) {
	return agentcall.SessionAgentCall{}, errUnexpected("rebuild must not be reached")
}

func queueRefuseRun(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
	return nil, errUnexpected("run must not be reached")
}

func queueDriverRun(driver *queueFakeDriver) func(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
	return driver.Run
}

type errUnexpected string

func (e errUnexpected) Error() string { return string(e) }

// Revert: remove the stored.Version != requirement.Version check in SelectFinalizationQueueDriver.
// require.ErrorIs(err, session.ErrAgentFinalizationDriverUnavailable) should fail.
func TestSelectFinalizationQueueDriverDropsRequirementVersionMismatch(t *testing.T) {
	fixture := newQueueFinalizationFixture(t)
	registry := toolwrap.NewRegistry()
	registry.Register(fixture.identity.SessionID, toolwrap.Driver{
		Agent:                   &queueFakeDriver{reserveOK: true},
		Call:                    agentcall.SessionAgentCall{SessionID: fixture.identity.SessionID, LogicalCallID: fixture.identity.LogicalCallID},
		FinalizationAuthorities: fixture.snapshot,
	})
	host := &queueFakeHost{current: &queueFakeDriver{}, subAgents: registry}
	component := NewQueueComponent(host)
	mismatched := &session.AgentFinalizationRequirement{Version: 2, Authorities: fixture.snapshot.Requirement().Authorities}
	driver, generation, err := component.SelectFinalizationQueueDriver(
		fixture.identity.SessionID, fixture.identity.LogicalCallID, mismatched, false)
	require.ErrorIs(t, err, session.ErrAgentFinalizationDriverUnavailable)
	require.Nil(t, driver)
	require.Zero(t, generation)
	// The registry is the only lookup; a mismatched stored requirement
	// refuses before falling back to the current agent.
	require.EqualValues(t, 1, host.subAgentsCalls.Load())
	require.Zero(t, host.currentCalls.Load())
}

// Revert: remove the pre-reservation driver.ShuttingDown() check in RunFinalizationQueuedCall.
// require.Zero(driver.reserveCalls.Load()) should fail after ReserveExclusive is reached.
func TestRunQueuedCallRefusesShuttingDownDriverBeforeReservation(t *testing.T) {
	fixture := newQueueFinalizationFixture(t)
	data, runCtx := queueLeasedRow(t, fixture, "row-shutdown")
	driver := &queueFakeDriver{shuttingDown: true, reserveOK: true}
	host := &queueFakeHost{sessions: fixture.sessions, current: driver, subAgents: toolwrap.NewRegistry()}
	component := NewQueueComponent(host)
	_, err := component.RunFinalizationQueuedCall(runCtx, "row-shutdown", data, queueRefuseRebuild, queueRefuseRun)
	require.ErrorIs(t, err, agentcall.ErrAgentShuttingDown)
	require.Zero(t, driver.reserveCalls.Load(), "shutdown must be refused before the reservation")
	// Exactly one pre-reservation shutdown probe; no reservation, release
	// or run. Driver selection still resolves the registry once and falls
	// back to the current agent once before the probe fires.
	require.EqualValues(t, 1, driver.shuttingDownCalls.Load())
	require.Zero(t, driver.releaseCalls.Load())
	require.Zero(t, driver.runs.Load())
	require.EqualValues(t, 1, host.readyWait.Load())
	require.EqualValues(t, 1, host.sessionsCalls.Load())
	require.EqualValues(t, 1, host.subAgentsCalls.Load())
	require.EqualValues(t, 1, host.currentCalls.Load())
	require.Zero(t, host.reservedOwn.Load())
}

// Revert: remove the `err == nil && !handedOff` ErrFinalizationFactsUnavailable check in RunFinalizationQueuedCall.
// require.ErrorIs(err, gate.ErrFinalizationFactsUnavailable) should fail.
func TestRunQueuedCallDetectsMissingHandoffOnNilError(t *testing.T) {
	fixture := newQueueFinalizationFixture(t)
	data, runCtx := queueLeasedRow(t, fixture, "row-handoff")
	driver := &queueFakeDriver{reserveOK: true, onRun: func(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
		return &fantasy.AgentResult{}, nil
	}}
	host := &queueFakeHost{sessions: fixture.sessions, current: driver, subAgents: toolwrap.NewRegistry()}
	component := NewQueueComponent(host)
	_, err := component.RunFinalizationQueuedCall(runCtx, "row-handoff", data, queuePassThroughRebuild, queueDriverRun(driver))
	require.ErrorIs(t, err, gate.ErrFinalizationFactsUnavailable)
	require.EqualValues(t, 1, driver.runs.Load(), "run must have completed without the handoff")
	// A full admission runs two shutdown probes (pre-reservation and
	// post-reservation), reserves and releases exactly once, resolves the
	// driver through the registry once and falls back to the current agent
	// once, and takes reserved ownership once even though the handoff was
	// never confirmed.
	require.EqualValues(t, 2, driver.shuttingDownCalls.Load())
	require.EqualValues(t, 1, driver.reserveCalls.Load())
	require.EqualValues(t, 1, driver.releaseCalls.Load())
	require.EqualValues(t, 1, host.readyWait.Load())
	require.EqualValues(t, 1, host.sessionsCalls.Load())
	require.EqualValues(t, 1, host.subAgentsCalls.Load())
	require.EqualValues(t, 1, host.currentCalls.Load())
	require.EqualValues(t, 1, host.reservedOwn.Load())
}

// Revert: drop the accepted.rowID != rowID comparison in RestoreFinalizationQueuedCall.
// require.ErrorIs(err, session.ErrAgentFinalizationChanged) should fail for row-b.
func TestRestoreFinalizationQueuedCallRejectsAnotherRowID(t *testing.T) {
	t.Parallel()
	data := session.SessionAgentCallData{SessionID: "owner", LogicalCallID: "logical", Prompt: "final"}
	payload, err := queuePayload(data)
	require.NoError(t, err)
	accepted := &queueAccepted{
		rowID: "row-a", sessionID: data.SessionID, logicalID: data.LogicalCallID,
		payload: payload, snapshot: session.CaptureAgentFinalizationContext(context.Background()),
	}
	ctx := context.WithValue(context.Background(), queueAcceptedKey{}, accepted)
	host := &queueFakeHost{current: &queueFakeDriver{}}
	component := NewQueueComponent(host)
	_, err = component.RestoreFinalizationQueuedCall(ctx, "row-b", data)
	require.ErrorIs(t, err, session.ErrAgentFinalizationChanged)
	snapshot, err := component.RestoreFinalizationQueuedCall(ctx, "row-a", data)
	require.NoError(t, err)
	require.Equal(t, accepted.snapshot, snapshot)
	// The accepted context answers both calls without fetching the sessions
	// service or any driver.
	require.Zero(t, host.sessionsCalls.Load())
	require.Zero(t, host.currentCalls.Load())
	require.Zero(t, host.subAgentsCalls.Load())
}

// Revert: remove the `err == nil && executionCtx.Err() != nil` post-run check in RunFinalizationQueuedCall.
// require.ErrorIs(err, context.Canceled) should fail when the missing-handoff error surfaces instead.
func TestRunQueuedCallCancellationAfterRunIsNotSilentlyAccepted(t *testing.T) {
	fixture := newQueueFinalizationFixture(t)
	data, runCtx := queueLeasedRow(t, fixture, "row-cancel")
	driver := &queueFakeDriver{reserveOK: true}
	driver.onRun = func(ctx context.Context, _ agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
		driver.holdCancel()
		return &fantasy.AgentResult{}, nil
	}
	host := &queueFakeHost{sessions: fixture.sessions, current: driver, subAgents: toolwrap.NewRegistry()}
	component := NewQueueComponent(host)
	_, err := component.RunFinalizationQueuedCall(runCtx, "row-cancel", data, queuePassThroughRebuild, queueDriverRun(driver))
	require.ErrorIs(t, err, context.Canceled)
	// A full admission, then the post-run cancellation refusal: exactly one
	// run and one reserve/release cycle, no retry.
	require.EqualValues(t, 1, driver.runs.Load())
	require.EqualValues(t, 2, driver.shuttingDownCalls.Load())
	require.EqualValues(t, 1, driver.reserveCalls.Load())
	require.EqualValues(t, 1, driver.releaseCalls.Load())
	require.EqualValues(t, 1, host.readyWait.Load())
	require.EqualValues(t, 1, host.sessionsCalls.Load())
	require.EqualValues(t, 1, host.subAgentsCalls.Load())
	require.EqualValues(t, 1, host.currentCalls.Load())
	require.EqualValues(t, 1, host.reservedOwn.Load())
}

// Revert: remove the `accepted != nil && ctx.Err() != nil` check in FinalizationQueueDriverForRun.
// require.ErrorIs(err, context.Canceled) should fail because the driver returns nil error.
func TestFinalizationQueueDriverForRunRefusesCanceledAcceptedContext(t *testing.T) {
	t.Parallel()
	current := &queueFakeDriver{reserveOK: true}
	host := &queueFakeHost{current: current, subAgents: toolwrap.NewRegistry()}
	component := NewQueueComponent(host)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = context.WithValue(ctx, queueAcceptedKey{}, &queueAccepted{
		sessionID: "owner", logicalID: "logical", driver: current,
	})
	_, err := component.FinalizationQueueDriverForRun(ctx, agentcall.SessionAgentCall{
		SessionID: "owner", LogicalCallID: "logical",
	})
	require.ErrorIs(t, err, context.Canceled)
	// The nil-requirement call resolves through the current agent once; no
	// shutdown probe or reservation runs on the refusal path.
	require.EqualValues(t, 1, host.currentCalls.Load())
	require.Zero(t, host.subAgentsCalls.Load())
	require.Zero(t, current.shuttingDownCalls.Load())
	require.Zero(t, current.reserveCalls.Load())
	require.Zero(t, current.releaseCalls.Load())
}

// Revert: remove the `call.FinalizationAuthorities = snapshot` assignment in RunFinalizationQueuedCall.
// require.NotNil(captured.FinalizationAuthorities.Requirement()) should fail.
func TestRunQueuedCallAttachesSnapshotToRebuiltCall(t *testing.T) {
	fixture := newQueueFinalizationFixture(t)
	data, runCtx := queueLeasedRow(t, fixture, "row-snapshot")
	driver := &queueFakeDriver{reserveOK: true}
	var captured agentcall.SessionAgentCall
	driver.onRun = func(_ context.Context, call agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
		captured = call
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: errUnexpected("stop after capture")}
	}
	host := &queueFakeHost{sessions: fixture.sessions, current: driver, subAgents: toolwrap.NewRegistry()}
	component := NewQueueComponent(host)
	_, _ = component.RunFinalizationQueuedCall(runCtx, "row-snapshot", data, queuePassThroughRebuild, queueDriverRun(driver))
	require.NotNil(t, captured.FinalizationAuthorities.Requirement(),
		"the consumed snapshot must be attached to the rebuilt call")
	require.Equal(t, fixture.snapshot.Requirement(), captured.FinalizationAuthorities.Requirement())
	// The run attempted exactly once with the full admission port totals.
	require.EqualValues(t, 1, driver.runs.Load())
	require.EqualValues(t, 2, driver.shuttingDownCalls.Load())
	require.EqualValues(t, 1, driver.reserveCalls.Load())
	require.EqualValues(t, 1, driver.releaseCalls.Load())
	require.EqualValues(t, 1, host.readyWait.Load())
	require.EqualValues(t, 1, host.sessionsCalls.Load())
	require.EqualValues(t, 1, host.subAgentsCalls.Load())
	require.EqualValues(t, 1, host.currentCalls.Load())
	require.EqualValues(t, 1, host.reservedOwn.Load())
}

// Revert: drop only the `&& !handedOff` clause of the handoff check in RunFinalizationQueuedCall
// (every successful run is then refused as missing its handoff).
// require.NoError(err) should fail.
func TestRunQueuedCallReturnsTheResultAfterAConfirmedHandoff(t *testing.T) {
	fixture := newQueueFinalizationFixture(t)
	data, runCtx := queueLeasedRow(t, fixture, "row-handed")
	want := &fantasy.AgentResult{}
	driver := &queueFakeDriver{reserveOK: true, onRun: func(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error) {
		return want, nil
	}}
	host := &queueFakeHost{
		sessions: fixture.sessions, current: driver, subAgents: toolwrap.NewRegistry(),
		withOwner: func(ctx context.Context, _ string, _ uint64, _ context.CancelFunc, onHandoff func()) context.Context {
			onHandoff()
			return ctx
		},
	}
	component := NewQueueComponent(host)
	got, err := component.RunFinalizationQueuedCall(runCtx, "row-handed", data, queuePassThroughRebuild, queueDriverRun(driver))
	require.NoError(t, err)
	require.Same(t, want, got, "a run whose ownership handoff was confirmed returns its own result")
	// One confirmed handoff executes the admitted call exactly once, without retrying or skipping it.
	require.EqualValues(t, 1, driver.runs.Load())
	// A confirmed handoff skips ReleaseExclusive entirely (the hold cancel
	// owns the teardown) and admits through exactly two shutdown probes,
	// one reservation and one reserved-ownership wrap.
	require.EqualValues(t, 2, driver.shuttingDownCalls.Load())
	require.EqualValues(t, 1, driver.reserveCalls.Load())
	require.Zero(t, driver.releaseCalls.Load(), "a confirmed handoff must not release the reservation")
	require.EqualValues(t, 1, host.reservedOwn.Load())
}
