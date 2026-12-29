// T13, list part (#1130): `sessions list` orders by delegation-subtree
// activity — a busy child lifts its root to the top without the root's own
// row ever changing.

package sesskit

import (
	"context"
	"errors"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

type stubActivitySvc struct {
	session.Service
	active map[string]int64
}

func (s *stubActivitySvc) SubtreeUpdatedAt(_ context.Context, id string) (int64, error) {
	return s.active[id], nil
}

// Revert-check: flipping OrderBySubtreeActivity's comparison (oldest-first)
// turns this test red.
func TestOrderBySubtreeActivity_BusyChildLiftsItsRoot(t *testing.T) {
	svc := &stubActivitySvc{active: map[string]int64{
		"quiet":  1_000_100, // the freshest OWN row — old ordering would put it first
		"active": 1_000_200, // max over its subtree: the child sits at 1_000_200
	}}
	sessions := []session.Session{
		{ID: "quiet", UpdatedAt: 1_000_100},
		{ID: "active", UpdatedAt: 1_000_000},
	}

	OrderBySubtreeActivity(context.Background(), svc, sessions)

	require.Equal(t, "active", sessions[0].ID, "the root with the busy child is listed first")
	require.Equal(t, "quiet", sessions[1].ID)
}

type brokenTreeSvc struct{ session.Service }

func (brokenTreeSvc) SubtreeBudget(context.Context, string) (float64, error) {
	return 0, errors.New("tree is damaged")
}

// Fails if SessionBudget shows the own cost in silence when the sub-agents could
// not be read.
func TestSessionBudgetSaysWhenSubAgentsAreLeftOut(t *testing.T) {
	var cost float64
	warning := cmdtest.CaptureStderr(t, func() {
		cost = SessionBudget(context.Background(), brokenTreeSvc{}, session.Session{ID: "root", OwnCost: 1.5})
	})
	require.InDelta(t, 1.5, cost, 1e-9)
	require.Contains(t, warning, "session root leaves out its sub-agents: tree is damaged")
}
