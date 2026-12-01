package wakectl

import (
	"context"

	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
	"github.com/PHPCraftdream/rush/internal/store/db"
)

// WakeHost is the port the wakeComponent needs from the coordinator: the
// wake-stop gates, the launch/build-error port sets and the durable wake
// scheduler. Owned by this package; the root package supplies the concrete
// adapter.
type WakeHost interface {
	// OwnerDataDir reports whether sessionID resolves to a concrete owning
	// session agent and returns that agent's data directory.
	OwnerDataDir(sessionID string) (dataDir string, ok bool)
	// AddToRecheckSet defers a stopped wake to the recheck pass.
	AddToRecheckSet(sessionID string)
	// LaunchPorts is the launch-side port set WakeSession consumes.
	LaunchPorts() LaunchPorts
	// BuildErrorPorts is the build-error port set HandleDrainBuildError
	// consumes.
	BuildErrorPorts() BuildErrorPorts
	// WakeWorker is the process's durable wake scheduler (nil-safe on the
	// coordinator side).
	WakeWorker() *Scheduler
}

// wakeComponent is the coordinator's wake cluster: the gated wake dispatch,
// the drain build-error funnel and the wake-schedule lifetime filters (the
// wake-schedule storage itself stays in session.WakeScheduleStore, SCHED-05).
type wakeComponent struct {
	host WakeHost
}

// NewWakeComponent builds the wake cluster over the given host port.
func NewWakeComponent(host WakeHost) *wakeComponent {
	return &wakeComponent{host: host}
}

// WakeSession: the single wake primitive (docs/plans/2026-09-28-async-
// phase4-durable-core.md sec.3.4, attempts design 1.6). It persists nothing
// itself: by the time a caller reaches it the fact is durably committed (a
// batch completion row or a session_notices row). Its job
// is to decide -- through the ONE launch predicate drainDecision -- whether a
// Drain call is submitted to the session's owning driver: idle becomes owner
// like any call, busy queues (mailbox_queue.go's mergeQueuedCall). The
// Drain's own turn-start pull moves the notice into history. Nothing runs
// after Run returns: the attempt is accounted by the turn loop that ran it
// (drain_attempt.go).
func (w *wakeComponent) WakeSession(ctx context.Context, sessionID string, fact bool) error {
	// Check global and then the data directory of the owner that would receive
	// this wake. Keep the durable notice pending; recheck is the existing retry.
	if _, stopped, _ := stopctl.Check(""); stopped {
		w.host.AddToRecheckSet(sessionID)
		return nil
	}
	if ownerDataDir, ok := w.host.OwnerDataDir(sessionID); ok && ownerDataDir != "" {
		if _, stopped, _ := stopctl.Check(ownerDataDir); stopped {
			w.host.AddToRecheckSet(sessionID)
			return nil
		}
	}
	return WakeSession(w.host.LaunchPorts(), ctx, sessionID, fact)
}

func (w *wakeComponent) HandleDrainBuildError(sessionID string, buildErr error) error {
	return HandleDrainBuildError(w.host.BuildErrorPorts(), sessionID, buildErr)
}

// Stage 5a: the wake-schedule side of the CLI lifetime policy (operator
// decisions, docs/plans/2026-09-24-agent-wakes-and-async-job-control.md
// sec.5): an ACTIVE once schedule is open work that holds `rush run` open,
// an ACTIVE loop schedule is not -- the CLI loop cancels the session's
// loop schedules when its scope closes with nothing else open. Storage
// reads/writes stay in session.WakeScheduleStore (SCHED-05); this component
// only filters and cancels through it.

func (w *wakeComponent) OpenOnceWakeSchedules(ctx context.Context, sessionID string) ([]db.WakeSchedule, error) {
	return w.host.WakeWorker().OpenOnceWakeSchedules(ctx, sessionID)
}

func (w *wakeComponent) HasOpenOnceWakeSchedule(ctx context.Context, sessionID string) (bool, error) {
	once, err := w.OpenOnceWakeSchedules(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return len(once) > 0, nil
}

func (w *wakeComponent) CancelLoopWakeSchedules(ctx context.Context, sessionID string) (int, error) {
	return w.host.WakeWorker().CancelLoopWakeSchedules(ctx, sessionID)
}
