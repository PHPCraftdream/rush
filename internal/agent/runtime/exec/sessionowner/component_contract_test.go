package sessionowner

// Unit coverage for Component contracts that no test pinned before the
// move out of the agent root (found by the production revert checks of the
// move): the lost-binding refusal and the waiter resolution of
// RestartOrphanedWithRetry, the queued-build arming of GetMailbox and the
// hold-context cancel of ReleaseExclusive.

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRestartOrphaned_RefusesCallWhoseDiskBindingIsLost(t *testing.T) {
	comp, host, sessions, sessionID := newAbandonHandoffComponent(t)
	host.refuseHold = true
	logicalID := uuid.NewString()
	call := agentcall.SessionAgentCall{
		SessionID:       sessionID,
		Prompt:          "orphaned work pinned to a provider binding",
		LogicalCallID:   logicalID,
		DiskRequirement: &session.SessionExecutionRequirement{BindingID: "binding-lost"},
	}

	err := comp.RestartOrphanedWithRetry([]agentcall.SessionAgentCall{call})
	require.ErrorIs(t, err, errFakeDiskUnavailable,
		"a call whose binding cannot be held must be refused with the disk-provider sentinel")
	require.Equal(t, 0, pendingRunQueueRowsForSession(t, sessions, sessionID),
		"a refused call must not leave a dead durable row behind")
	require.Equal(t, []string{"binding-lost"}, host.holdBindings)
	require.Equal(t, []string{sessionID + "-" + logicalID}, host.holdKeys,
		"the holder is keyed by the row's idempotency key")
}

func TestRestartOrphaned_KeepsTheBindingHolderOfAnEnqueuedCall(t *testing.T) {
	comp, host, sessions, sessionID := newAbandonHandoffComponent(t)
	call := agentcall.SessionAgentCall{
		SessionID:       sessionID,
		Prompt:          "orphaned work pinned to a provider binding",
		LogicalCallID:   uuid.NewString(),
		DiskRequirement: &session.SessionExecutionRequirement{BindingID: "binding-held"},
	}

	require.NoError(t, comp.RestartOrphanedWithRetry([]agentcall.SessionAgentCall{call}))
	require.Equal(t, 1, pendingRunQueueRowsForSession(t, sessions, sessionID))
	require.Zero(t, host.holdReleased,
		"the row-keyed holder stays until the pump rebuilds the call")
}

func TestRestartOrphaned_ResolvesWaiterCallsInsteadOfEnqueueing(t *testing.T) {
	comp, _, sessions, sessionID := newAbandonHandoffComponent(t)
	var resolved []error
	waiter := agentcall.SessionAgentCall{
		SessionID:     sessionID,
		Prompt:        "queued turn with a live in-process waiter",
		LogicalCallID: uuid.NewString(),
		OnQueueResolved: func(_ *fantasy.AgentResult, err error) {
			resolved = append(resolved, err)
		},
	}

	require.NoError(t, comp.RestartOrphanedWithRetry([]agentcall.SessionAgentCall{waiter}))
	require.Len(t, resolved, 1, "the waiter is resolved exactly once")
	require.ErrorIs(t, resolved[0], mailboxpkg.ErrQueuedTurnNotRun)
	require.Equal(t, 0, pendingRunQueueRowsForSession(t, sessions, sessionID),
		"a waiter call must never be durably enqueued: its hook cannot be serialized")
}

func TestGetMailbox_ArmsQueuedBuildRetentionFromTheHost(t *testing.T) {
	comp, _, _, sessionID := newAbandonHandoffComponent(t)
	armed := 0
	comp.ArmQueuedBuildRetention = func() func(*agentcall.SessionAgentCall) {
		return func(*agentcall.SessionAgentCall) { armed++ }
	}

	mb := comp.GetMailbox(sessionID)
	require.NotNil(t, mb.ArmQueuedBuild, "a new mailbox carries the host's queued-build arming hook")
	call := agentcall.SessionAgentCall{SessionID: sessionID}
	mb.ArmQueuedBuild(&call)
	require.Equal(t, 1, armed)
}

func TestReleaseExclusive_CancelsTheHoldContext(t *testing.T) {
	comp, _, _, sessionID := newAbandonHandoffComponent(t)
	_, epoch, _, ok := comp.ReserveExclusive(context.Background(), sessionID)
	require.True(t, ok)

	cancelled := 0
	comp.ReleaseExclusive(sessionID, epoch, func() { cancelled++ })
	require.Equal(t, 1, cancelled, "the caller's hold cancel fires on release")
	require.Equal(t, mailboxpkg.MbIdle, comp.GetMailbox(sessionID).State)
}
