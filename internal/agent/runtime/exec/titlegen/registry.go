package titlegen

import (
	"context"
	"sync"
)

// Registry tracks the cancel funcs of in-flight title-generation
// goroutines.
//
// It exists because those goroutines' contexts are deliberately detached
// from the turn that spawned them (see Gen.Start) — nothing in
// the turn's own cancellation reaches them any more. CancelAll therefore
// needs its own hook, or a title provider that ignores cancellation would
// hold runWg (and with it App.Shutdown) for CancelAll's entire grace on
// every shutdown. Register returns the id the goroutine must unregister on
// exit; registration is refused once CancelAll starts, and CancelAll fires every
// live cancel. Both operations are safe on a nil registry (bare test fixtures
// that never construct one).
type Registry struct {
	mu      sync.Mutex
	next    int64
	cancels map[int64]context.CancelFunc
	closed  bool
}

func NewRegistry() *Registry {
	return &Registry{cancels: make(map[int64]context.CancelFunc)}
}

// register returns the id the goroutine must unregister and whether it was
// admitted; nil registries preserve the historical permissive behavior.
func (r *Registry) register(cancel context.CancelFunc) (int64, bool) {
	if r == nil {
		return 0, true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, false
	}
	r.next++
	id := r.next
	r.cancels[id] = cancel
	return id, true
}

func (r *Registry) unregister(id int64) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.cancels, id)
}

// CancelAll fires every registered cancel. It closes registration under the
// same mutex, so no generation can be admitted after shutdown begins.
func (r *Registry) CancelAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	cancels := make([]context.CancelFunc, 0, len(r.cancels))
	for _, c := range r.cancels {
		cancels = append(cancels, c)
	}
	clear(r.cancels)
	r.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}
