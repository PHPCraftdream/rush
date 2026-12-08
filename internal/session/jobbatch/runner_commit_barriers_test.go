package jobbatch

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuntimeCommitEventBarriers(t *testing.T) {
	t.Parallel()
	for _, typ := range []EventType{EventStopRequested, EventRelease, EventCapacityAvailable, EventHostClosing} {
		t.Run(string(typ), func(t *testing.T) {
			t.Parallel()
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
				if tr.Event.Type == typ {
					entered <- struct{}{}
					<-release
				}
				return nil
			})
			b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
			stopped := make(chan struct{}, 2)
			a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{stop: func(context.Context) error { stopped <- struct{}{}; return nil }})
			if typ == EventRelease {
				runtimeTestFinish(t, ctx, r, a, StateCompleted)
				runtimeTestWait(t, ctx, b)
			}
			before := runtimeTestPage(t, ctx, r)
			reply := make(chan error, 1)
			go func() {
				switch typ {
				case EventStopRequested:
					reply <- r.Stop(ctx, "r")
				case EventRelease:
					reply <- r.Release(ctx, "r")
				case EventCapacityAvailable:
					reply <- r.CapacityAvailable(ctx, "")
				case EventHostClosing:
					reply <- r.Close(ctx)
				}
			}()
			runtimeTestReceive(t, ctx, entered)
			page := runtimeTestPage(t, ctx, r)
			require.Equal(t, before.Head, page.Head, "event published before commit")
			require.Zero(t, page.Final)
			select {
			case <-reply:
				t.Fatal("reply before commit")
			default:
			}
			if typ == EventStopRequested || typ == EventHostClosing {
				runtimeTestReceive(t, ctx, stopped)
			}
			close(release)
			if typ != EventRelease {
				a.report(Result{State: StateCompleted})
				runtimeTestWait(t, ctx, b)
			}
			require.NoError(t, runtimeTestReceive(t, ctx, reply))
			if typ != EventHostClosing {
				runtimeTestClose(t, ctx, r)
			}
		})
	}
}

// A decided-true consumer's Start may not dispatch before the durable
// publication of the transition that closed the decision.
func TestRuntimeCommitDecisionStartAfterPublication(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	var settledHead uint64
	// The hook cannot close over r (declared by the same statement), but it
	// only runs after Submit, by which time owner is set.
	var owner *Runner
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSettled {
			entered <- struct{}{}
			// Capture the exact feed.head watermark under feed.mu while
			// this hook blocks and BEFORE this transition publishes: each
			// publication appends at least its primary record, so head has
			// not yet advanced past this watermark.
			mu.Lock()
			owner.feed.mu.Lock()
			settledHead = owner.feed.head
			owner.feed.mu.Unlock()
			mu.Unlock()
			<-release
		}
		return nil
	})
	owner = r
	b := runtimeTestSubmit(t, ctx, r, "r", runtimeTestBatch(ModeParallel, NotifyAll,
		logicTestTask("g"), logicTestTask("cd", "g")))
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	a.report(Result{State: StateCompleted})
	runtimeTestReceive(t, ctx, entered)
	// Synchronous publication oracle, no channel sampling and no timing
	// window: dispatchProbe runs at the dispatchStart boundary on THIS
	// runner's owner loop and reads the durable publication watermark
	// (feed.head, advanced by publish→appendRecords under feed.mu, the same
	// mutex publication itself uses) under the same feed.mu. While the loop
	// is parked in the commit hook, settledHead is the pre-publication
	// watermark; a dispatch moved to immediately before publication (before
	// appendRecords) observes head == settledHead — no record appended, no
	// advance — and fails right here; the legitimate post-publication
	// dispatch observes head > settledHead because appendRecords happens-
	// before dispatchStart inside publish and this transition appends at
	// least its primary record.
	var observed []Launch
	r.dispatchProbe = func(l Launch) {
		r.feed.mu.Lock()
		head := r.feed.head
		r.feed.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		if head <= settledHead {
			t.Errorf("logical Start %s dispatched before publication (head %d, watermark %d)", l.ID, head, settledHead)
		}
		observed = append(observed, l)
	}
	close(release)
	accepted := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{})
	if accepted.launch.ID != "r.2" {
		t.Fatalf("consumer launch %+v", accepted.launch)
	}
	// Copy/validate the observation and watermark under the lock, then
	// unlock BEFORE any Finish/Wait: the Settled commit hook of a later
	// transition re-enters mu, so holding mu across runtimeTestFinish would
	// deadlock the owner loop against this goroutine.
	mu.Lock()
	count, firstID := len(observed), ID("")
	if count == 1 {
		firstID = observed[0].ID
	}
	mu.Unlock()
	if count != 1 || firstID != "r.2" {
		t.Fatalf("dispatch observations %d (first %s), want exactly r.2", count, firstID)
	}
	runtimeTestFinish(t, ctx, r, accepted, StateCompleted)
	require.Equal(t, StateCompleted, runtimeTestWait(t, ctx, b).State)
	runtimeTestClose(t, ctx, r)
}

func TestRuntimeCommitEmptyDoneBarrier(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var batch *Batch
	r, _, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventSubmit {
			entered <- struct{}{}
			<-release
		}
		return nil
	})
	reply := make(chan *Batch, 1)
	go func() {
		b, _ := r.Submit(ctx, SubmitRequest{Root: "r", Spec: runtimeTestBatch(ModeParallel, NotifyAll)})
		reply <- b
	}()
	runtimeTestReceive(t, ctx, entered)
	// Only the loop writes this map; the hook-entry channel is the read barrier.
	batch = r.batches["r"]
	select {
	case <-batch.Done():
		t.Fatal("Done before commit")
	default:
	}
	close(release)
	require.Equal(t, batch, runtimeTestReceive(t, ctx, reply))
	runtimeTestWait(t, ctx, batch)
	runtimeTestClose(t, ctx, r)
}

func TestRuntimeCommitFaultCloseBounded(t *testing.T) {
	t.Parallel()
	r, e, _, ctx := runtimeTestCommitNew(t, func(_ context.Context, tr Transition) error {
		if tr.Event.Type == EventAdd {
			return ErrCommitFailed
		}
		return nil
	})
	b := runtimeTestSubmit(t, ctx, r, "r", OneItem(TaskSpec{Kind: "test"}))
	stopped := make(chan struct{}, 2)
	a := runtimeTestAccept(t, ctx, r, e, &runtimeTestExecution{stop: func(context.Context) error { stopped <- struct{}{}; return ErrUnsupported }})
	_, err := r.Add(ctx, AddRequest{Parent: "r", Items: []Spec{runtimeTestTask()}})
	require.ErrorIs(t, err, ErrCommitFailed)
	runtimeTestReceive(t, ctx, stopped)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err = r.Close(cancelled)
	require.ErrorIs(t, err, ErrCommitFailed)
	require.NotErrorIs(t, err, ErrCloseTimeout)
	select {
	case <-b.Done():
		t.Fatal("fault closed live Done")
	default:
	}
	a.report(Result{State: StateCancelled})
	require.ErrorIs(t, r.Close(ctx), ErrCommitFailed)
	require.Empty(t, stopped, "failed containment control retried")
	select {
	case <-e.starts:
		t.Fatal("failed Add dispatched Start")
	default:
	}
}
