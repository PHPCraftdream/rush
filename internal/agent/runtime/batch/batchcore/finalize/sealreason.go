package finalize

import (
	"context"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/gate"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// MapFinalizationSealReason derives the typed seal refusal cause from the
// facts the gate observed; a held question is a pause path, not a reason.
func MapFinalizationSealReason(f gate.Facts) session.AgentFinalizationSealReason {
	switch {
	case f.Cancelled:
		return session.AgentFinalizationSealCancelled
	case !f.Complete:
		return session.AgentFinalizationSealScopeIncomplete
	case f.Descendants > 0:
		return session.AgentFinalizationSealDescendantsActive
	case f.Debt > 0:
		return session.AgentFinalizationSealReactionDebt
	case f.PhysicalHolds > 0:
		return session.AgentFinalizationSealPhysicalHolds
	case f.QueuedCalls > 0:
		return session.AgentFinalizationSealQueuedCalls
	default:
		return session.AgentFinalizationSealNone
	}
}

// WaitFinalizationRound sleeps until the change signal, the poll timer, or the
// context wakes the loop; a nil signal means only the timer and context.
func WaitFinalizationRound(ctx context.Context, poll time.Duration, changed <-chan struct{}) error {
	timer := time.NewTimer(poll)
	defer timer.Stop()
	if changed == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	case <-timer.C:
		return nil
	}
}
