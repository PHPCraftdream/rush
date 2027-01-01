package cliproc

import (
	"context"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Breaking edit: moving armTimer after stopTrees leaves a blocked teardown without a forced exit.
func TestBoundedProcessStopRunsForceExitWhileTreeBlocks(t *testing.T) {
	t.Parallel()

	stopEntered, releaseStop := make(chan struct{}), make(chan struct{})
	stopDone := make(chan struct{})
	forceExited := make(chan int, 1)
	armed := make(chan func(), 1)
	auditExited := make(chan int, 1)
	stop := BoundedStopThenExit(func() {
		close(stopEntered)
		<-releaseStop
	}, func(code int) { auditExited <- code }, func(code int) {
		forceExited <- code
	}, time.Second, func(_ time.Duration, fire func()) func() {
		armed <- fire
		return func() {}
	})

	go func() { stop(143); close(stopDone) }()
	<-stopEntered
	(<-armed)()
	if code := <-forceExited; code != 143 {
		t.Fatalf("forced exit code=%d, want 143", code)
	}
	close(releaseStop)
	<-stopDone
	if code := <-auditExited; code != 143 {
		t.Fatalf("audit exit code=%d, want 143", code)
	}
}

// Breaking edit: making forced exit wait for exit(code) lets a blocked audit exit prevent termination.
func TestBoundedProcessStopRunsForceExitWhileAuditExitBlocks(t *testing.T) {
	t.Parallel()

	finalizeEntered, releaseFinalize := make(chan struct{}), make(chan struct{})
	stopDone := make(chan struct{})
	forceExited := make(chan int, 1)
	armed := make(chan func(), 1)
	stop := BoundedStopThenExit(func() {}, func(int) {
		close(finalizeEntered)
		<-releaseFinalize
	}, func(code int) { forceExited <- code }, time.Second, func(_ time.Duration, fire func()) func() {
		armed <- fire
		return func() {}
	})

	go func() { stop(143); close(stopDone) }()
	<-finalizeEntered
	(<-armed)()
	if code := <-forceExited; code != 143 {
		t.Fatalf("forced exit code=%d, want 143", code)
	}
	close(releaseFinalize)
	<-stopDone
}

// Breaking edit: removing defer stopDeadline leaves the forced-exit timer armed after exit returns.
func TestBoundedProcessStopCancelsDeadlineBeforeCallback(t *testing.T) {
	var timerCallback func()
	timerStopped := false
	exits := make(chan int, 1)
	forceExits := make(chan int, 1)
	stop := BoundedStopThenExit(func() {}, func(code int) { exits <- code }, func(code int) {
		forceExits <- code
	}, time.Second, func(_ time.Duration, fire func()) func() {
		timerCallback = func() {
			if !timerStopped {
				fire()
			}
		}
		return func() { timerStopped = true }
	})
	stop(130)
	if !timerStopped {
		t.Fatal("deadline was not canceled after audit exit returned")
	}
	if timerCallback == nil {
		t.Fatal("deadline callback was not armed")
	}
	timerCallback()
	if got := <-exits; got != 130 {
		t.Fatalf("exit code=%d, want 130", got)
	}
	select {
	case code := <-forceExits:
		t.Fatalf("forced exit fired after cancellation with code %d", code)
	default:
	}
}

func TestProcessStopFirstRequest(t *testing.T) {
	var calls []string
	var deadline func()
	stop := newProcessStop(func() { calls = append(calls, "trees") }, func(code int) {
		if code != 130 {
			t.Errorf("exit code=%d", code)
		}
		calls = append(calls, "exit")
	}, func(f func()) func() {
		deadline = f
		return func() { calls = append(calls, "disarm") }
	})
	stop(130)
	stop(143)
	if deadline == nil || len(calls) != 3 || calls[0] != "trees" || calls[1] != "exit" || calls[2] != "disarm" {
		t.Fatalf("first request did not exit once after tree teardown: %v", calls)
	}
}

func TestProcessStopDeadlineDoesNotWaitForTeardown(t *testing.T) {
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	armed := make(chan func(), 1)
	var exits atomic.Int64
	stop := newProcessStop(func() { close(entered); <-release }, func(int) { exits.Add(1) }, func(f func()) func() {
		armed <- f
		return func() {}
	})
	go func() { defer close(done); stop(143) }()
	t.Cleanup(func() { close(release); <-done })
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("stop never reached tree teardown")
	}
	select {
	case fire := <-armed:
		fire()
	case <-time.After(5 * time.Second):
		t.Fatal("exit deadline was not armed before teardown")
	}
	if exits.Load() != 1 {
		t.Fatal("deadline did not exit while teardown was blocked")
	}
}

func TestProcessStopOwnsCommandSignals(t *testing.T) {
	restore := SetProcessStopInstalledForTests(true)
	t.Cleanup(restore)
	if got := CommandSignals(os.Interrupt, syscall.SIGTERM); len(got) != 0 {
		t.Fatalf("competing command signals: %v", got)
	}
	parent, cancel := context.WithCancel(t.Context())
	ctx, stop := CommandSignalContext(parent, os.Interrupt)
	defer stop()
	cancel()
	if ctx.Err() != context.Canceled {
		t.Fatal("caller cancellation must still propagate")
	}
}
