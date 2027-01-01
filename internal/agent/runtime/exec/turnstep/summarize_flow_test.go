package turnstep

import (
	"context"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/promptcache"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

type fakeTurnBudgetHost struct {
	TurnBudgetPort
	mailbox      *mailbox.Mailbox
	tryAdmitRuns int
	dones        int
	mailboxes    int
}

func (h *fakeTurnBudgetHost) TryAdmitRun() (func(), bool) {
	h.tryAdmitRuns++
	return func() { h.dones++ }, true
}

func (h *fakeTurnBudgetHost) GetMailbox(string) *mailbox.Mailbox {
	h.mailboxes++
	return h.mailbox
}

func TestTurnBudgetQueuesSnapshotWhenMailboxBusy(t *testing.T) {
	budget := NewTurnBudget()
	snapshot := &agentcall.SummarizeSnapshot{}
	host := &fakeTurnBudgetHost{mailbox: &mailbox.Mailbox{State: mailbox.MbOwned}}

	err := budget.SummarizeRequested(host, nil, context.Background(), "session-1", snapshot)

	require.ErrorIs(t, err, SummarizeQueuedError())
	queued, ok := budget.SummarizeQueue().Get("session-1")
	require.True(t, ok)
	require.Same(t, snapshot, queued)
	require.Equal(t, 1, host.tryAdmitRuns)
	require.Equal(t, 1, host.dones)
	require.Equal(t, 1, host.mailboxes)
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
	require.Equal(t, 1, host.tryAdmitRuns)
	require.Equal(t, 1, host.dones)
	require.Equal(t, 1, host.mailboxes)
}

type shortHistorySessions struct {
	session.Service
	gets *int
}

func (s shortHistorySessions) Get(_ context.Context, id string) (session.Session, error) {
	*s.gets++
	return session.Session{ID: id}, nil
}

type shortHistoryMessages struct {
	message.Service
	msgs []message.Message
}

func (m shortHistoryMessages) List(context.Context, string) ([]message.Message, error) {
	return m.msgs, nil
}

// shortHistoryHost implements only the reads the early return needs: any
// other host method nil-panics, so a pass proves the flow stopped there.
type shortHistoryHost struct {
	RecoveryHost
	compactionSessions int
	sessionGets        int
	messageGets        int
	msgs               []message.Message
}

func (h *shortHistoryHost) CompactionSessions() session.Service {
	h.compactionSessions++
	return shortHistorySessions{gets: &h.sessionGets}
}

func (h *shortHistoryHost) CompactionMessages() message.Service {
	return shortHistoryMessages{msgs: h.msgs}
}

func (h *shortHistoryHost) GetSessionMessages(context.Context, session.Session) ([]message.Message, error) {
	h.messageGets++
	return h.msgs, nil
}

func TestSilentCompactionLeavesAShortHistoryAlone(t *testing.T) {
	host := &shortHistoryHost{msgs: []message.Message{{Role: message.User}, {Role: message.Assistant}, {Role: message.User}}}

	err := NewRecovery(host).RunSummarizeSilent(context.Background(), "session-1", nil, agentcall.Model{}, "")

	require.NoError(t, err)
	require.Equal(t, 1, host.compactionSessions)
	require.Equal(t, 1, host.sessionGets)
	require.Equal(t, 1, host.messageGets)
}

// Breaks when RememberPrefix keeps prefixes no cache can serve.
func TestRememberPrefixDropsExpired(t *testing.T) {
	t.Parallel()

	budget := &TurnBudget{prefixes: csync.NewMap[string, promptcache.SessionPrefix]()}
	budget.RememberPrefix("old", promptcache.SessionPrefix{At: time.Now().Add(-2 * prefixMaxAge)})
	budget.RememberPrefix("new", promptcache.SessionPrefix{At: time.Now()})

	_, ok := budget.prefixes.Get("old")
	require.False(t, ok)
	_, ok = budget.prefixes.Get("new")
	require.True(t, ok)
}
