// C7: the reset-triple unit probe moved into the RunLoop's own package.
// The root harness's *App-built RunEnv is not reachable from here, so the
// probe builds a minimal RunEnv whose Messages closure returns a
// List-only fake (the reset re-snapshots the baseline and handles a List
// failure by falling back to live events).

package apprun

import (
	"context"
	"testing"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

type resetProbeMessages struct {
	message.Service
}

func (m *resetProbeMessages) List(ctx context.Context, sessionID string) ([]message.Message, error) {
	return nil, nil
}

// TestResetForReviewerPassClearsCachedTerminalTriple pins R2-4's "reset
// clears cache/context/cancel as one unit" requirement: a terminal
// reconciliation triple cached by the primary phase must not survive
// ResetForReviewerPass. Its probe context derives from the primary
// phase's own (already canceled) ctx and finish()'s defer has already
// fired its cancel, so reset must RELEASE the stale probe context — not
// merely drop the reference — and drop all three fields together.
func TestResetForReviewerPassClearsCachedTerminalTriple(t *testing.T) {
	loop := &RunLoop{env: RunEnv{Messages: func() message.Service { return &resetProbeMessages{} }}, sess: coresession.Session{ID: "reset-triple"}}

	probeCtx, probeCancel := context.WithCancel(context.Background())
	loop.cachedTerminal = &TerminalReconciliation{}
	loop.cachedTerminalCtx = probeCtx
	loop.cachedTerminalCancel = probeCancel

	loop.ResetForReviewerPass(context.Background())

	require.Nil(t, loop.cachedTerminal)
	require.Nil(t, loop.cachedTerminalCtx)
	require.Nil(t, loop.cachedTerminalCancel)
	require.ErrorIs(t, probeCtx.Err(), context.Canceled)
}
