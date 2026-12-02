package bground

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/batch/sessionbatch"
	core "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
	"github.com/stretchr/testify/require"
)

// fakeShells records PruneOverCap and serves the over-cap count and the
// inclusive debt; every other ShellPort member is carried by the embedded
// interface and panics if the code under test ever calls it.
type fakeShells struct {
	ShellPort
	overCap   int
	debt      sessionbatch.BatchPendingDebt
	debtErr   error
	pruned    [][]sessionnotice.PendingNoticeDebt
	prunedFor []string
}

func (f *fakeShells) OverCapCount(string) int { return f.overCap }

func (f *fakeShells) PendingInclusiveDebt(context.Context, string) (sessionbatch.BatchPendingDebt, error) {
	return f.debt, f.debtErr
}

func (f *fakeShells) PruneOverCap(sessionID string, notices []sessionnotice.PendingNoticeDebt) {
	f.prunedFor = append(f.prunedFor, sessionID)
	f.pruned = append(f.pruned, notices)
}

type fakeBackgroundPolicy struct{ PolicyPort }

func (fakeBackgroundPolicy) DebtCheckBudget() time.Duration { return time.Second }

// TestPruneBGShellOverCap pins the arrival-time prune of over-cap background
// shell completions: it prunes with the pending notice debt only when the
// session remembers over-cap rows, and an unreadable debt leaves the set
// alone.
// Revert-check: removing the `c.Shells.PruneOverCap(sessionID, rows.Notices)`
// call makes the first case report no prune.
func TestPruneBGShellOverCap(t *testing.T) {
	notices := []sessionnotice.PendingNoticeDebt{{}, {}}

	t.Run("over-cap rows are pruned with the pending notice debt", func(t *testing.T) {
		shells := &fakeShells{overCap: 2, debt: sessionbatch.BatchPendingDebt{Notices: notices}}
		c := &BackgroundComponent{Shells: shells, Policy: fakeBackgroundPolicy{}}

		c.PruneBGShellOverCap("sess-1")

		require.Equal(t, []string{"sess-1"}, shells.prunedFor, "the session's over-cap set is pruned exactly once")
		require.Equal(t, [][]sessionnotice.PendingNoticeDebt{notices}, shells.pruned, "the prune receives the notice debt read at arrival")
	})

	t.Run("no over-cap rows means no debt read and no prune", func(t *testing.T) {
		shells := &fakeShells{overCap: 0, debt: sessionbatch.BatchPendingDebt{Notices: notices}}
		c := &BackgroundComponent{Shells: shells, Policy: fakeBackgroundPolicy{}}

		c.PruneBGShellOverCap("sess-1")

		require.Empty(t, shells.prunedFor)
	})

	t.Run("an unreadable debt leaves the set as it is", func(t *testing.T) {
		shells := &fakeShells{overCap: 2, debtErr: errors.New("db unavailable")}
		c := &BackgroundComponent{Shells: shells, Policy: fakeBackgroundPolicy{}}

		c.PruneBGShellOverCap("sess-1")

		require.Empty(t, shells.prunedFor)
	})
}

// fakeDepthSessions is a session service whose agent-depth store reports a
// fixed remaining depth; every other method panics through the embedded
// interface.
type fakeDepthSessions struct {
	core.Service
	remaining int
}

func (f fakeDepthSessions) CreateTaskSessionWithAgentDepth(context.Context, string, string, string, int) (core.Session, error) {
	panic("unexpected CreateTaskSessionWithAgentDepth")
}

func (f fakeDepthSessions) ResolveAgentDepth(context.Context, string, int) (int, error) {
	return f.remaining, nil
}

func (f fakeDepthSessions) ResolveSavedAgentDepth(context.Context, string) (int, error) {
	panic("unexpected ResolveSavedAgentDepth")
}

func (f fakeDepthSessions) LowerAgentDepth(context.Context, string, int) error {
	panic("unexpected LowerAgentDepth")
}

type fakeDepthDispatch struct{ SubDispatchPort }

func (fakeDepthDispatch) ReadyWait() error { return nil }

type fakeDepthPolicy struct {
	SubPolicyPort
	sessions core.Service
	exceeded error
}

func (f fakeDepthPolicy) Sessions() core.Service       { return f.sessions }
func (f fakeDepthPolicy) ErrAgentDepthExceeded() error { return f.exceeded }

// TestRunSubAgentRefusesWhenDepthIsExhausted pins the depth gate of a new
// sub-agent dispatch: with no depth left the call returns the root's
// depth-exceeded text as a tool error response and creates nothing (the
// fakes panic on any session creation).
// Revert-check: disabling the `remaining == 0` branch lets the dispatch go on
// to the session creation, which the fake turns into a panic.
func TestRunSubAgentRefusesWhenDepthIsExhausted(t *testing.T) {
	exceeded := errors.New("agent depth exceeded for this test")
	c := &SubagentsComponent{
		Dispatch: fakeDepthDispatch{},
		Policy:   fakeDepthPolicy{sessions: fakeDepthSessions{remaining: 0}, exceeded: exceeded},
	}

	resp, err := c.RunSubAgent(context.Background(), SubAgentParams{SessionID: "parent", Prompt: "do it"})

	require.NoError(t, err, "a refused dispatch is a tool response, not a Go error")
	require.True(t, resp.IsError, "the depth refusal is an error response")
	require.Equal(t, exceeded.Error(), resp.Content)
}
