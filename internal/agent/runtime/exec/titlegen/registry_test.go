package titlegen

import (
	"context"
	"sync/atomic"
	"testing"
)

type countingCancel struct {
	calls atomic.Int32
	fn    context.CancelFunc
	ctx   context.Context
}

func newCountingCancel(t *testing.T) *countingCancel {
	ctx, cancel := context.WithCancel(t.Context())
	return &countingCancel{fn: cancel, ctx: ctx}
}

func (c *countingCancel) cancel() {
	c.calls.Add(1)
	c.fn()
}

func TestRegistryCancelAllCancelsEachLiveRegistration(t *testing.T) {
	r := NewRegistry()
	cs := []*countingCancel{newCountingCancel(t), newCountingCancel(t), newCountingCancel(t)}
	for _, c := range cs {
		r.register(c.cancel)
	}
	r.CancelAll()
	for i, c := range cs {
		select {
		case <-c.ctx.Done():
		default:
			t.Fatalf("registration %d: context not cancelled by CancelAll (CancelAll is a no-op?)", i)
		}
		if got := c.calls.Load(); got != 1 {
			t.Fatalf("registration %d: cancel called %d times, want exactly 1", i, got)
		}
	}
	r.CancelAll()
	for i, c := range cs {
		if got := c.calls.Load(); got != 1 {
			t.Fatalf("registration %d: cancel called %d times after second CancelAll, want 1 (finished generation cancelled twice)", i, got)
		}
	}
}

func TestRegistryCancelAllSkipsUnregistered(t *testing.T) {
	r := NewRegistry()
	live := newCountingCancel(t)
	finished := newCountingCancel(t)
	r.register(live.cancel)
	id, accepted := r.register(finished.cancel)
	if !accepted {
		t.Fatal("registration rejected before CancelAll")
	}
	finished.cancel()
	if got := finished.calls.Load(); got != 1 {
		t.Fatalf("finished cancel called %d times before unregister, want 1", got)
	}
	select {
	case <-finished.ctx.Done():
	default:
		t.Fatalf("finished context not Done after its cancel ran before unregister")
	}
	r.unregister(id)

	r.CancelAll()
	if got := finished.calls.Load(); got != 1 {
		t.Fatalf("finished cancel invoked %d times by CancelAll, want still exactly 1 (not re-fired)", got)
	}
	if got := live.calls.Load(); got != 1 {
		t.Fatalf("live cancel called %d times, want 1", got)
	}
}

func TestRegistryCancelAllEmptyRegistryHarmless(t *testing.T) {
	var nilRegistry *Registry
	nilRegistry.CancelAll()
	NewRegistry().CancelAll()
}
