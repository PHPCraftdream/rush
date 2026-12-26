package batchflow

// Unit coverage for the cutover glue contracts that no child test pinned
// before the move out of the agent root (found by the production revert
// checks of the move): the turn facts the arbiter decides on (debt
// classification, delegation identity, the in-process half, the chain
// ownership guard and the arrival gate), the voided-root stop filters and the
// held-question refusals.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchadapter/subagents"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchlife"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
	"github.com/stretchr/testify/require"
)

// contractHost implements both glue ports with configurable answers.
type contractHost struct {
	sessions           coresession.Service
	foreignLive        bool
	foreignErr         error
	durableChild       bool
	durableCalls       int
	autonomyConfigured bool
	autonomyEnabled    bool
	snap               drainctl.ArbiterSnapshot
	hints              *batchlife.DriverHints
	facts              agentcall.BatchCutoverFacts
	stopped            []string
	runner             batchcore.RunnerHandle
	hostID             string
	bgArrival          subagents.ContextMutex
}

func newContractHost() *contractHost {
	return &contractHost{hints: batchlife.NewDriverHints()}
}

func (h *contractHost) Nil() bool                         { return false }
func (h *contractHost) DriverClaimer() BatchDriverClaimer { return nil }
func (h *contractHost) BGArrival() *subagents.ContextMutex {
	return &h.bgArrival
}

func (h *contractHost) ForeignLiveDriver(context.Context, string) (bool, error) {
	return h.foreignLive, h.foreignErr
}
func (h *contractHost) Sessions() coresession.Service { return h.sessions }
func (h *contractHost) DurableChild(context.Context, string) (bool, error) {
	h.durableCalls++
	return h.durableChild, nil
}
func (h *contractHost) AutonomyConfigured() bool                    { return h.autonomyConfigured }
func (h *contractHost) AutonomyEnabled() bool                       { return h.autonomyEnabled }
func (h *contractHost) ArbSnapshot(string) drainctl.ArbiterSnapshot { return h.snap }
func (h *contractHost) DriverHints() *batchlife.DriverHints         { return h.hints }
func (h *contractHost) StopTree(sessionID string)                   { h.stopped = append(h.stopped, sessionID) }
func (h *contractHost) CutoverFacts() agentcall.BatchCutoverFacts   { return h.facts }
func (h *contractHost) RerunRuntime() (batchcore.RunnerHandle, string, *session.BatchStore) {
	return h.runner, h.hostID, nil
}

// contractFacts answers the batch fact reads the glue consults.
type contractFacts struct {
	agentcall.BatchCutoverFacts
	rows              session.BatchPendingDebt
	delegationLive    bool
	delegationParents []string
	own, descendants  int
	liveWorkCalls     int
	ids               []string
	held              []batchlife.BatchHeldQuestionRoute
	heldErr           error
}

func (f *contractFacts) PendingInclusiveDebt(context.Context, string) (session.BatchPendingDebt, error) {
	return f.rows, nil
}

func (f *contractFacts) LiveDelegationChildOf(_ context.Context, parent, _ string) (bool, error) {
	f.delegationParents = append(f.delegationParents, parent)
	return f.delegationLive, nil
}

func (f *contractFacts) LiveWorkSummary(context.Context, string) (int, int, error) {
	f.liveWorkCalls++
	return f.own, f.descendants, nil
}

func (f *contractFacts) DebtToolCallIDs(context.Context, session.BatchDebtSnapshot) []string {
	return f.ids
}

func (f *contractFacts) ActionableHeldQuestions(context.Context, string) ([]batchlife.BatchHeldQuestionRoute, error) {
	return f.held, f.heldErr
}

type contractSessions struct {
	coresession.Service
	parent string
}

func (s contractSessions) Get(context.Context, string) (coresession.Session, error) {
	return coresession.Session{ParentSessionID: s.parent}, nil
}

type sessionNotice = sessionnotice.PendingNoticeDebt

func notices(kinds ...string) []sessionNotice {
	out := make([]sessionNotice, len(kinds))
	for i, k := range kinds {
		out[i] = sessionNotice{ID: int64(i + 1), Kind: k}
	}
	return out
}

func readFacts(t *testing.T, h *contractHost, f *contractFacts, in drainctl.TurnFacts) drainctl.TurnFacts {
	t.Helper()
	h.facts = f
	g := NewBatchCutoverGlueComponent(h, h, nil)
	out, err := g.ReadTurnFactsBatch(context.Background(), f, "s", in)
	require.NoError(t, err)
	return out
}

func TestReadTurnFactsBatchClassifiesTheDebtRows(t *testing.T) {
	node := []session.BatchDebtNodeRef{{}}
	cases := []struct {
		name           string
		nodes          []session.BatchDebtNodeRef
		notices        []sessionNotice
		held           []batchlife.BatchHeldQuestionRoute
		wantBGShell    bool
		wantCompletion bool
		wantPending    bool
	}{
		{"bg-shell notices only", nil, notices(session.NoticeKindBGShellDone, session.NoticeKindBGShellDone), nil, true, true, true},
		{"a mixed kind is not bg-shell only", nil, notices(session.NoticeKindBGShellDone, session.NoticeKindChildQuestion), nil, false, false, true},
		{"node debt next to a bg-shell notice", node, notices(session.NoticeKindBGShellDone), nil, false, true, true},
		{"a supervision notice is a completion", nil, notices(session.NoticeKindSupervision), nil, false, true, true},
		{"node debt alone is pending", node, nil, nil, false, true, true},
		{"no debt at all", nil, nil, nil, false, true, false},
		{"a held question is never completion-only", nil, notices(session.NoticeKindBGShellDone), []batchlife.BatchHeldQuestionRoute{{NodeID: "n1"}}, true, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &contractFacts{rows: session.BatchPendingDebt{Nodes: tc.nodes, Notices: tc.notices}, held: tc.held}
			out := readFacts(t, newContractHost(), f, drainctl.TurnFacts{})
			require.Equal(t, tc.wantBGShell, out.Debt.BGShellOnly, "BGShellOnly")
			require.Equal(t, tc.wantCompletion, out.Debt.CompletionOnly, "CompletionOnly")
			require.Equal(t, tc.wantPending, out.Debt.PendingIncl, "PendingIncl")
			require.Equal(t, len(tc.notices), out.Debt.BGShellNotices)
		})
	}
}

func TestReadTurnFactsBatchReadsTheDriverAndDelegationIdentity(t *testing.T) {
	t.Run("an unreadable driver marker fails closed", func(t *testing.T) {
		h := newContractHost()
		h.foreignErr = errors.New("marker store down")
		h.facts = &contractFacts{}
		g := NewBatchCutoverGlueComponent(h, h, nil)
		_, err := g.ReadTurnFactsBatch(context.Background(), h.facts, "s", drainctl.TurnFacts{})
		require.ErrorIs(t, err, h.foreignErr)
	})
	t.Run("a live foreign driver is copied", func(t *testing.T) {
		h := newContractHost()
		h.foreignLive = true
		out := readFacts(t, h, &contractFacts{}, drainctl.TurnFacts{})
		require.True(t, out.Session.ForeignDriverLive)
	})
	t.Run("a child's parent keys the running-delegation read", func(t *testing.T) {
		h := newContractHost()
		h.sessions = contractSessions{parent: "parent-1"}
		f := &contractFacts{delegationLive: true}
		out := readFacts(t, h, f, drainctl.TurnFacts{})
		require.Equal(t, []string{"parent-1"}, f.delegationParents)
		require.True(t, out.Session.RunningDelegation)
	})
	t.Run("a root session makes no delegation read", func(t *testing.T) {
		h := newContractHost()
		h.sessions = contractSessions{}
		f := &contractFacts{delegationLive: true}
		out := readFacts(t, h, f, drainctl.TurnFacts{})
		require.Empty(t, f.delegationParents)
		require.False(t, out.Session.RunningDelegation)
	})
	t.Run("the durable-child read is skipped for an externally driven session", func(t *testing.T) {
		h := newContractHost()
		h.durableChild = true
		in := drainctl.TurnFacts{}
		in.Session.ExternallyDrivenSelf = true
		readFacts(t, h, &contractFacts{}, in)
		// the facts read the driver hints for ExternallyDrivenSelf afterwards;
		// the identity read itself is gated on the INPUT value.
		require.Zero(t, h.durableCalls)

		h2 := newContractHost()
		h2.durableChild = true
		out := readFacts(t, h2, &contractFacts{}, drainctl.TurnFacts{})
		require.Equal(t, 1, h2.durableCalls)
		require.True(t, out.Session.DurableChild)
	})
	t.Run("autonomy is read only when configured", func(t *testing.T) {
		h := newContractHost()
		h.autonomyEnabled = true
		require.False(t, readFacts(t, h, &contractFacts{}, drainctl.TurnFacts{}).Session.AutonomyEnabled)

		h2 := newContractHost()
		h2.autonomyConfigured, h2.autonomyEnabled = true, true
		require.True(t, readFacts(t, h2, &contractFacts{}, drainctl.TurnFacts{}).Session.AutonomyEnabled)
	})
}

func TestReadTurnFactsBatchCopiesTheInProcessHalf(t *testing.T) {
	t.Run("arbiter state, hint counter and driver marker", func(t *testing.T) {
		h := newContractHost()
		h.snap = drainctl.ArbiterSnapshot{AutoResumes: 2, Held: true, Suspended: true, SleepAll: true, ChainLinks: 1, ChainNoticed: true}
		h.hints.BumpHint("s")
		h.hints.ClaimExternalDriver("s")
		f := &contractFacts{own: 2, descendants: 1}
		out := readFacts(t, h, f, drainctl.TurnFacts{})
		require.Equal(t, 2, out.Session.AutoResumes)
		require.True(t, out.Session.Held)
		require.True(t, out.Session.Suspended)
		require.True(t, out.Session.SleepAll)
		require.Equal(t, 1, out.Session.ChainLinks)
		require.True(t, out.Session.ChainNoticed)
		require.Equal(t, uint64(1), out.Gate.HintNow, "the hint counter is read at the end")
		require.True(t, out.Session.ExternallyDrivenSelf)
		require.Equal(t, 3, out.Session.RunningOwnJobs, "own roots plus live delegation descendants")
		require.Equal(t, 1, f.liveWorkCalls)
	})
	t.Run("live work is read only for a sleeping session", func(t *testing.T) {
		f := &contractFacts{own: 2}
		out := readFacts(t, newContractHost(), f, drainctl.TurnFacts{})
		require.Zero(t, f.liveWorkCalls)
		require.Zero(t, out.Session.RunningOwnJobs)
	})
	t.Run("over-cap rows count only with every auto-resume slot spent", func(t *testing.T) {
		rows := session.BatchPendingDebt{Notices: notices(session.NoticeKindBGShellDone)}
		over := map[int64]struct{}{1: {}, 99: {}}

		h := newContractHost()
		h.snap = drainctl.ArbiterSnapshot{AutoResumes: drainctl.AutoResumeCap, OverCap: over}
		require.Equal(t, 1, readFacts(t, h, &contractFacts{rows: rows}, drainctl.TurnFacts{}).Debt.OverCapRows,
			"only rows that are still owed count")

		h2 := newContractHost()
		h2.snap = drainctl.ArbiterSnapshot{AutoResumes: drainctl.AutoResumeCap - 1, OverCap: over}
		require.Zero(t, readFacts(t, h2, &contractFacts{rows: rows}, drainctl.TurnFacts{}).Debt.OverCapRows)
	})
}

func TestReadTurnFactsBatchChainOwnership(t *testing.T) {
	nodes := []session.BatchDebtNodeRef{{}}
	chain := func(ids []string, n []sessionNotice) drainctl.TurnFacts {
		h := newContractHost()
		h.snap = drainctl.ArbiterSnapshot{
			ChainLinks:      drainctl.ReactionChainLimit,
			ChainBatchRoots: map[string]struct{}{"r1": {}},
		}
		f := &contractFacts{rows: session.BatchPendingDebt{Nodes: nodes, Notices: n}, ids: ids}
		return readFacts(t, h, f, drainctl.TurnFacts{})
	}
	require.True(t, chain([]string{"r1"}, nil).Session.ChainOwnsAllDebt, "every pending node debt row is a root the chain launched")
	require.False(t, chain(nil, nil).Session.ChainOwnsAllDebt, "no resolvable identity fails closed")
	require.False(t, chain([]string{"r1", "other"}, nil).Session.ChainOwnsAllDebt, "an unrelated root is not owned")
	require.False(t, chain([]string{"r1"}, notices(session.NoticeKindBGShellDone)).Session.ChainOwnsAllDebt, "a notice row intervenes")
}

func TestReadTurnFactsBatchHoldsTheArrivalGateOnlyDuringTheRead(t *testing.T) {
	t.Run("an unavailable gate fails the read", func(t *testing.T) {
		h := newContractHost()
		require.NoError(t, h.bgArrival.Lock(context.Background()))
		h.facts = &contractFacts{}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		g := NewBatchCutoverGlueComponent(h, h, nil)
		_, err := g.ReadTurnFactsBatch(ctx, h.facts, "s", drainctl.TurnFacts{})
		require.ErrorIs(t, err, context.Canceled)
	})
	t.Run("the gate is released after the read", func(t *testing.T) {
		h := newContractHost()
		readFacts(t, h, &contractFacts{}, drainctl.TurnFacts{})
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		require.NoError(t, h.bgArrival.Lock(ctx), "a leaked arrival gate would block the next completion")
	})
}

type contractRunner struct{ stopped []jobbatch.ID }

func (r *contractRunner) Submit(context.Context, jobbatch.SubmitRequest) (jobbatch.ID, error) {
	return "", nil
}

func (r *contractRunner) Stop(_ context.Context, id jobbatch.ID) error {
	r.stopped = append(r.stopped, id)
	return nil
}

func TestBatchRerunStopVoidedStopsOnlyLiveLocalRoots(t *testing.T) {
	h := newContractHost()
	runner := &contractRunner{}
	h.runner, h.hostID = runner, "host-1"
	g := NewBatchCutoverGlueComponent(h, h, nil)

	g.BatchRerunStopVoided(context.Background(), "owner", []session.BatchRerunVoidedNode{
		{RootID: "live-local", State: "running", HostID: "host-1"},
		{RootID: "settled-local", State: "done", HostID: "host-1"},
		{RootID: "live-foreign", State: "running", HostID: "host-2"},
		{RootID: "delegation", State: "done", HostID: "host-1", ChildSessionID: "child-1"},
	})

	require.Equal(t, []jobbatch.ID{"live-local"}, runner.stopped,
		"a settled root and a root on another host are never stopped")
	require.Equal(t, []string{"child-1"}, h.stopped, "a voided delegation's child tree stops regardless of the root's own state")
}

func TestHeldQuestionRefusals(t *testing.T) {
	route := batchlife.BatchHeldQuestionRoute{NodeID: "n1", ChildSessionID: "child-1", Question: "which one?"}
	component := func(held []batchlife.BatchHeldQuestionRoute, err error) *BatchCutoverGlueComponent {
		h := newContractHost()
		h.facts = &contractFacts{held: held, heldErr: err}
		return NewBatchCutoverGlueComponent(h, h, nil)
	}
	ctx := context.Background()

	t.Run("the await refusal", func(t *testing.T) {
		require.NoError(t, component(nil, nil).HeldQuestionAwaitRefusal(ctx, "owner"))
		require.ErrorIs(t, component([]batchlife.BatchHeldQuestionRoute{route}, nil).HeldQuestionAwaitRefusal(ctx, "owner"), batchlife.ErrBatchAwaitHeldQuestion)
		require.Error(t, component(nil, errors.New("unreadable")).HeldQuestionAwaitRefusal(ctx, "owner"),
			"an unreadable read must not let the await pass")
	})
	t.Run("the resume refusal", func(t *testing.T) {
		require.Empty(t, component(nil, nil).BatchHeldQuestionResumeRefusal(ctx, "owner", "child-1"))
		require.Contains(t, component([]batchlife.BatchHeldQuestionRoute{route}, nil).BatchHeldQuestionResumeRefusal(ctx, "owner", "child-1"), "HELD batch question")
		require.Contains(t, component([]batchlife.BatchHeldQuestionRoute{route}, nil).BatchHeldQuestionResumeRefusal(ctx, "owner", "child-1"), childagent.NoInjectAgentNext)
		require.Empty(t, component([]batchlife.BatchHeldQuestionRoute{route}, nil).BatchHeldQuestionResumeRefusal(ctx, "owner", "another-child"),
			"a hold on a different child does not refuse this resume")
		require.Contains(t, component(nil, errors.New("unreadable")).BatchHeldQuestionResumeRefusal(ctx, "owner", "child-1"), "held-question state is unavailable",
			"an unreadable read does not prove the absence of a hold")
		require.Contains(t, component(nil, errors.New("unreadable")).BatchHeldQuestionResumeRefusal(ctx, "owner", "child-1"), childagent.NoInjectAgentNext)
	})
	t.Run("the resume hint", func(t *testing.T) {
		require.Empty(t, component(nil, nil).BatchHeldQuestionResumeHint(ctx, "owner"))
		require.NotEmpty(t, component([]batchlife.BatchHeldQuestionRoute{route}, nil).BatchHeldQuestionResumeHint(ctx, "owner"))
		require.Empty(t, component([]batchlife.BatchHeldQuestionRoute{route}, errors.New("unreadable")).BatchHeldQuestionResumeHint(ctx, "owner"),
			"a failed read yields no hint even when it returned routes")
	})
}
