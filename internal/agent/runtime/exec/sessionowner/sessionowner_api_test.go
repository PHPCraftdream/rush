package sessionowner

// Coverage for the child package's new exported API surface (task #114):
// the agent root's sessionAgent delegates now forward to these methods, so
// each is exercised here directly against an in-memory Component (no DB
// needed — these paths never durably enqueue).

import (
	"context"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

func newInMemoryComponent(t *testing.T) (*Component, *fakeOwnershipHost) {
	t.Helper()
	host := &fakeOwnershipHost{}
	mailboxes := csync.NewMap[string, *mailboxpkg.Mailbox]()
	comp := &Component{
		Host:                    host,
		Mailboxes:               func() *csync.Map[string, *mailboxpkg.Mailbox] { return mailboxes },
		Sessions:                func() coresession.Service { return nil },
		HasSummarizeQueue:       func() bool { return false },
		ArmQueuedBuildRetention: func() func(*agentcall.SessionAgentCall) { return func(*agentcall.SessionAgentCall) {} },
	}
	host.comp = comp
	return comp, host
}

func TestSessionOwner_GetMailboxLazilyCreatesOnePerSession(t *testing.T) {
	comp, _ := newInMemoryComponent(t)
	mb := comp.GetMailbox("s1")
	require.NotNil(t, mb)
	require.Same(t, mb, comp.GetMailbox("s1"), "the same session id must reuse its mailbox")
	require.NotSame(t, mb, comp.GetMailbox("s2"), "a different session id gets its own mailbox")
}

func TestSessionOwner_TryReserveSessionAndReleaseSessionReservation(t *testing.T) {
	comp, _ := newInMemoryComponent(t)
	call := agentcall.SessionAgentCall{SessionID: "s1", Prompt: "owner turn"}

	became, epoch := comp.TryReserveSession(call, nil)
	require.True(t, became)
	require.NotZero(t, epoch)

	// A concurrent submit queues behind the owner and is handed back by the
	// era-matched release (the P0-3 lost-wakeup contract).
	became, _ = comp.TryReserveSession(agentcall.SessionAgentCall{SessionID: "s1", Prompt: "queued"}, nil)
	require.False(t, became, "the submit must queue behind the owner")

	next, hasNext := comp.ReleaseSessionReservation("s1", epoch)
	require.True(t, hasNext)
	require.Equal(t, "queued", next.Prompt)
}

func TestSessionOwner_ReserveExclusiveReleaseExclusive(t *testing.T) {
	comp, host := newInMemoryComponent(t)

	holdCtx, epoch, cancel, ok := comp.ReserveExclusive(context.Background(), "s1")
	require.True(t, ok)
	require.NotNil(t, holdCtx)
	require.NotNil(t, cancel)

	// Fail closed while held: no second holder can win the mailbox.
	_, _, _, ok = comp.ReserveExclusive(context.Background(), "s1")
	require.False(t, ok, "the mailbox must be exclusively held")

	// A Drain call racing in during the hold is dropped by the handoff (no
	// durable enqueue — see AbandonOwnershipWithHandoff's doc), and the
	// phase-3 idle trigger fires through the Host port.
	became, _ := comp.TryReserveSession(agentcall.SessionAgentCall{SessionID: "s1", IsDrain: true}, nil)
	require.False(t, became)
	comp.ReleaseExclusive("s1", epoch, cancel)
	require.Equal(t, mailboxpkg.MbIdle, comp.GetMailbox("s1").State)
	require.Equal(t, 1, host.idleFired, "the idle trigger must fire exactly once per genuine release")
}

func TestSessionOwner_RestartOrphanedAliasReachesHost(t *testing.T) {
	comp, host := newInMemoryComponent(t)
	require.NoError(t, comp.RestartOrphaned(nil))
	require.Equal(t, 1, host.aliasCalls, "RestartOrphaned must delegate through the Host port exactly once")
}

func TestSessionOwner_PromptHash(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
	}{
		{name: "empty prompt hashes to empty", prompt: ""},
		{name: "non-empty prompt", prompt: "hello session owner"},
		{name: "second distinct prompt", prompt: "a different prompt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hash := PromptHash(tc.prompt)
			if tc.prompt == "" {
				require.Empty(t, hash, "an empty prompt must hash to the empty string")
				return
			}
			require.Len(t, hash, 16, "non-empty prompts hash to the first 16 hex chars")
			for _, c := range hash {
				require.True(t, (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f'),
					"hash characters must be lowercase hex, got %q", hash)
			}
			require.Equal(t, hash, PromptHash(tc.prompt), "hashing the same prompt twice must be stable")
		})
	}
	require.NotEqual(t, PromptHash("hello session owner"), PromptHash("a different prompt"),
		"distinct prompts must produce distinct hashes")
}
