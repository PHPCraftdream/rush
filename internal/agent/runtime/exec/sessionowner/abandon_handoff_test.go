package sessionowner

// Deterministic unit coverage for the abandon-handoff path behind the log
// line "calls were pending when ownership was abandoned" — the branch
// TestRunNonInteractive_ChildFailedDrainRetriedByTick hit as a 1/30 flake:
// a call (typically a completion Drain) submitted into a mailbox whose owner
// is already exiting is popped by abandonOwnershipAndPopSubmitted and handed
// to RestartOrphanedWithRetry.
//
// Invariants proven here (no sleeps; the interleaving is forced by direct
// calls, which is exactly the interleaving submit/abandon's shared mb.Mu
// serializes in production):
//   - a queued non-Drain call is durably enqueued EXACTLY once, and a stale
//     second abandon of the same era cannot re-enqueue it (no duplicates);
//   - a queued Drain is dropped outright — by design (phase-4 step 3, doc
//     sec.3.4): the next driver's turn-start pull re-derives it, so it must
//     not leave a durable row that would buy a redundant turn.
//
// Moved from the agent root's agent_ownership_abandon_test.go (task #114):
// the sessionAgent harness is replaced by a direct Component + fake Host —
// the component's only host needs here are the durable-enqueue producer
// (routed back into the component itself, the same self-route production
// uses) and the idle trigger — plus a real DB-backed session service, so
// the durable row assertions run against the same session_run_queue table.

import (
	"context"
	"errors"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// fakeOwnershipHost is the minimal Host for the abandon-handoff tests:
// RestartOrphanedWithRetry routes back into the component (exactly how
// production's sessionAgent.RestartOrphanedWithRetry delegate does), the
// idle trigger is recorded, and the disk-continuation/summarize members
// are inert (HasSummarizeQueue is false in the component fixture).
type fakeOwnershipHost struct {
	comp       *Component
	idle       []string
	idleFired  int
	aliasCalls int

	// refuseHold makes HoldDurableContinuationOwner report a lost binding.
	refuseHold   bool
	holdBindings []string
	holdKeys     []string
	holdReleased int
}

// errFakeDiskUnavailable is the stable stand-in for the root's disk-provider
// availability sentinel, so tests can assert errors.Is identity.
var errFakeDiskUnavailable = errors.New("fake unavailable")

func (h *fakeOwnershipHost) RestartOrphanedWithRetry(calls []agentcall.SessionAgentCall) error {
	h.aliasCalls++
	return h.comp.RestartOrphanedWithRetry(calls)
}

func (h *fakeOwnershipHost) OnOwnershipSessionIdle(sessionID string) {
	h.idle = append(h.idle, sessionID)
	h.idleFired++
}

func (h *fakeOwnershipHost) TakeSummarizeQueue(sessionID string) (*agentcall.SummarizeSnapshot, bool) {
	return nil, false
}

func (h *fakeOwnershipHost) Summarize(ctx context.Context, sessionID string, snapshot *agentcall.SummarizeSnapshot) error {
	return nil
}

func (h *fakeOwnershipHost) DiskProviderUnavailable() error {
	return errFakeDiskUnavailable
}

func (h *fakeOwnershipHost) SummarizeQueuedError() error {
	return errors.New("fake summarize queued")
}

func (h *fakeOwnershipHost) HoldDurableContinuationOwner(bindingID, rowKey string) (func(), bool) {
	h.holdBindings = append(h.holdBindings, bindingID)
	h.holdKeys = append(h.holdKeys, rowKey)
	if h.refuseHold {
		return nil, false
	}
	return func() { h.holdReleased++ }, true
}

func newAbandonHandoffComponent(t *testing.T) (*Component, *fakeOwnershipHost, session.Service, string) {
	t.Helper()
	dbDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dbDir) })

	q := db.New(conn)
	sessions := session.NewService(q, conn)
	_ = message.NewService(q)

	sess, err := sessions.Create(t.Context(), "abandon-handoff-test")
	require.NoError(t, err)

	mailboxes := csync.NewMap[string, *mailboxpkg.Mailbox]()
	host := &fakeOwnershipHost{}
	comp := &Component{
		Host:                    host,
		Mailboxes:               func() *csync.Map[string, *mailboxpkg.Mailbox] { return mailboxes },
		Sessions:                func() session.Service { return sessions },
		HasSummarizeQueue:       func() bool { return false },
		ArmQueuedBuildRetention: func() func(*agentcall.SessionAgentCall) { return func(*agentcall.SessionAgentCall) {} },
	}
	host.comp = comp
	return comp, host, sessions, sess.ID
}

func pendingRunQueueRowsForSession(t *testing.T, sessions session.Service, sessionID string) int {
	t.Helper()
	rows, err := sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	n := 0
	for _, r := range rows {
		if r.SessionID == sessionID {
			n++
		}
	}
	return n
}

func TestAbandonHandoff_NonDrainOrphanEnqueuedExactlyOnce(t *testing.T) {
	comp, _, sessions, sessionID := newAbandonHandoffComponent(t)
	mb := comp.GetMailbox(sessionID)

	became, epoch := mb.Submit(agentcall.SessionAgentCall{SessionID: sessionID, Prompt: "owner turn"}, nil)
	require.True(t, became)

	// A call queued by a concurrent submit while this Run still owned the
	// mailbox — the flake's exact shape, forced instead of raced.
	orphan := agentcall.SessionAgentCall{
		SessionID:     sessionID,
		Prompt:        "queued follow-up",
		LogicalCallID: uuid.NewString(),
	}
	became, _ = mb.Submit(orphan, nil)
	require.False(t, became, "the submit must queue behind the owner")

	comp.AbandonOwnershipWithHandoff(sessionID, epoch)
	require.Equal(t, mailboxpkg.MbIdle, mb.State)
	require.Equal(t, 1, pendingRunQueueRowsForSession(t, sessions, sessionID),
		"the orphaned call must be durably enqueued exactly once")

	// A stale second abandon of the same era (Run's defer firing after the
	// era legitimately ended) must be a no-op, not a second enqueue.
	comp.AbandonOwnershipWithHandoff(sessionID, epoch)
	require.Equal(t, 1, pendingRunQueueRowsForSession(t, sessions, sessionID),
		"a stale abandon must not create a duplicate durable row")
}

func TestAbandonHandoff_QueuedDrainDroppedWithoutDurableRow(t *testing.T) {
	comp, _, sessions, sessionID := newAbandonHandoffComponent(t)
	mb := comp.GetMailbox(sessionID)

	became, epoch := mb.Submit(agentcall.SessionAgentCall{SessionID: sessionID, Prompt: "owner turn"}, nil)
	require.True(t, became)

	became, _ = mb.Submit(agentcall.SessionAgentCall{
		SessionID:     sessionID,
		IsDrain:       true,
		LogicalCallID: uuid.NewString(),
	}, nil)
	require.False(t, became)

	comp.AbandonOwnershipWithHandoff(sessionID, epoch)
	require.Equal(t, mailboxpkg.MbIdle, mb.State)
	require.Equal(t, 0, pendingRunQueueRowsForSession(t, sessions, sessionID),
		"an orphaned Drain must be dropped, never durably enqueued: the next turn-start pull re-derives it")
}
