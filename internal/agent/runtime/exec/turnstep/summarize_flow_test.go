package turnstep

import (
	"context"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

type fakeTurnBudgetHost struct {
	TurnBudgetPort
	mailbox *mailbox.Mailbox
}

func (h *fakeTurnBudgetHost) TryAdmitRun() (func(), bool)        { return func() {}, true }
func (h *fakeTurnBudgetHost) GetMailbox(string) *mailbox.Mailbox { return h.mailbox }

func TestTurnBudgetQueuesSnapshotWhenMailboxBusy(t *testing.T) {
	budget := NewTurnBudget()
	snapshot := &agentcall.SummarizeSnapshot{}
	host := &fakeTurnBudgetHost{mailbox: &mailbox.Mailbox{State: mailbox.MbOwned}}

	err := budget.SummarizeRequested(host, nil, context.Background(), "session-1", snapshot)

	require.ErrorIs(t, err, SummarizeQueuedError())
	queued, ok := budget.SummarizeQueue().Get("session-1")
	require.True(t, ok)
	require.Same(t, snapshot, queued)
}

type fakeRecoveryHost struct {
	RecoveryHost
}

// No methods are implemented: any host method invocation would nil-panic,
// so a passing test proves the refusal path never touched the host.

func TestRecoveryRefusesNilStateBeforeTouchingHost(t *testing.T) {
	err := NewRecovery(&fakeRecoveryHost{}).RunSummarizeSilentForRecovery(
		context.Background(), "session-1", nil, agentcall.Model{}, "", "retain-user-1", 1024, nil,
	)

	require.EqualError(t, err, "automatic context recovery state is unavailable")
}

func TestSummarizeQueuedErrorAccessorPreservesIdentity(t *testing.T) {
	require.Same(t, SummarizeQueuedError(), SummarizeQueuedError())
}

func TestSummarizeNowRefusesBusySessionWithoutQueueing(t *testing.T) {
	budget := NewTurnBudget()
	host := &fakeTurnBudgetHost{mailbox: &mailbox.Mailbox{State: mailbox.MbOwned}}

	err := budget.SummarizeNow(host, nil, context.Background(), "session-1", &agentcall.SummarizeSnapshot{})

	require.ErrorIs(t, err, agentcall.ErrSessionBusy)
	_, queued := budget.SummarizeQueue().Get("session-1")
	require.False(t, queued, "a standalone summary must not park a snapshot")
}

type shortHistorySessions struct{ session.Service }

func (shortHistorySessions) Get(_ context.Context, id string) (session.Session, error) {
	return session.Session{ID: id}, nil
}

// shortHistoryHost implements only the two reads the early return needs: any
// other host method nil-panics, so a pass proves the flow stopped there.
type shortHistoryHost struct {
	RecoveryHost
	msgs []message.Message
}

func (shortHistoryHost) CompactionSessions() session.Service { return shortHistorySessions{} }

func (h shortHistoryHost) GetSessionMessages(context.Context, session.Session) ([]message.Message, error) {
	return h.msgs, nil
}

func TestSilentCompactionLeavesAShortHistoryAlone(t *testing.T) {
	host := shortHistoryHost{msgs: []message.Message{{Role: message.User}, {Role: message.Assistant}, {Role: message.User}}}

	err := NewRecovery(host).RunSummarizeSilent(context.Background(), "session-1", nil, agentcall.Model{}, "")

	require.NoError(t, err)
}
