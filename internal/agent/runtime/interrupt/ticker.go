package interrupt

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/diskport"
)

// StartTicker launches a goroutine that polls pending_injects for an
// interrupt=true row for sessionID every InjectTick, for as long as
// ctx is live (i.e. the duration of the owning turn). On each interrupt row
// it consumes it, requeues the already-persisted message via
// ConsumeInterruptInjectAndEnqueue, and cancels the running generation.
//
// CORRECTED (task #421/P0-1; the original text here claimed "a replacement
// turn runs under the same coordinator-level Run", which stopped being true
// once HandleTick started marking calls FromDurableQueue=true —
// see mailbox.go's guard on mb.Replacement): for a durable-queue-originated
// interrupt, cancelling the current generation does NOT hand this Run() call
// a replacement turn to keep running — sessionAgent.Run's turn loop simply
// ends (hasNext=false), and this ticker's own ctx (the owning Run call's)
// is cancelled right along with it, so the ticker exits too. The durable row
// is the only remaining owner of the interrupted work; it is executed
// SEPARATELY, in the same OS process but outside this Run call, by
// RunNonInteractive's DrainSessionNow call (internal/app/app.go) once this
// Run() returns — not by this ticker continuing to poll for it. The one
// case this ticker DOES keep ticking across is a NON-durable interrupt
// (InterruptAndSend, still sets mb.Replacement): that replacement genuinely
// does run under this same Run call, and remains interruptible by a second
// cross-process interrupt via this same ticker, exactly as originally
// documented. The goroutine also exits when ctx is cancelled (turn finished/
// aborted), so it never outlives the turn either way.
//
// Returns a channel closed when the ticker goroutine exits. Callers should defer
// a receive from it so the goroutine has fully joined before returning, avoiding
// in-flight HandleTick execution after context cancellation and DB cleanup.
func StartTicker(tree Tree, durable Durable, ops TickOps, ctx context.Context, sessionID string) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(ops.InjectTick())
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// P1-3 fix: give each tick a bounded operation deadline so that
				// even if HandleTick blocks (e.g., on a DB call or
				// downstream dependency that ignores parent ctx cancellation),
				// the tick returns within TickTimeout and we
				// can observe ctx.Done() on the next loop iteration.
				tickCtx, tickCancel := context.WithTimeout(ctx, ops.TickTimeout())
				_, err := HandleTick(tree, durable, ops, tickCtx, sessionID)
				tickCancel()

				if err != nil {
					if TickStopsFor(durable, err) {
						slog.Error("coordinator: interrupt-inject cannot cross the durable queue; the dependency is permanently unavailable for this epoch", "session_id", sessionID, "err", err)
						return
					}
					if errors.Is(err, context.DeadlineExceeded) {
						// This is a signal that some operation inside HandleTick
						// blocked without respecting ctx cancellation. Log at warning level
						// so it's visible in production and warrants investigation, but don't
						// stop the ticker — subsequent ticks may succeed.
						slog.Warn("coordinator: interrupt-inject tick timed out",
							"session_id", sessionID, "timeout", ops.TickTimeout())
					} else {
						slog.Warn("coordinator: interrupt-inject tick failed",
							"session_id", sessionID, "err", err)
					}
					continue
				}
				// Continue ticking. Whether a replacement turn "remains
				// interruptible by this same ticker" depends on which path
				// fired above — see StartTicker's own doc for the
				// distinction (task #421/P0-1 correction): a durable-queue
				// interrupt has no replacement turn under THIS Run call at
				// all (the row is executed separately, after Run returns),
				// so this loop iteration is really just clearing the way for
				// the ctx-cancellation exit that follows shortly. A
				// non-durable interrupt's replacement genuinely does run
				// here and stays covered by this same ticker. Either way,
				// subsequent interrupts are handled correctly (the durable
				// queue serves FIFO ordering regardless of which path
				// consumes it).
			}
		}
	}()
	return done
}

// TickStopsFor reports whether a tick error must STOP the
// interrupt-inject ticker (gh#11a): a permanently non-durable dependency
// (the host's DiskUnavailable sentinel) and the diskport
// ErrDiskProviderNotDurable sentinel can never succeed on a later tick. The
// peeked inject row stays in place for an explicit operator action or a
// newly admitted epoch instead of spinning refusals until shutdown.
func TickStopsFor(durable interface{ DiskUnavailable() error }, err error) bool {
	return errors.Is(err, diskport.ErrDiskProviderNotDurable) || errors.Is(err, durable.DiskUnavailable())
}
