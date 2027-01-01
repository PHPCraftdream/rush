package runfinish

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
	cliproc "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/proc"
)

// HardKillGrace is how long a `rush run` may take to exit after its deadline
// before the process is force-killed.
const HardKillGrace = 60 * time.Second

// hardKillDiagnosticBudget bounds the last line on stderr.
const hardKillDiagnosticBudget = 250 * time.Millisecond

// InstallRunDeadline arms the wall-clock guards of one `rush run` and returns
// the context the run must use plus a stop func (call it on every return).
//
// The deadline is timeoutDur (--timeout) or, when that is not set, defaultCap
// (the default cap, RUSH_RUN_DEFAULT_HARD_TIMEOUT). Both are the SAME graceful
// context deadline: a loop that is waiting -- phase 4 holds the run open for
// jobs and reaction chains -- ends through its normal exit (envelope,
// --on-finish, App.Shutdown) instead of being killed; the command renderer
// prints the timeout notice. Only a process still alive `grace` past the
// deadline (a deadlock, a read that ignores ctx) is force-killed through exit
// (124): that is the zombie backstop, and it holds the session lock no longer
// than the deadline plus the grace.
//
// The cap is not re-armed on progress: nothing observable from outside the loop
// tells a healthy wait from a wedged process, so a wait longer than the cap
// needs an explicit --timeout.
func InstallRunDeadline(ctx context.Context, timeoutDur, defaultCap, grace time.Duration, stderr io.Writer, exit func(int)) (context.Context, func()) {
	return installRunDeadlineWithTimer(ctx, timeoutDur, defaultCap, grace, stderr, exit, func(delay time.Duration, fire func()) func() {
		timer := time.AfterFunc(delay, fire)
		return func() { timer.Stop() }
	})
}

func installRunDeadlineWithTimer(ctx context.Context, timeoutDur, defaultCap, grace time.Duration, stderr io.Writer, exit func(int), armTimer func(time.Duration, func()) func()) (context.Context, func()) {
	deadline, isCap := timeoutDur, false
	if deadline <= 0 {
		deadline, isCap = defaultCap, true
	}
	source := "--timeout"
	if isCap {
		source = "default cap (RUSH_RUN_DEFAULT_HARD_TIMEOUT; no --timeout set)"
	}
	ctx, cancel := context.WithTimeoutCause(ctx, deadline, &watchdog.RunTimeoutCause{
		Duration: deadline, Source: source, DefaultCap: isCap,
	})
	timerStop := armTimer(deadline+grace, hardKillCallback(ctx, deadline, grace, isCap, stderr, exit))
	return ctx, func() {
		timerStop()
		cancel()
	}
}

// StopTreesThenExit makes a forced exit take the run's commands with it.
func StopTreesThenExit(exit func(int)) func(int) {
	return cliproc.BoundedStopThenExit(
		proctrack.StopTrackedProcessTrees,
		exit,
		os.Exit,
		cliproc.ProcessStopBudget,
		func(delay time.Duration, fire func()) func() {
			timer := time.AfterFunc(delay, fire)
			return func() { timer.Stop() }
		},
	)
}

// hardKillCallback says why it kills the run, waiting for the write only
// briefly (nobody may be reading stderr), and exits with 124.
func hardKillCallback(ctx context.Context, deadline, grace time.Duration, isCap bool, stderr io.Writer, exit func(int)) func() {
	return hardKillCallbackWithTimer(ctx, deadline, grace, isCap, stderr, exit, func(delay time.Duration, fire func()) func() {
		timer := time.AfterFunc(delay, fire)
		return func() { timer.Stop() }
	})
}

func hardKillCallbackWithTimer(ctx context.Context, deadline, grace time.Duration, isCap bool, stderr io.Writer, exit func(int), armTimer func(time.Duration, func()) func()) func() {
	// Independent timer callbacks can execute out of order, so wait for this
	// run's context rather than assuming the callback fired at its deadline.
	return func() {
		<-ctx.Done()
		if cause, ok := context.Cause(ctx).(*watchdog.RunTimeoutCause); !ok || cause == nil {
			return
		}
		message := fmt.Sprintf(
			"rush: run exceeded %s (timeout %s + %s grace) without exiting — force-killing\n",
			deadline+grace, deadline, grace)
		if isCap {
			message = fmt.Sprintf(
				"rush: run exceeded its default cap of %s + %s grace (no --timeout set; override via RUSH_RUN_DEFAULT_HARD_TIMEOUT) without exiting — force-killing\n",
				deadline, grace)
		}
		writeDone := make(chan struct{})
		go func() {
			_, _ = io.WriteString(stderr, message)
			close(writeDone)
		}()
		timerDone := make(chan struct{})
		stopTimer := armTimer(hardKillDiagnosticBudget, func() { close(timerDone) })
		select {
		case <-writeDone:
			stopTimer()
		case <-timerDone:
		}
		exit(124)
	}
}
