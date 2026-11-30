package turnstep

import (
	"context"
	"sync"
)

// turnToolFlightCount keeps the stream generation alive until every parallel
// tool has completed its own stop grace period.
type ToolFlightCount struct {
	mu          sync.Mutex
	count       int
	stopLatched bool
}

func (f *ToolFlightCount) Started() {
	f.mu.Lock()
	f.count++
	f.mu.Unlock()
}

func (f *ToolFlightCount) LatchStop() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopLatched = true
	return f.count == 0
}

func (f *ToolFlightCount) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count
}

func (f *ToolFlightCount) Finished(cancel context.CancelFunc) {
	f.mu.Lock()
	f.count--
	shouldCancel := f.count == 0 && f.stopLatched
	f.mu.Unlock()
	if shouldCancel {
		cancel()
	}
}
